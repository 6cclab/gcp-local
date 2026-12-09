package rds

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/6cclab/stackyard/pkg/containers/dbserver"
	"github.com/6cclab/stackyard/pkg/local"
)

type commandRuntime interface {
	ExecStream(ctx context.Context, name string, stdin io.Reader, stdout io.Writer, command ...string) error
}

func (q session) snapshotFile(r *resource) string { return filepath.Join(q.dir(r), "dump.tar") }

func (q session) makeSnapshot(source *resource, name string, tags any) (fields, error) {
	if source.Status != "available" {
		return nil, invalid("The source database must be available.")
	}
	kind := "snapshot"
	if source.Kind == "cluster" {
		kind = "cluster-snapshot"
	}
	r, err := q.lookupNew(kind, strings.ToLower(name))
	if err != nil {
		return nil, err
	}
	for k, v := range source.Data {
		r.Data[k] = v
	}
	delete(r.Data, "_Writer")
	delete(r.Data, "Tags")
	if source.Data.flag("CopyTagsToSnapshot") && tags == nil {
		tags = source.Data["Tags"]
	}
	r.Data["Tags"] = tags
	r.Data[identifiers[kind]] = r.Name
	r.Data["SnapshotType"] = "manual"
	r.Data["Encrypted"] = source.Data.flag("StorageEncrypted")
	r.Data["InstanceCreateTime"] = source.Created
	r.Data["ClusterCreateTime"] = source.Created
	if kind == "snapshot" {
		r.Data["DbiResourceId"] = "db-" + local.StateKey(source.arn(q.account))
		r.Data["OriginalSnapshotCreateTime"] = r.Created
	} else {
		r.Data["DbClusterResourceId"] = "cluster-" + local.StateKey(source.arn(q.account))
	}
	r.Password, r.Port = source.Password, source.Port
	if err := os.MkdirAll(q.dir(r), 0o700); err != nil {
		return nil, err
	}
	if err := q.writeDump(source, q.snapshotFile(r)); err != nil {
		_ = os.RemoveAll(q.dir(r))
		return nil, err
	}
	r.Status = "available"
	if err := q.save(r); err != nil {
		_ = os.RemoveAll(q.dir(r))
		return nil, err
	}
	return q.result(r)
}

func (q session) copySnapshot(kind string, in fields) (fields, error) {
	key := identifiers[kind]
	source, err := q.get(kind, in.str("Source"+key))
	if err != nil {
		return nil, err
	}
	r, err := q.lookupNew(kind, strings.ToLower(in.str("Target"+key)))
	if err != nil {
		return nil, err
	}
	r.Data = source.Data
	if !in.flag("CopyTags") {
		delete(r.Data, "Tags")
	}
	if tags, ok := in["Tags"]; ok {
		r.Data["Tags"] = tags
	}
	r.Data[key] = r.Name
	if kind == "cluster-snapshot" {
		r.Data["SourceDBClusterSnapshotArn"] = source.arn(q.account)
	} else {
		r.Data["SourceDBSnapshotIdentifier"] = source.arn(q.account)
	}
	r.Data["SourceRegion"] = source.Region
	if kms := in.str("KmsKeyId"); kms != "" {
		r.Data["KmsKeyId"] = kms
		r.Data["Encrypted"] = true
		r.Data["StorageEncrypted"] = true
	}
	r.Port, r.Password, r.Status = source.Port, source.Password, "available"
	src, err := os.Open(q.snapshotFile(source))
	if err != nil {
		return nil, err
	}
	defer src.Close()
	if err := os.MkdirAll(q.dir(r), 0o700); err != nil {
		return nil, err
	}
	dst, err := os.OpenFile(q.snapshotFile(r), os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	_, err = io.Copy(dst, src)
	if err = errors.Join(err, dst.Close()); err != nil {
		_ = os.RemoveAll(q.dir(r))
		return nil, err
	}
	if err := q.save(r); err != nil {
		_ = os.RemoveAll(q.dir(r))
		return nil, err
	}
	return q.result(r)
}

func (q session) restore(kind string, in fields) (fields, error) {
	snapshotKind, key := "snapshot", "DBSnapshotIdentifier"
	if kind == "cluster" {
		snapshotKind, key = "cluster-snapshot", "SnapshotIdentifier"
	}
	source, err := q.get(snapshotKind, in.str(key))
	if err != nil {
		return nil, err
	}
	file := q.snapshotFile(source)
	for _, field := range []string{"Tags", "SnapshotType", "Encrypted", "SourceRegion", "DBSnapshotIdentifier", "DBClusterSnapshotIdentifier", "SnapshotIdentifier"} {
		delete(source.Data, field)
		if field != "Tags" {
			delete(in, field)
		}
	}
	if kind == "db" {
		delete(source.Data, "DBClusterIdentifier")
	}
	return q.create(kind, in, source, file)
}

func (q session) writeDump(r *resource, path string) (result error) {
	run := q.runs[q.containerName(r)]
	if run == nil {
		return invalid("The source database must be running.")
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, file.Close()) }()
	archive := tar.NewWriter(file)
	defer func() { result = errors.Join(result, archive.Close()) }()
	if run.db == nil {
		return nil
	} // injected probe used by metadata tests
	rt, ok := q.opts.Runtime.(commandRuntime)
	if !ok {
		return fmt.Errorf("the container runtime does not support database dumps")
	}
	query := "SELECT datname FROM pg_database WHERE datallowconn AND NOT datistemplate ORDER BY datname"
	if run.engine != "postgres" {
		query = "SELECT schema_name FROM information_schema.schemata WHERE schema_name NOT IN ('information_schema','mysql','performance_schema','sys') ORDER BY schema_name"
	}
	rows, err := run.db.QueryContext(q.ctx, query)
	if err != nil {
		return err
	}
	defer rows.Close()
	user := r.Data.str("MasterUsername")
	for rows.Next() {
		var database string
		if err := rows.Scan(&database); err != nil {
			return err
		}
		cmd := []string{"pg_dump", "--no-owner", "--no-privileges", "-U", user, "--dbname", "dbname=" + dbserver.QuoteConnValue(database)}
		if run.engine != "postgres" {
			tool := "mysqldump"
			if run.engine == "mariadb" {
				tool = "mariadb-dump"
			}
			cmd = append(mysqlCommand(tool, user, r.Password), "--single-transaction", "--routines", "--events", "--databases", "--", database)
		}
		if err := q.dumpDatabase(rt, run, archive, filepath.Dir(path), database, cmd); err != nil {
			return err
		}
	}
	return rows.Err()
}

// The tar header needs the dump's size. Spool one database at a time to
// disk so backing up a database doesn't require holding it in memory.
func (q session) dumpDatabase(rt commandRuntime, run *server, archive *tar.Writer, dir, database string, cmd []string) error {
	dump, err := os.CreateTemp(dir, "database-*.sql")
	if err != nil {
		return err
	}
	defer os.Remove(dump.Name())
	defer dump.Close()
	if err := rt.ExecStream(q.ctx, run.name, nil, dump, cmd...); err != nil {
		return err
	}
	size, err := dump.Seek(0, io.SeekCurrent)
	if err != nil {
		return err
	}
	if _, err := dump.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if err := archive.WriteHeader(&tar.Header{Name: database, Mode: 0o600, Size: size}); err != nil {
		return err
	}
	_, err = io.Copy(archive, dump)
	return err
}

func (q session) restoreDump(r *resource, path string) error {
	run := q.runs[q.containerName(r)]
	if run.db == nil {
		return nil
	}
	rt, ok := q.opts.Runtime.(commandRuntime)
	if !ok {
		return fmt.Errorf("the container runtime does not support database restores")
	}
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	archive := tar.NewReader(file)
	user := r.Data.str("MasterUsername")
	for {
		entry, err := archive.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		cmd := []string{"psql", "-X", "-v", "ON_ERROR_STOP=1", "-U", user, "--dbname", "dbname=" + dbserver.QuoteConnValue(entry.Name)}
		if run.engine == "postgres" {
			err = dbserver.ExecFormat(q.ctx, run.db, "CREATE DATABASE %I", entry.Name)
			if err != nil && !errors.Is(dbserver.PostgresErr(err), dbserver.ErrExists) {
				return err
			}
		} else {
			tool := "mysql"
			if run.engine == "mariadb" {
				tool = "mariadb"
			}
			cmd = mysqlCommand(tool, user, r.Password)
		}
		if err := rt.ExecStream(q.ctx, run.name, archive, io.Discard, cmd...); err != nil {
			return err
		}
	}
}

// The image uses root@localhost to administer the server during bootstrap.
// The RDS login, including a master named root, is provisioned at @'%'.
func mysqlCommand(tool, user, password string) []string {
	if user == "root" {
		return []string{tool, "-u", "root"}
	}
	return []string{"env", "MYSQL_PWD=" + password, tool, "-u", user, "-h", "127.0.0.1"}
}
