package rds

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"net"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/containers/dbserver"
	"github.com/6cclab/stackyard/pkg/local"
)

type engineVersion struct {
	version, image string
}

var engines = map[string][]engineVersion{
	"postgres":          {{"17.12", "postgres:17.12"}, {"16.16", "postgres:16.16"}, {"15.20", "postgres:15.20"}, {"14.25", "postgres:14.25"}},
	"mysql":             {{"8.4.9", "mysql:8.4.9"}, {"8.0.46", "mysql:8.0.46"}},
	"mariadb":           {{"11.4.10", "mariadb:11.4.10"}, {"10.11.16", "mariadb:10.11.16"}},
	"aurora-postgresql": {{"17.12", "postgres:17.12"}, {"16.16", "postgres:16.16"}, {"15.20", "postgres:15.20"}, {"14.25", "postgres:14.25"}},
	"aurora-mysql":      {{"8.0.mysql_aurora.3.10.0", "mysql:8.0.46"}},
}

func chooseVersion(engine, version string) (engineVersion, error) {
	for _, v := range engines[engine] {
		if version == "" || version == v.version || strings.HasPrefix(v.version, version+".") {
			return v, nil
		}
	}
	return engineVersion{}, invalid("Cannot find version %s for %s.", version, engine)
}

func serverEngine(engine string) string {
	if engine == "aurora-postgresql" {
		return "postgres"
	}
	return strings.TrimPrefix(engine, "aurora-")
}

func family(engine, version string) string {
	major, rest, _ := strings.Cut(version, ".")
	if serverEngine(engine) == "postgres" {
		return engine + major
	}
	minor, _, _ := strings.Cut(rest, ".")
	return engine + major + "." + minor
}

var namePattern = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)
var userPattern = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_]{0,31}$`)
var databasePattern = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_]{0,62}$`)

type server struct {
	name, addr, engine string
	db                 *sql.DB
	proxy              *iamProxy
}

func (r *server) close() {
	if r.proxy != nil {
		r.proxy.close()
	}
	if r.db != nil {
		_ = r.db.Close()
	}
}

func (s *Service) labels() map[string]string {
	return map[string]string{containers.LabelState: s.stateKey, containers.LabelKind: "rds"}
}

func (q session) containerName(r *resource) string {
	return "aws-local-rds-" + q.stateKey + "-" + local.StateKey(r.arn(q.account))
}

func (q session) start(r *resource) error {
	name := q.containerName(r)
	if run := q.runs[name]; run != nil {
		return nil
	}
	if q.opts.Runtime == nil {
		return fmt.Errorf("RDS requires a container runtime")
	}
	engine := r.Data.str("Engine")
	v, err := chooseVersion(engine, r.Data.str("EngineVersion"))
	if err != nil {
		return err
	}
	engine = serverEngine(engine)
	user := r.Data.str("MasterUsername")
	dbname := r.Data.str("DBName")
	if r.Kind == "cluster" {
		dbname = r.Data.str("DatabaseName")
	}
	if engine == "postgres" && dbname == "" {
		dbname = "postgres"
	}
	c := dbserver.Container(engine, v.image, name, q.dir(r), q.labels(), user, r.Password, dbname)
	var setup string
	if engine == "postgres" {
		setup = "CREATE ROLE rds_iam NOLOGIN;\n"
	} else {
		delete(c.Env, "MYSQL_ROOT_PASSWORD")
		c.Env["MYSQL_ALLOW_EMPTY_PASSWORD"] = "yes"
		password := strings.ReplaceAll(r.Password, "'", "''")
		setup = "SET sql_mode = 'NO_BACKSLASH_ESCAPES';\n"
		if user == "root" {
			setup += "CREATE USER IF NOT EXISTS 'root'@'%' IDENTIFIED BY '" + password + "';\nALTER USER 'root'@'%' IDENTIFIED BY '" + password + "';\n"
		} else {
			setup += "CREATE USER '" + user + "'@'%' IDENTIFIED BY '" + password + "';\n"
			setup += "DROP USER IF EXISTS 'root'@'%';\n"
		}
		setup += "GRANT ALL PRIVILEGES ON *.* TO '" + user + "'@'%' WITH GRANT OPTION;\n"
		if dbname != "" {
			setup += "CREATE DATABASE " + dbserver.QuoteIdentifier(dbname) + ";\n"
		}
	}
	var ca *databaseCA
	if engine == "postgres" && r.Data.flag("EnableIAMDatabaseAuthentication") && q.opts.Dial == nil {
		ca, err = newDatabaseCA()
		if err != nil {
			return err
		}
		if err := ca.configure(&c, q.dir(r)); err != nil {
			return err
		}
	}
	if r.Port != 0 && ca == nil {
		c.HostPort = strconv.Itoa(r.Port)
	}
	dial := q.opts.Dial
	if dial == nil {
		dial = func(ctx context.Context, engine, addr, user, password string) (*sql.DB, error) {
			if engine == "postgres" {
				return dbserver.DialPostgres(ctx, addr, user, password)
			}
			return dbserver.DialMySQL(ctx, addr, user, password)
		}
	}
	addr, db, err := dbserver.Start(q.ctx, q.opts.Runtime, c, q.dir(r), setup, 3*time.Minute, func(ctx context.Context, addr string) (*sql.DB, error) {
		return dial(ctx, engine, addr, user, r.Password)
	})
	if err != nil {
		return err
	}
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return err
	}
	run := &server{name: name, addr: addr, engine: engine, db: db}
	if ca != nil {
		run.proxy, err = q.proxy(r, ca, run)
		if err != nil {
			_ = db.Close()
			_ = q.opts.Runtime.Stop(q.ctx, name)
			return err
		}
		r.Port = run.proxy.listener.Addr().(*net.TCPAddr).Port
	} else {
		r.Port, _ = strconv.Atoi(port)
	}
	q.runs[name] = run
	return nil
}

func (q session) stop(r *resource, remove bool) error {
	name := q.containerName(r)
	if run := q.runs[name]; run != nil {
		run.close()
	}
	delete(q.runs, name)
	if q.opts.Runtime == nil {
		return nil
	}
	if remove {
		version, err := chooseVersion(r.Data.str("Engine"), r.Data.str("EngineVersion"))
		if err != nil {
			return err
		}
		return dbserver.Remove(q.ctx, q.opts.Runtime, name, q.dir(r), version.image)
	}
	return q.opts.Runtime.Stop(q.ctx, name)
}

func ownsServer(r *resource) bool {
	return r.Kind == "cluster" || (r.Kind == "db" && r.Data.str("DBClusterIdentifier") == "")
}

func (q session) advanceResource(r *resource) error {
	if !ownsServer(r) && r.Kind != "db" {
		return nil
	}
	if r.Status == "deleting" && !q.now().Before(r.Due) {
		if ownsServer(r) {
			if err := q.stop(r, true); err != nil {
				return err
			}
		}
		if err := q.erase(r); err != nil {
			return err
		}
		if cluster := r.Data.str("DBClusterIdentifier"); r.Kind == "db" && cluster != "" {
			return q.ensureWriter(cluster)
		}
		return nil
	}
	if ownsServer(r) && r.Status != "stopped" && r.Status != "stopping" && r.Status != "deleting" && q.runs[q.containerName(r)] == nil {
		if err := q.start(r); err != nil {
			return err
		}
		if err := q.applyParameters(r, !r.Data.flag("_PendingParameters")); err != nil {
			return err
		}
		if err := q.save(r); err != nil {
			return err
		}
	}
	if r.Status == "available" && !r.Maintenance.IsZero() && !q.now().Before(r.Maintenance) {
		if err := q.applyChanges(r, r.Pending); err != nil {
			return err
		}
		r.Pending, r.Maintenance = nil, time.Time{}
		q.transition(r, "modifying", "available")
		return q.save(r)
	}
	if r.Due.IsZero() || q.now().Before(r.Due) {
		return nil
	}
	if r.Status == "creating" && r.Kind == "db" && r.Data.str("DBClusterIdentifier") == "" {
		r.Status = "backing-up"
		r.Due = r.Due.Add(time.Second)
	}
	if !q.now().Before(r.Due) {
		r.Status, r.Next = r.Next, ""
		r.Due = time.Time{}
	}
	return q.save(r)
}

func (q session) transition(r *resource, status, next string) {
	r.Status, r.Next, r.Due = status, next, q.now().Add(time.Second)
}

func (q session) lookupNew(kind, name string) (*resource, error) {
	if !namePattern.MatchString(name) || strings.HasSuffix(name, "-") || strings.Contains(name, "--") {
		return nil, invalid("Invalid %s identifier: %s.", faults[kind], name)
	}
	var found int
	err := q.db.QueryRowContext(q.ctx, `SELECT 1 FROM rds_resources WHERE region=? AND kind=? AND name=?`, q.region, kind, name).Scan(&found)
	if err == nil {
		return nil, exists(kind, name)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	return &resource{Region: q.region, Kind: kind, Name: name, Created: q.now(), Data: fields{}}, nil
}

func (q session) create(kind string, in fields, source *resource, dump string) (fields, error) {
	name := strings.ToLower(in.str(identifiers[kind]))
	r, err := q.lookupNew(kind, name)
	if err != nil {
		return nil, err
	}
	if source != nil {
		for k, v := range source.Data {
			if !strings.HasPrefix(k, "_") {
				r.Data[k] = v
			}
		}
		r.Password = source.Password
	}
	for k, v := range in {
		r.Data[k] = v
	}
	r.Data[identifiers[kind]] = name
	if kind == "db" && r.Data.str("DBInstanceClass") == "" {
		return nil, invalid("DBInstanceClass is required.")
	}
	clusterID := r.Data.str("DBClusterIdentifier")
	if kind == "db" && clusterID != "" {
		cluster, err := q.get("cluster", clusterID)
		if err != nil {
			return nil, err
		}
		if cluster.Status == "deleting" || (r.Data.str("Engine") != "" && r.Data.str("Engine") != cluster.Data.str("Engine")) {
			return nil, invalid("The DB instance engine must match the DB cluster engine.")
		}
		for _, key := range []string{"Engine", "EngineVersion", "MasterUsername", "StorageEncrypted", "VpcSecurityGroupIds", "EnableIAMDatabaseAuthentication"} {
			if v, ok := cluster.Data[key]; ok {
				r.Data[key] = v
			}
		}
		r.Data["DBClusterIdentifier"] = cluster.Name
		r.Data["DBName"] = cluster.Data.str("DatabaseName")
		r.Data["DBSubnetGroupName"] = cluster.Data.str("DBSubnetGroupName")
	}
	engine := r.Data.str("Engine")
	if strings.HasPrefix(engine, "aurora-") != (kind == "cluster" || clusterID != "") {
		return nil, invalid("Aurora requires a DB cluster.")
	}
	if ownsServer(r) {
		if pw, ok := r.Data["MasterUserPassword"]; ok {
			r.Password, _ = pw.(string)
		}
		if !userPattern.MatchString(r.Data.str("MasterUsername")) || len(r.Password) < 8 || strings.ContainsAny(r.Password, "/@\" \x00\n\r") {
			return nil, invalid("MasterUsername and a valid MasterUserPassword of at least 8 characters are required.")
		}
		dbname := r.Data.str("DBName")
		if kind == "cluster" {
			dbname = r.Data.str("DatabaseName")
		}
		if dbname != "" && !databasePattern.MatchString(dbname) {
			return nil, invalid("Invalid database name: %s.", dbname)
		}
	}
	delete(r.Data, "MasterUserPassword")
	v, err := chooseVersion(engine, r.Data.str("EngineVersion"))
	if err != nil {
		return nil, err
	}
	r.Data["EngineVersion"] = v.version
	if port := r.Data.number("Port"); port != 0 && ownsServer(r) {
		if port < 1150 || port > 65535 {
			return nil, invalid("Port must be between 1150 and 65535.")
		}
		r.Port = port
	}
	defaults := fields{"AutoMinorVersionUpgrade": true, "BackupRetentionPeriod": 1, "PreferredBackupWindow": "03:00-03:30", "PreferredMaintenanceWindow": "sun:04:00-sun:04:30", "NetworkType": "IPV4", "CopyTagsToSnapshot": false, "PubliclyAccessible": false, "StorageEncrypted": false, "DeletionProtection": false, "EnableIAMDatabaseAuthentication": false}
	if kind == "db" {
		defaults["AvailabilityZone"] = q.region + "a"
		defaults["MultiAZ"] = false
		defaults["LicenseModel"] = "postgresql-license"
		if engine == "mysql" || engine == "mariadb" || engine == "aurora-mysql" {
			defaults["LicenseModel"] = "general-public-license"
		}
		if clusterID == "" {
			defaults["AllocatedStorage"] = 20
			defaults["StorageType"] = "gp2"
		} else {
			defaults["PromotionTier"] = 1
			defaults["BackupRetentionPeriod"] = 0
		}
	} else {
		defaults["EngineMode"] = "provisioned"
		defaults["AvailabilityZones"] = []string{q.region + "a", q.region + "b", q.region + "c"}
	}
	for k, v := range defaults {
		if _, ok := r.Data[k]; !ok {
			r.Data[k] = v
		}
	}
	if err := q.validateGroups(r); err != nil {
		return nil, err
	}
	if ownsServer(r) {
		if err := q.start(r); err != nil {
			_ = q.stop(r, true)
			return nil, err
		}
		if dump != "" {
			if err := q.restoreDump(r, dump); err != nil {
				_ = q.stop(r, true)
				return nil, err
			}
		}
		if err := q.applyParameters(r, true); err != nil {
			_ = q.stop(r, true)
			return nil, err
		}
	}
	q.transition(r, "creating", "available")
	if err := q.save(r); err != nil {
		if ownsServer(r) {
			_ = q.stop(r, true)
		}
		return nil, err
	}
	if clusterID != "" && kind == "db" {
		if err := q.ensureWriter(clusterID); err != nil {
			return nil, err
		}
	}
	return q.result(r)
}

func (q session) ensureWriter(clusterID string) error {
	cluster, err := q.get("cluster", clusterID)
	if err != nil {
		return err
	}
	return q.pickWriter(cluster, "", false)
}

func (q session) pickWriter(cluster *resource, target string, failover bool) error {
	rows, err := q.resources("db")
	if err != nil {
		return err
	}
	current := cluster.Data.str("_Writer")
	var best *resource
	for _, r := range rows {
		if r.Status == "deleting" || r.Data.str("DBClusterIdentifier") != cluster.Name {
			continue
		}
		if failover && (r.Status != "available" || (target == "" && r.Name == current)) {
			continue
		}
		if target != "" && r.Name != target {
			continue
		}
		if r.Name == current && !failover {
			return nil
		}
		if best == nil || r.Data.number("PromotionTier") < best.Data.number("PromotionTier") {
			best = r
		}
	}
	if best == nil {
		if failover {
			return invalid("No available DB instance can be promoted in this DB cluster.")
		}
		delete(cluster.Data, "_Writer")
	} else {
		cluster.Data["_Writer"] = best.Name
	}
	if failover {
		q.transition(cluster, "failing-over", "available")
	}
	return q.save(cluster)
}

func (q session) modify(r *resource, in fields) (fields, error) {
	if r.Status == "deleting" || r.Status == "stopping" {
		return nil, invalid("The database is not available for modification.")
	}
	delete(in, identifiers[r.Kind])
	if in.str("New"+identifiers[r.Kind]) != "" {
		return nil, invalid("Renaming is not supported.")
	}
	if next := in.str("EngineVersion"); next != "" {
		v, err := chooseVersion(r.Data.str("Engine"), next)
		if err != nil {
			return nil, err
		}
		if v.version != r.Data.str("EngineVersion") {
			return nil, invalid("In-place engine upgrades are not supported.")
		}
		delete(in, "EngineVersion")
	}
	if _, ok := in["AllocatedStorage"]; ok && in.number("AllocatedStorage") < r.Data.number("AllocatedStorage") {
		return nil, invalid("AllocatedStorage cannot be decreased.")
	}
	changes := maps.Clone(r.Data)
	maps.Copy(changes, r.Pending)
	maps.Copy(changes, in)
	trial := *r
	trial.Data = changes
	if err := q.validateGroups(&trial); err != nil {
		return nil, err
	}
	if _, ok := in["MasterUserPassword"]; ok {
		if !ownsServer(r) {
			return nil, invalid("Modify the DB cluster to change the master password.")
		}
		if err := q.changePassword(r, in.str("MasterUserPassword")); err != nil {
			return nil, err
		}
		delete(in, "MasterUserPassword")
		// Persist the new login before any restart or subsequent change.
		if err := q.save(r); err != nil {
			return nil, err
		}
	}
	immediate := in.flag("ApplyImmediately")
	delete(in, "ApplyImmediately")
	if immediate {
		changes = maps.Clone(r.Pending)
		if changes == nil {
			changes = fields{}
		}
		maps.Copy(changes, in)
		if err := q.applyChanges(r, changes); err != nil {
			return nil, err
		}
		r.Pending, r.Maintenance = nil, time.Time{}
	} else {
		now := fields{}
		if r.Pending == nil {
			r.Pending = fields{}
		}
		for key, value := range in {
			switch key {
			case "DBParameterGroupName", "DBClusterParameterGroupName", "DBPortNumber", "DeletionProtection", "PreferredMaintenanceWindow", "EnableIAMDatabaseAuthentication", "AutoMinorVersionUpgrade", "CopyTagsToSnapshot":
				now[key] = value
			default:
				r.Pending[key] = value
			}
		}
		if err := q.applyChanges(r, now); err != nil {
			return nil, err
		}
		if len(r.Pending) > 0 {
			r.Maintenance = nextMaintenance(q.now(), r.Data.str("PreferredMaintenanceWindow"))
		}
	}
	if r.Status != "stopped" && (immediate || len(r.Pending) == 0) {
		q.transition(r, "modifying", "available")
	}
	if err := q.save(r); err != nil {
		return nil, err
	}
	return q.result(r)
}

func nextMaintenance(now time.Time, window string) time.Time {
	now = now.UTC()
	start, _, _ := strings.Cut(window, "-")
	startTime, err := time.Parse("Mon:15:04", start)
	if err != nil {
		return now.Add(7 * 24 * time.Hour)
	}
	weekdays := map[string]time.Weekday{"sun": time.Sunday, "mon": time.Monday, "tue": time.Tuesday, "wed": time.Wednesday, "thu": time.Thursday, "fri": time.Friday, "sat": time.Saturday}
	day := weekdays[start[:3]]
	date := time.Date(now.Year(), now.Month(), now.Day(), startTime.Hour(), startTime.Minute(), 0, 0, time.UTC)
	date = date.AddDate(0, 0, (int(day)-int(now.Weekday())+7)%7)
	if !date.After(now) {
		date = date.AddDate(0, 0, 7)
	}
	return date
}

func (q session) applyChanges(r *resource, changes fields) error {
	oldIAM := r.Data.flag("EnableIAMDatabaseAuthentication")
	oldPort := r.Port
	if port := changes.number("DBPortNumber"); port != 0 {
		if port < 1150 || port > 65535 {
			return invalid("DBPortNumber must be between 1150 and 65535.")
		}
		r.Port = port
		r.Data["Port"] = port
	}
	oldPG := q.parameterGroupName(r, "pg")
	oldClusterPG := q.parameterGroupName(r, "cluster-pg")
	maps.Copy(r.Data, changes)
	if err := q.validateGroups(r); err != nil {
		return err
	}
	if oldPG != q.parameterGroupName(r, "pg") || oldClusterPG != q.parameterGroupName(r, "cluster-pg") {
		r.Data["_PendingParameters"] = true
	}
	iamChanged := oldIAM != r.Data.flag("EnableIAMDatabaseAuthentication") && serverEngine(r.Data.str("Engine")) == "postgres"
	if ownsServer(r) && r.Status != "stopped" && (iamChanged || oldPort != r.Port) {
		if err := q.stop(r, false); err != nil {
			return err
		}
		return q.start(r)
	}
	return nil
}

func (q session) changePassword(r *resource, password string) error {
	if len(password) < 8 || strings.ContainsAny(password, "/@\" \x00\n\r") {
		return invalid("Invalid master user password.")
	}
	run := q.runs[q.containerName(r)]
	if run == nil {
		return invalid("The database must be running to change its password.")
	}
	if run.db != nil {
		user := r.Data.str("MasterUsername")
		var err error
		if run.engine == "postgres" {
			err = dbserver.ExecFormat(q.ctx, run.db, "ALTER ROLE %I PASSWORD %L", user, password)
		} else {
			_, err = run.db.ExecContext(q.ctx, "ALTER USER ?@'%' IDENTIFIED BY ?", user, password)
		}
		if err != nil {
			return err
		}
		// Reconnect the admin pool with the new password. Active client sessions
		// keep their existing connections while the proxy uses the new pool.
		r.Password = password
		if err := q.save(r); err != nil {
			return err
		}
		reconnect, cancel := context.WithTimeout(context.WithoutCancel(q.ctx), 5*time.Second)
		defer cancel()
		var db *sql.DB
		if run.engine == "postgres" {
			db, err = dbserver.DialPostgres(reconnect, run.addr, user, password)
		} else {
			db, err = dbserver.DialMySQL(reconnect, run.addr, user, password)
		}
		if err != nil {
			return err
		}
		if run.proxy != nil {
			run.proxy.admin.Store(db)
		}
		_ = run.db.Close()
		run.db = db
	}
	r.Password = password
	return nil
}

func (q session) lifecycle(r *resource, op string, in fields) (fields, error) {
	switch op {
	case "StopDBInstance":
		if r.Status != "available" || !ownsServer(r) {
			return nil, invalid("The DB instance is not available to stop.")
		}
		if name := in.str("DBSnapshotIdentifier"); name != "" {
			if _, err := q.makeSnapshot(r, name, nil); err != nil {
				return nil, err
			}
		}
		if err := q.stop(r, false); err != nil {
			return nil, err
		}
		q.transition(r, "stopping", "stopped")
	case "StartDBInstance":
		if r.Status != "stopped" {
			return nil, invalid("The DB instance is not stopped.")
		}
		if err := q.start(r); err != nil {
			return nil, err
		}
		if err := q.applyParameters(r, true); err != nil {
			return nil, err
		}
		q.transition(r, "starting", "available")
	case "RebootDBInstance":
		if r.Status != "available" {
			return nil, invalid("The DB instance is not available to reboot.")
		}
		if err := q.applyChanges(r, r.Pending); err != nil {
			return nil, err
		}
		database := r
		if !ownsServer(r) {
			cluster, err := q.get("cluster", r.Data.str("DBClusterIdentifier"))
			if err != nil {
				return nil, err
			}
			database = cluster
		}
		if err := q.applyParameters(database, true); err != nil {
			return nil, err
		}
		if err := q.stop(database, false); err != nil {
			return nil, err
		}
		if err := q.start(database); err != nil {
			return nil, err
		}
		if err := q.applyParameters(database, true); err != nil {
			return nil, err
		}
		if database != r {
			if err := q.save(database); err != nil {
				return nil, err
			}
		}
		r.Pending, r.Maintenance = nil, time.Time{}
		delete(r.Data, "_PendingParameters")
		q.transition(r, "rebooting", "available")
	case "FailoverDBCluster":
		if r.Status != "available" {
			return nil, invalid("The DB cluster is not available for failover.")
		}
		if err := q.pickWriter(r, identifier(in.str("TargetDBInstanceIdentifier")), true); err != nil {
			return nil, err
		}
		return q.result(r)
	}
	if err := q.save(r); err != nil {
		return nil, err
	}
	return q.result(r)
}

func (q session) deleteServer(r *resource, in fields) (fields, error) {
	if r.Status == "deleting" {
		return q.result(r)
	}
	if r.Data.flag("DeletionProtection") {
		return nil, invalid("Cannot delete a database with deletion protection enabled.")
	}
	if r.Kind == "cluster" {
		rows, err := q.resources("db")
		if err != nil {
			return nil, err
		}
		for _, db := range rows {
			if db.Data.str("DBClusterIdentifier") == r.Name {
				return nil, invalid("The DB cluster still contains DB instances.")
			}
		}
	}
	if ownsServer(r) && !in.flag("SkipFinalSnapshot") {
		name := in.str("FinalDBSnapshotIdentifier")
		if name == "" {
			return nil, invalid("FinalDBSnapshotIdentifier is required when SkipFinalSnapshot is false.")
		}
		if _, err := q.makeSnapshot(r, name, nil); err != nil {
			return nil, err
		}
	} else if in.flag("SkipFinalSnapshot") && in.str("FinalDBSnapshotIdentifier") != "" {
		return nil, invalid("Cannot specify FinalDBSnapshotIdentifier when SkipFinalSnapshot is true.")
	}
	q.transition(r, "deleting", "")
	if err := q.save(r); err != nil {
		return nil, err
	}
	return q.result(r)
}

func (q session) replica(in fields) (fields, error) {
	source, err := q.get("db", in.str("SourceDBInstanceIdentifier"))
	if err != nil {
		return nil, err
	}
	if !ownsServer(source) || source.Status != "available" {
		return nil, invalid("The source DB instance must be available.")
	}
	file, err := os.CreateTemp(q.stateDir, "rds-replica-*.dump")
	if err != nil {
		return nil, err
	}
	_ = file.Close()
	defer os.Remove(file.Name())
	if err := q.writeDump(source, file.Name()); err != nil {
		return nil, err
	}
	in["ReadReplicaSourceDBInstanceIdentifier"] = source.Name
	return q.create("db", in, source, file.Name())
}
