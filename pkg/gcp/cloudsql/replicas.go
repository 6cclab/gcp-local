package cloudsql

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"gcp-local/pkg/containers"
)

type sqlNetwork interface {
	EnsureNetwork(context.Context, string, map[string]string) error
	RemoveNetwork(context.Context, string) error
}

func (s *Service) networkName() string { return "gcp-local-sql-" + s.stateKey }

func (s *Service) replicaNamesLocked(project, name string) []string {
	db, err := s.db(project)
	if err != nil {
		return nil
	}
	rows, err := s.instances(db)
	if err != nil {
		return nil
	}
	var replicas []string
	for _, r := range rows {
		if str(r.spec, "masterInstanceName") == name {
			replicas = append(replicas, r.name)
		}
	}
	return replicas
}

func (s *Service) prepareReplicaLocked(project string, sp spec) (*row, error) {
	name := str(sp, "masterInstanceName")
	if name == "" {
		return nil, nil
	}
	if p, n, ok := strings.Cut(name, ":"); ok {
		if p != project {
			return nil, invalid("The primary and replica must be in the same project.")
		}
		name = n
	}
	if err := s.instanceAvailableLocked(project, name); err != nil {
		return nil, err
	}
	master, err := s.getLocked(project, name)
	if err != nil {
		return nil, err
	}
	if str(master.spec, "masterInstanceName") != "" || versions[str(master.spec, "databaseVersion")].engine == sqlServerEngine {
		return nil, invalid("The source must be a PostgreSQL or MySQL primary.")
	}
	if str(master.spec, "databaseVersion") != str(sp, "databaseVersion") {
		return nil, invalid("The primary and replica must use the same database version.")
	}
	sp["masterInstanceName"] = name
	return master, nil
}

func (s *Service) seedPostgresReplica(ctx context.Context, c containers.Container, dir, project string, sp spec, password string) error {
	master := str(sp, "masterInstanceName")
	entries, err := os.ReadDir(filepath.Join(dir, "data"))
	if err == nil && len(entries) != 0 {
		return nil
	}
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	s.mu.Lock()
	source := s.runs[key(project, master)]
	s.mu.Unlock()
	if source == nil {
		return fmt.Errorf("primary %s is unavailable", master)
	}
	select {
	case <-source.ready:
		if source.err != nil {
			return source.err
		}
	case <-ctx.Done():
		return ctx.Err()
	}
	ctx, cancel := context.WithTimeout(ctx, s.opts.StartTimeout)
	defer cancel()
	if err = os.MkdirAll(filepath.Join(dir, "data"), 0755); err != nil {
		return err
	}
	host := containerName(s.stateKey, project, master)
	helper := containers.Container{
		Name: c.Name + "-seed", Image: c.Image, Labels: s.labels(), Network: c.Network, Unpublished: true,
		Mounts:  map[string]string{filepath.Join(dir, "data"): "/seed"},
		Env:     map[string]string{"REPLICATION_DSN": "host=" + host + " user=" + adminUser + " password=" + quoteConnValue(password) + " sslmode=require"},
		Command: []string{"sh", "-ec", `chown postgres:postgres /seed; exec gosu postgres pg_basebackup --dbname="$REPLICATION_DSN" -D /seed/pgdata -X stream -R --checkpoint=fast`},
	}
	var logs bytes.Buffer
	code, err := s.opts.Runtime.Run(ctx, helper, &logs)
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("seed PostgreSQL replica: %s", containers.LastLines(logs.String(), 5))
	}
	return nil
}

func mysqlReplicationSyntax(version string) (change, source, start, stop, reset string) {
	if version == "MYSQL_5_7" {
		return "CHANGE MASTER TO", "MASTER", "START SLAVE", "STOP SLAVE", "RESET SLAVE ALL"
	}
	return "CHANGE REPLICATION SOURCE TO", "SOURCE", "START REPLICA", "STOP REPLICA", "RESET REPLICA ALL"
}

func (s *Service) mysqlSQL(ctx context.Context, project, name, query string, out io.Writer) error {
	return s.execStream(ctx, project, name, strings.NewReader(query+";\n"), out, mysqlCommand("mysql", "--batch", "--skip-column-names", "--raw")...)
}

func (s *Service) seedMySQLReplica(ctx context.Context, project string, master, replica *row) error {
	if err := s.mysqlSQL(ctx, project, master.name, fmt.Sprintf("CREATE USER IF NOT EXISTS 'gcp_local_replication'@'%%' IDENTIFIED BY '%s' REQUIRE SSL; GRANT REPLICATION SLAVE ON *.* TO 'gcp_local_replication'@'%%'", master.adminPassword), io.Discard); err != nil {
		return err
	}
	file, err := os.CreateTemp(s.stateDir, "sql-replica-*")
	if err != nil {
		return err
	}
	file.Close()
	defer os.Remove(file.Name())
	if err = s.dumpFile(ctx, project, master, file.Name(), true); err != nil {
		return err
	}
	version := str(replica.spec, "databaseVersion")
	resetGTID := "RESET MASTER"
	if version == "MYSQL_8_4" {
		resetGTID = "RESET BINARY LOGS AND GTIDS"
	}
	if err = s.mysqlSQL(ctx, project, replica.name, resetGTID, io.Discard); err != nil {
		return err
	}
	if err = s.loadFile(ctx, project, replica, file.Name()); err != nil {
		return err
	}
	change, source, start, _, _ := mysqlReplicationSyntax(version)
	host := containerName(s.stateKey, project, master.name)
	query := fmt.Sprintf("%s %s_HOST='%s', %s_USER='%s', %s_PASSWORD='%s', %s_AUTO_POSITION=1, %s_SSL=1; %s",
		change, source, host, source, "gcp_local_replication", source, master.adminPassword, source, source, start)
	// read_only is applied after configuring the replica. Subsequent starts
	// pass super_read_only on the server command line.
	query += "; SET GLOBAL super_read_only=ON"
	return s.mysqlSQL(ctx, project, replica.name, query, io.Discard)
}

func (s *Service) promoteReplica(project, name string, _ spec) (spec, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.getLocked(project, name)
	if err != nil {
		return nil, err
	}
	if str(r.spec, "masterInstanceName") == "" {
		return nil, invalid("The instance is not a read replica.")
	}
	return s.operationInstance(project, name, "PROMOTE_REPLICA", func(ctx context.Context) error {
		if versions[str(r.spec, "databaseVersion")].engine == pgEngine {
			if err := s.execStream(ctx, project, name, nil, io.Discard, pgCommand("psql", "-X", "-v", "ON_ERROR_STOP=1", "-d", "postgres", "-c", "DO $$ BEGIN IF pg_is_in_recovery() AND NOT pg_promote(true, 60) THEN RAISE EXCEPTION 'PostgreSQL promotion timed out'; END IF; END $$")...); err != nil {
				return err
			}
		} else {
			_, _, _, stop, reset := mysqlReplicationSyntax(str(r.spec, "databaseVersion"))
			if err := s.mysqlSQL(ctx, project, name, stop+"; "+reset+"; SET GLOBAL super_read_only=OFF; SET GLOBAL read_only=OFF", io.Discard); err != nil {
				return err
			}
		}
		delete(r.spec, "replicaConfiguration")
		r.spec["instanceType"] = "CLOUD_SQL_INSTANCE"
		s.mu.Lock()
		defer s.mu.Unlock()
		db, err := s.db(project)
		if err != nil {
			return err
		}
		primary := str(r.spec, "masterInstanceName")
		if err = copyIAMUsers(db, primary, name); err != nil {
			return err
		}
		delete(r.spec, "masterInstanceName")
		return s.saveLocked(db, r)
	})
}

func (s *Service) cloneInstance(project, name string, req spec) (spec, error) {
	cfg, _ := req["cloneContext"].(spec)
	if str(cfg, "pointInTime") != "" || cfg["binLogCoordinates"] != nil {
		return nil, invalid("Point-in-time clone is unavailable because gcp-local does not retain a point-in-time recovery log.")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.instanceAvailableLocked(project, name); err != nil {
		return nil, err
	}
	source, err := s.getLocked(project, name)
	if err != nil {
		return nil, err
	}
	if versions[str(source.spec, "databaseVersion")].engine == sqlServerEngine {
		return nil, invalid("Cloning requires PostgreSQL or MySQL.")
	}
	dst := spec{"name": str(cfg, "destinationInstanceName"), "region": str(source.spec, "region"),
		"databaseVersion": str(source.spec, "databaseVersion"), "settings": clone(source.spec["settings"].(spec))}
	sp, root, err := newSpec(project, dst, s.opts.Now())
	if err != nil {
		return nil, err
	}
	if zone := str(cfg, "preferredZone"); zone != "" {
		sp["gceZone"] = zone
		delete(sp, "secondaryGceZone")
		setSecondaryZone(sp)
	}
	return s.createLocked(project, sp, root, "CLONE", source, nil)
}

func replicationArgs(c containers.Container, version string, replica bool) []string {
	switch versions[version].engine {
	case pgEngine:
		retention := "wal_keep_size=256MB"
		if version == "POSTGRES_12" {
			retention = "wal_keep_segments=16"
		}
		return []string{"-c", "wal_level=replica", "-c", "password_encryption=scram-sha-256", "-c", retention}
	case mysqlEngine:
		// Server IDs must differ for transactions to be relayed.
		id := uint32(2166136261)
		for _, b := range []byte(c.Name) {
			id = (id ^ uint32(b)) * 16777619
		}
		args := []string{"--server-id=" + strconv.FormatUint(uint64(id|1), 10), "--log-bin=mysql-bin", "--gtid-mode=ON", "--enforce-gtid-consistency=ON"}
		if version == "MYSQL_8_4" {
			args = append(args, "--mysql-native-password=ON")
		}
		if replica {
			args = append(args, "--super-read-only=ON")
		}
		return args
	}
	return nil
}
