package cloudsql

import (
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestMerge(t *testing.T) {
	dst := spec{"a": "1", "settings": spec{"tier": "x", "labels": spec{"k": "v"}, "flags": []any{"f"}}, "gone": "yes"}
	merge(dst, spec{"b": "2", "settings": spec{"labels": spec{"n": "m"}, "flags": []any{"g"}}, "gone": nil})
	want := spec{"a": "1", "b": "2", "settings": spec{"tier": "x", "labels": spec{"k": "v", "n": "m"}, "flags": []any{"g"}}}
	if !reflect.DeepEqual(dst, want) {
		t.Errorf("merge: %v, want %v", dst, want)
	}
}

func TestCloneIsDeep(t *testing.T) {
	a := spec{"settings": spec{"tier": "x"}}
	b := clone(a)
	b["settings"].(spec)["tier"] = "y"
	if str(a, "settings", "tier") != "x" {
		t.Error("clone shares nested objects")
	}
}

func TestNewSpecDefaults(t *testing.T) {
	now := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	got, root, err := newSpec("my-project", spec{"name": "db-1", "rootPassword": "pw", "settings": spec{"tier": "db-f1-micro", "ipConfiguration": spec{"ipv4Enabled": false}}}, now)
	if err != nil || root != "pw" {
		t.Fatalf("%v %q", err, root)
	}
	for path, want := range map[string]string{
		"databaseVersion": "MYSQL_8_0", "region": "us-central1", "connectionName": "my-project:us-central1:db-1",
		"state": "PENDING_CREATE", "createTime": "2026-12-03T10:00:00.000Z", "gceZone": "us-central1-b",
	} {
		if str(got, path) != want {
			t.Errorf("%s = %q, want %q", path, str(got, path), want)
		}
	}
	if _, ok := got["rootPassword"]; ok {
		t.Error("the root password is kept in the spec")
	}
	// A client's false isn't overwritten by the default true.
	if v := path(got, "settings", "ipConfiguration", "ipv4Enabled"); v != false {
		t.Errorf("ipv4Enabled = %v", v)
	}
	if str(got, "settings", "settingsVersion") != "1" || str(got, "settings", "pricingPlan") != "PER_USE" {
		t.Errorf("settings: %v", got["settings"])
	}
	// The same instance always has the same service account.
	again, _, _ := newSpec("my-project", spec{"name": "db-1", "settings": spec{"tier": "x"}}, now)
	other, _, _ := newSpec("my-project", spec{"name": "db-2", "settings": spec{"tier": "x"}}, now)
	if got["serviceAccountEmailAddress"] != again["serviceAccountEmailAddress"] || got["serviceAccountEmailAddress"] == other["serviceAccountEmailAddress"] {
		t.Errorf("service accounts: %v %v %v", got["serviceAccountEmailAddress"], again["serviceAccountEmailAddress"], other["serviceAccountEmailAddress"])
	}
}

func TestNewSpecNames(t *testing.T) {
	for name, ok := range map[string]bool{"a": true, "db-1": true, "1db": false, "Db": false, "db_1": false, "db-": false, "": false, strings.Repeat("a", 98): true, strings.Repeat("a", 99): false} {
		_, _, err := newSpec("p", spec{"name": name, "databaseVersion": "POSTGRES_16", "settings": spec{"tier": "t"}}, time.Now())
		if (err == nil) != ok {
			t.Errorf("name %q: error %v, want valid=%v", name, err, ok)
		}
	}
}

func TestUpdate(t *testing.T) {
	cur, _, _ := newSpec("p", spec{"name": "db", "databaseVersion": "POSTGRES_16", "region": "europe-west1", "settings": spec{"tier": "small", "userLabels": spec{"a": "b"}}}, time.Now())

	patched, err := update(cur, spec{"settings": spec{"tier": "big"}, "name": "renamed", "state": "FAILED", "region": "us-east1"}, false)
	if err != nil {
		t.Fatal(err)
	}
	if str(patched, "settings", "tier") != "big" || path(patched, "settings", "userLabels", "a") != "b" || str(patched, "settings", "settingsVersion") != "2" {
		t.Errorf("patch: %v", patched["settings"])
	}
	for _, k := range []string{"name", "state", "region"} {
		if patched[k] != cur[k] {
			t.Errorf("patch changed %s to %v", k, patched[k])
		}
	}
	if str(cur, "settings", "tier") != "small" || str(cur, "settings", "settingsVersion") != "1" {
		t.Error("update changed the instance it was given")
	}

	replaced, err := update(cur, spec{"settings": spec{"tier": "big", "settingsVersion": "1"}}, true)
	if err != nil {
		t.Fatal(err)
	}
	if path(replaced, "settings", "userLabels") != nil || str(replaced, "settings", "settingsVersion") != "2" || str(replaced, "settings", "pricingPlan") != "PER_USE" {
		t.Errorf("replace: %v", replaced["settings"])
	}

	if _, err := update(cur, spec{"settings": spec{"settingsVersion": "7"}}, false); err == nil || err.(*userError).Code != 412 {
		t.Errorf("stale settings version: %v", err)
	}
	if _, err := update(cur, spec{"databaseVersion": "POSTGRES_15"}, false); err == nil || err.(*userError).Code != 501 {
		t.Errorf("version change: %v", err)
	}
	if _, err := update(cur, spec{"settings": spec{"tier": nil}}, false); err == nil {
		t.Error("removed the tier")
	}
	same, err := update(cur, spec{"databaseVersion": "POSTGRES_16"}, false)
	if err != nil || str(same, "databaseVersion") != "POSTGRES_16" {
		t.Errorf("same version: %v %v", same["databaseVersion"], err)
	}
}

func TestRender(t *testing.T) {
	sp, _, _ := newSpec("p", spec{"name": "db", "databaseVersion": "POSTGRES_16", "settings": spec{"tier": "t"}}, time.Now())
	out := render(sp, "RUNNABLE", "http://localhost:9018", 5432)
	if out["state"] != "RUNNABLE" || str(out, "selfLink") != "http://localhost:9018/sql/v1beta4/projects/p/instances/db" || out["gcpLocalPort"] != 5432 {
		t.Errorf("render: %v", out)
	}
	addrs := out["ipAddresses"].([]any)[0].(spec)
	if addrs["type"] != "PRIMARY" || addrs["ipAddress"] != "127.0.0.1" {
		t.Errorf("addresses: %v", addrs)
	}
	if sp["state"] != statePending || sp["ipAddresses"] != nil {
		t.Error("render changed the stored spec")
	}
	sp["settings"].(spec)["ipConfiguration"] = spec{"ipv4Enabled": false}
	sp["gcpLocalPrivateIP"] = "10.10.0.1"
	if got := render(sp, "RUNNABLE", "", 0)["ipAddresses"].([]any)[0].(spec)["type"]; got != "PRIVATE" {
		t.Errorf("address type without a public IP: %v", got)
	}
	if _, ok := render(sp, "RUNNABLE", "", 0)["gcpLocalPort"]; ok {
		t.Error("a port of 0 is shown")
	}
}

func TestInitSQL(t *testing.T) {
	pg := initSQL(pgEngine, "admin", "it's\\a $ecret")
	if !strings.Contains(pg, "PASSWORD 'it''s\\a $ecret'") || !strings.Contains(pg, "CREATE ROLE postgres LOGIN") || !strings.Contains(pg, "CREATE ROLE cloudsqlsuperuser NOLOGIN") {
		t.Errorf("postgres setup:\n%s", pg)
	}
	if strings.Contains(initSQL(pgEngine, "admin", ""), "PASSWORD") {
		t.Error("a postgres user without a root password has a password")
	}
	my := initSQL(mysqlEngine, "abc123", `it's\a`)
	if !strings.Contains(my, "'gcp_local_admin'@'%' IDENTIFIED BY 'abc123'") || !strings.Contains(my, `ALTER USER 'root'@'%' IDENTIFIED BY 'it''s\\a';`) {
		t.Errorf("mysql setup:\n%s", my)
	}
	if strings.Contains(initSQL(mysqlEngine, "abc123", ""), "ALTER USER") {
		t.Error("a mysql root user without a root password has one set")
	}
}

func TestQuoting(t *testing.T) {
	if got := ident("a`b"); got != "`a``b`" {
		t.Errorf("ident: %s", got)
	}
	if got := quoteConnValue(`it's a\b`); got != `'it\'s a\\b'` {
		t.Errorf("connection value: %s", got)
	}
	if got := charsets.Replace("utf8mb3_general_ci"); got != "utf8_general_ci" {
		t.Errorf("collation: %s", got)
	}
}

func TestSocketCommand(t *testing.T) {
	for _, c := range []struct {
		e    engine
		want string // the server's own command, after the setup
	}{
		{pgEngine, `exec docker-entrypoint.sh postgres -c "unix_socket_directories=/var/run/postgresql,$GCP_LOCAL_CLOUDSQL_SOCKET"`},
		{mysqlEngine, `exec docker-entrypoint.sh mysqld "--socket=$GCP_LOCAL_CLOUDSQL_SOCKET"`},
	} {
		cmd, env, ok := socketCommand(c.e, "my-project:europe-west1:orders-db")
		if !ok || len(cmd) != 3 || cmd[0] != "sh" || cmd[1] != "-c" || !strings.HasSuffix(cmd[2], c.want) ||
			env["GCP_LOCAL_CLOUDSQL_SOCKET"] != "/cloudsql/my-project:europe-west1:orders-db" {
			t.Errorf("%s: %q %v %v", c.e.name, cmd, env, ok)
		}
		// The script names the socket only through its variable, so a
		// connection name is never read as shell text.
		if rest := strings.ReplaceAll(cmd[2], "$GCP_LOCAL_CLOUDSQL_SOCKET", ""); strings.Contains(rest, "$") || strings.Contains(cmd[2], "orders-db") {
			t.Errorf("%s: script uses another variable or the name itself: %s", c.e.name, cmd[2])
		}
	}
	// Linux caps a socket path at 107 bytes: PostgreSQL's path adds
	// /.s.PGSQL.5432 to the directory, MySQL's is the path itself.
	fits := "p:r:" + strings.Repeat("i", 107-len("/cloudsql/p:r:"))
	if _, _, ok := socketCommand(mysqlEngine, fits); !ok {
		t.Error("mysql: a 107-byte path was refused")
	}
	if _, _, ok := socketCommand(mysqlEngine, fits+"i"); ok {
		t.Error("mysql: a 108-byte path was accepted")
	}
	if _, _, ok := socketCommand(pgEngine, fits[:len(fits)-len("/.s.PGSQL.5432")]); !ok {
		t.Error("postgres: a path that fits was refused")
	}
	if _, _, ok := socketCommand(pgEngine, fits); ok {
		t.Error("postgres: a path too long with its socket file was accepted")
	}
}
