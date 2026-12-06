package cloudsql

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"reflect"
	"regexp"
	"strings"
	"time"
)

// An instance's spec is the JSON of a Cloud SQL DatabaseInstance, kept as a
// map so that defaults and patches can tell a field the client left out from
// one it set to its zero value.
type spec = map[string]any

// Instance states.
const (
	statePending  = "PENDING_CREATE"
	stateRunnable = "RUNNABLE"
	stateFailed   = "FAILED"
	// stateRestarting is what a stored RUNNABLE instance reports while its
	// server isn't up yet (after gcp-local starts, or a restart).
	stateRestarting = "MAINTENANCE"
)

// instanceName is Cloud SQL's rule for instance names: lowercase letters,
// digits and hyphens, starting with a letter, 98 characters at most.
var instanceName = regexp.MustCompile(`^[a-z]([a-z0-9-]{0,96}[a-z0-9])?$`)

// path reads a nested value from a spec.
func path(m spec, keys ...string) any {
	var cur any = m
	for _, k := range keys {
		next, ok := cur.(spec)
		if !ok {
			return nil
		}
		cur = next[k]
	}
	return cur
}

func str(m spec, keys ...string) string {
	s, _ := path(m, keys...).(string)
	return s
}

// merge overlays patch on dst the way a JSON merge patch does: objects are
// merged field by field, anything else is replaced, and null removes a field.
func merge(dst, patch spec) {
	for k, v := range patch {
		switch pv := v.(type) {
		case nil:
			delete(dst, k)
		case spec:
			if dv, ok := dst[k].(spec); ok {
				merge(dv, pv)
			} else {
				dst[k] = clone(pv)
			}
		default:
			dst[k] = v
		}
	}
}

// clone copies a spec, including its nested objects.
func clone(m spec) spec {
	out := make(spec, len(m))
	for k, v := range m {
		if sub, ok := v.(spec); ok {
			v = clone(sub)
		}
		out[k] = v
	}
	return out
}

// defaultSettings are the settings Cloud SQL fills in, which Terraform reads
// back (its own defaults match them).
func defaultSettings() spec {
	return spec{
		"kind":                      "sql#settings",
		"activationPolicy":          "ALWAYS",
		"availabilityType":          "ZONAL",
		"pricingPlan":               "PER_USE",
		"replicationType":           "SYNCHRONOUS",
		"dataDiskType":              "PD_SSD",
		"dataDiskSizeGb":            "10",
		"storageAutoResize":         true,
		"storageAutoResizeLimit":    "0",
		"edition":                   "ENTERPRISE",
		"connectorEnforcement":      "NOT_REQUIRED",
		"deletionProtectionEnabled": false,
		"settingsVersion":           "1",
		"ipConfiguration":           spec{"ipv4Enabled": true},
	}
}

// userError is a problem with the request, in the words the client sees.
type userError struct {
	Code    int
	Reason  string
	Message string
}

func (e *userError) Error() string { return e.Message }

func invalid(format string, a ...any) error {
	return &userError{400, "invalid", fmt.Sprintf(format, a...)}
}

// newSpec builds the stored spec of an instance from an insert request, and
// returns the root password it asked for.
func newSpec(project string, req spec, now time.Time) (spec, string, error) {
	name := str(req, "name")
	if !instanceName.MatchString(name) {
		return nil, "", invalid("Invalid request: the instance name %q isn't valid. Use lowercase letters, digits and hyphens, starting with a letter.", name)
	}
	if p := str(req, "project"); p != "" && p != project {
		return nil, "", invalid("Invalid request: the instance's project %q isn't the project in the URL, %q.", p, project)
	}
	version := str(req, "databaseVersion")
	if version == "" {
		version = "MYSQL_8_0"
	}
	if _, ok := versions[version]; !ok {
		return nil, "", &userError{501, "unimplemented", fmt.Sprintf("gcp-local runs %s. databaseVersion %q isn't one of them.", supportedVersions, version)}
	}
	if str(req, "masterInstanceName") == "" && str(req, "instanceType") == "READ_REPLICA_INSTANCE" {
		return nil, "", invalid("Invalid request: Missing parameter: masterInstanceName.")
	}
	settings := defaultSettings()
	if s, ok := req["settings"].(spec); ok {
		merge(settings, s)
	}
	if str(settings, "tier") == "" {
		return nil, "", invalid("Invalid request: Missing parameter: Tier.")
	}
	if err := validateSSLMode(settings); err != nil {
		return nil, "", err
	}
	if _, err := flagArguments(version, settings["databaseFlags"]); err != nil {
		return nil, "", err
	}
	if _, err := backupSchedule(settings, now); err != nil {
		return nil, "", err
	}
	settings["settingsVersion"] = "1"
	region := str(req, "region")
	if region == "" {
		region = "us-central1"
	}
	root := str(req, "rootPassword")
	s := clone(req)
	delete(s, "rootPassword")
	s["settings"] = settings
	s["kind"], s["name"], s["project"], s["region"], s["databaseVersion"] = "sql#instance", name, project, region, version
	s["connectionName"] = connectionName(project, region, name)
	s["backendType"], s["instanceType"] = "SECOND_GEN", "CLOUD_SQL_INSTANCE"
	if str(s, "masterInstanceName") != "" {
		s["instanceType"] = "READ_REPLICA_INSTANCE"
	}
	s["gceZone"] = orDefault(str(settings, "locationPreference", "zone"), region+"-b")
	setSecondaryZone(s)
	s["serviceAccountEmailAddress"] = serviceAccount(project, name)
	s["createTime"] = now.UTC().Format("2006-01-02T15:04:05.000Z")
	s["state"] = statePending
	return s, root, nil
}

// serviceAccount is the instance's service account: stable for an instance,
// shaped like Google's.
func serviceAccount(project, name string) string {
	sum := sha256.Sum256([]byte(project + "/" + name))
	n := 0
	for _, b := range sum[:6] {
		n = n*256 + int(b)
	}
	return fmt.Sprintf("p%012d-%s@gcp-sa-cloud-sql.iam.gserviceaccount.com", n%1_000_000_000_000, hex.EncodeToString(sum[6:9]))
}

// update changes an instance. A patch merges the request into the instance;
// an update (PUT) replaces its settings with the request's, over the
// defaults. Either way the settings version has to be the current one, if the
// request names one, and goes up by one.
func update(cur, req spec, replace bool) (spec, error) {
	if v := str(req, "databaseVersion"); v != "" && v != str(cur, "databaseVersion") && !canUpgrade(str(cur, "databaseVersion"), v) {
		return nil, &userError{501, "unimplemented", "Unsupported Cloud SQL database version upgrade."}
	}
	req = clone(req)
	delete(req, "rootPassword")
	version := str(cur, "settings", "settingsVersion")
	if sent := str(req, "settings", "settingsVersion"); sent != "" && sent != version {
		return nil, &userError{412, "conditionNotMet", "Condition does not hold: the settings version is " + version + ", not " + sent + ". Read the instance again and retry."}
	}
	out := clone(cur)
	if replace {
		settings := defaultSettings()
		if s, ok := req["settings"].(spec); ok {
			merge(settings, s)
		}
		delete(req, "settings")
		merge(out, req)
		out["settings"] = settings
	} else {
		merge(out, req)
	}
	// What the client can't change.
	for _, k := range []string{"kind", "name", "project", "region", "connectionName", "backendType", "instanceType", "gceZone", "serviceAccountEmailAddress", "createTime", "state", "masterInstanceName", "replicaNames", "secondaryGceZone"} {
		out[k] = cur[k]
	}
	settings, _ := out["settings"].(spec)
	if settings == nil || str(settings, "tier") == "" {
		return nil, invalid("Invalid request: Missing parameter: Tier.")
	}
	if err := validateSSLMode(settings); err != nil {
		return nil, err
	}
	if str(out, "databaseVersion") == "" {
		out["databaseVersion"] = cur["databaseVersion"]
	}
	if str(out, "databaseVersion") != str(cur, "databaseVersion") || !reflect.DeepEqual(path(cur, "settings", "databaseFlags"), settings["databaseFlags"]) {
		if _, err := flagArguments(str(out, "databaseVersion"), settings["databaseFlags"]); err != nil {
			return nil, err
		}
	}

	if _, err := backupSchedule(settings, time.Time{}); err != nil {
		return nil, err
	}
	setSecondaryZone(out)
	var n int
	fmt.Sscan(version, &n)
	settings["settingsVersion"] = fmt.Sprint(n + 1)
	return out, nil
}

func validateSSLMode(settings spec) error {
	mode, _ := path(settings, "ipConfiguration", "sslMode").(string)
	switch mode {
	case "", "SSL_MODE_UNSPECIFIED", "ALLOW_UNENCRYPTED_AND_ENCRYPTED", "ENCRYPTED_ONLY", "TRUSTED_CLIENT_CERTIFICATE_REQUIRED":
		return nil
	default:
		return invalid("Invalid request: unsupported sslMode %q.", mode)
	}
}

// render is an instance as the API shows it: the stored spec with its state,
// addresses and links. port is the host port the server listens on.
func render(s spec, state, base string, port int) spec {
	out := clone(s)
	out["state"] = state
	out["ipAddresses"] = instanceIPs(s, "")
	delete(out, "gcpLocalPrivateIP")
	out["selfLink"] = fmt.Sprintf("%s/sql/v1beta4/projects/%s/instances/%s", base, str(s, "project"), str(s, "name"))
	sum := sha256.Sum256([]byte(fmt.Sprint(s)))
	out["etag"] = hex.EncodeToString(sum[:16])
	if port != 0 && !privateOnly(s) {
		// Not part of Cloud SQL: where clients connect, with ipAddresses.
		out["gcpLocalPort"] = port
	}
	return out
}

// containerName is the Docker name of an instance's server.
func containerName(stateKey, project, name string) string {
	return "gcp-local-sql-" + stateKey + "-" + project + "-" + name
}

// initSQL is what a new server runs once, as it is created, to set up the
// accounts Cloud SQL has. The admin account is gcp-local's own.
func initSQL(e engine, adminPassword, rootPassword string) string {
	if e.name == "mysql" {
		// The root password goes here, not in MYSQL_ROOT_PASSWORD: the
		// image breaks on a quote in that.
		sql := fmt.Sprintf("CREATE USER '%s'@'%%' IDENTIFIED BY '%s';\nGRANT ALL PRIVILEGES ON *.* TO '%s'@'%%' WITH GRANT OPTION;\n", adminUser, adminPassword, adminUser)
		sql += fmt.Sprintf("CREATE USER 'gcp_local_replication'@'%%' IDENTIFIED BY '%s' REQUIRE SSL;\nGRANT REPLICATION SLAVE ON *.* TO 'gcp_local_replication'@'%%';\n", adminPassword)

		if rootPassword != "" {
			sql += "ALTER USER 'root'@'%' IDENTIFIED BY '" + strings.NewReplacer(`\`, `\\`, `'`, `''`).Replace(rootPassword) + "';\n"
		}
		return sql
	}
	sql := "CREATE ROLE " + superRole + " NOLOGIN CREATEDB CREATEROLE;\nCREATE ROLE postgres LOGIN CREATEDB CREATEROLE IN ROLE " + superRole
	if rootPassword != "" {
		sql += " PASSWORD '" + strings.ReplaceAll(rootPassword, "'", "''") + "'"
	}
	return sql + ";\n"
}
