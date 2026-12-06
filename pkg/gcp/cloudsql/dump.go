package cloudsql

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"gcp-local/pkg/gcp/gcplocal"
)

type ObjectStore interface {
	ReadObject(bucket, name string, generation int64) (io.ReadCloser, int64, error)
	WriteObject(bucket, name, contentType string, r io.Reader) error
}

type streamRuntime interface {
	ExecStream(context.Context, string, io.Reader, io.Writer, ...string) error
}

func (s *Service) execStream(ctx context.Context, project, name string, in io.Reader, out io.Writer, args ...string) error {
	rt, ok := s.opts.Runtime.(streamRuntime)
	if !ok {
		return errors.New("the container runtime does not support database commands")
	}
	return rt.ExecStream(ctx, containerName(s.stateKey, project, name), in, out, args...)
}

func pgCommand(tool string, args ...string) []string {
	return append([]string{"gosu", "postgres", tool, "-U", adminUser}, args...)
}

func mysqlCommand(tool string, args ...string) []string {
	// The local root account is only available through the Unix socket.
	return append([]string{"sh", "-ec", `tool="$1"; shift
if [ -n "${GCP_LOCAL_CLOUDSQL_SOCKET:-}" ]; then set -- "--socket=$GCP_LOCAL_CLOUDSQL_SOCKET" "$@"; fi
exec "$tool" -u root "$@"`, "sh", tool}, args...)
}

func (s *Service) dump(ctx context.Context, project string, r *row, database string, out io.Writer, gtid bool) error {
	switch versions[str(r.spec, "databaseVersion")].engine {
	case pgEngine:
		if database != "" {
			return s.execStream(ctx, project, r.name, nil, out, pgCommand("pg_dump", "--dbname="+quoteConnValueString(database), "--no-owner", "--no-privileges")...)
		}
		return s.execStream(ctx, project, r.name, nil, out, pgCommand("pg_dumpall", "--database=template1")...)
	case mysqlEngine:
		purged := "OFF"
		if gtid {
			purged = "ON"
		}
		args := []string{"--single-transaction", "--routines", "--events", "--triggers", "--set-gtid-purged=" + purged, "--no-tablespaces"}
		if database != "" {
			args = append(args, "--", database)
			return s.execStream(ctx, project, r.name, nil, out, mysqlCommand("mysqldump", args...)...)
		}
		dbs, err := s.mysqlDatabases(ctx, project, r.name)
		if err != nil {
			return err
		}
		// User accounts and grants are portable SQL. The mysql system schema
		// itself is version-specific and must never be restored over a new server.
		if _, err = io.WriteString(out, "SET @local_sql_log_bin=@@SESSION.sql_log_bin; SET SESSION sql_log_bin=0;\n"); err != nil {
			return err
		}
		grants, err := s.dumpMySQLUsers(ctx, project, r.name, out)
		if err != nil {
			return err
		}
		if _, err = io.WriteString(out, "SET SESSION sql_log_bin=@local_sql_log_bin;\n"); err != nil {
			return err
		}
		if len(dbs) > 0 {
			if gtid {
				position := "--source-data=2"
				if str(r.spec, "databaseVersion") == "MYSQL_5_7" {
					position = "--master-data=2"
				}
				args = append(args, position)
			}
			args = append(append(args, "--add-drop-database", "--databases", "--"), dbs...)
			if err = s.execStream(ctx, project, r.name, nil, out, mysqlCommand("mysqldump", args...)...); err != nil {
				return err
			}
		} else if gtid {
			var position bytes.Buffer
			if err = s.mysqlSQL(ctx, project, r.name, "SELECT @@GLOBAL.gtid_executed", &position); err != nil {
				return err
			}
			if _, err = fmt.Fprintf(out, "SET @@GLOBAL.gtid_purged='%s';\n", strings.TrimSpace(position.String())); err != nil {
				return err
			}
		}
		_, err = fmt.Fprintf(out, "SET SESSION sql_log_bin=0;\n%s\nSET SESSION sql_log_bin=@local_sql_log_bin;\n", strings.Join(grants, "\n"))
		return err
	default:
		return invalid("SQL dumps are available for PostgreSQL and MySQL.")
	}
}

func quoteConnValueString(database string) string { return "dbname=" + quoteConnValue(database) }

func (s *Service) mysqlDatabases(ctx context.Context, project, name string) ([]string, error) {
	var out bytes.Buffer
	err := s.execStream(ctx, project, name, nil, &out, mysqlCommand("mysql", "-BN", "-e",
		"SELECT SCHEMA_NAME FROM information_schema.SCHEMATA WHERE SCHEMA_NAME NOT IN ('mysql','sys','information_schema','performance_schema')")...)
	if err != nil || out.Len() == 0 {
		return nil, err
	}
	return strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n"), nil
}

func (s *Service) loadSQL(ctx context.Context, project string, r *row, database string, in io.Reader, cluster bool) error {
	switch versions[str(r.spec, "databaseVersion")].engine {
	case pgEngine:
		if cluster {
			f, err := os.CreateTemp(s.stateDir, "sql-restore-*.sql")
			if err != nil {
				return err
			}
			defer os.Remove(f.Name())
			defer f.Close()
			// The fresh server already has these bootstrap roles. Keep their
			// setup, except for the private admin's source password.
			scan := bufio.NewReader(in)
			globals := true
			for {
				line, err := scan.ReadString('\n')
				if strings.HasPrefix(line, "-- Databases") {
					globals = false
				}
				skip := globals && (line == "CREATE ROLE "+adminUser+";\n" ||
					strings.HasPrefix(line, "ALTER ROLE "+adminUser+" ") ||
					line == "DROP ROLE IF EXISTS "+adminUser+";\n" ||
					line == "CREATE ROLE postgres;\n" || line == "DROP ROLE IF EXISTS postgres;\n" ||
					line == "CREATE ROLE "+superRole+";\n" || line == "DROP ROLE IF EXISTS "+superRole+";\n")
				if !skip {
					if _, e := io.WriteString(f, line); e != nil {
						return e
					}
				}
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					return err
				}
			}
			if _, err := f.Seek(0, io.SeekStart); err != nil {
				return err
			}
			in = f
			database = "template1"
		}
		return s.execStream(ctx, project, r.name, in, io.Discard, pgCommand("psql", "-X", "-v", "ON_ERROR_STOP=1", "--dbname="+quoteConnValueString(orDefault(database, "postgres")))...)
	case mysqlEngine:
		if cluster && str(r.spec, "databaseVersion") == "MYSQL_8_4" {
			in = &sqlLineReader{src: bufio.NewReader(in), replace: func(line string) string {
				if strings.HasPrefix(line, "GRANT ") {
					// MySQL 8.4 split SET_USER_ID into two definer privileges.
					line = strings.ReplaceAll(line, ",SET_USER_ID,", ",SET_ANY_DEFINER,ALLOW_NONEXISTENT_DEFINER,")
				}
				return line
			}}
		}
		if cluster && str(r.spec, "databaseVersion") == "MYSQL_8_0" {
			in = &sqlLineReader{src: bufio.NewReader(in), replace: func(line string) string {
				if strings.Contains(strings.ToUpper(line), "SQL_MODE") && (strings.HasPrefix(line, "/*!") || strings.HasPrefix(line, "SET ")) {
					line = strings.NewReplacer("NO_AUTO_CREATE_USER,", "", ",NO_AUTO_CREATE_USER", "", "NO_AUTO_CREATE_USER", "").Replace(line)
				}
				return line
			}}
		}
		args := []string{"--binary-mode"}
		if database != "" {
			args = append(args, "--database="+database)
		}
		return s.execStream(ctx, project, r.name, in, io.Discard, mysqlCommand("mysql", args...)...)
	}
	return invalid("SQL imports are available for PostgreSQL and MySQL.")
}

func (s *Service) dumpFile(ctx context.Context, project string, r *row, file string, gtid bool) error {
	f, err := os.OpenFile(file, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
	if err != nil {
		return err
	}
	return errors.Join(s.dump(ctx, project, r, "", f, gtid), f.Close())
}

func (s *Service) loadFile(ctx context.Context, project string, r *row, file string) error {
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer f.Close()
	return s.loadSQL(ctx, project, r, "", f, true)
}

func stringsFrom(raw any) []string {
	list, _ := raw.([]any)
	var result []string
	for _, v := range list {
		if st, ok := v.(string); ok {
			result = append(result, st)
		}
	}
	return result
}

func (s *Service) importExport(kind string) func(string, string, spec) (spec, error) {
	return func(project, name string, req spec) (spec, error) {
		if s.opts.Storage == nil {
			return nil, &userError{501, "unimplemented", "Enable local Cloud Storage to import or export Cloud SQL data."}
		}
		field := strings.ToLower(kind) + "Context"
		cfg, _ := req[field].(spec)
		uri := str(cfg, "uri")
		location, ok := strings.CutPrefix(uri, "gs://")
		bucket, object, split := strings.Cut(location, "/")
		if !ok || !split || bucket == "" || object == "" {
			return nil, invalid("Invalid request: uri must name an object in gs://BUCKET/OBJECT.")
		}
		format := orDefault(str(cfg, "fileType"), "SQL")
		dbs := stringsFrom(cfg["databases"])
		database := str(cfg, "database")
		if len(dbs) > 1 {
			return nil, invalid("Specify at most one database for export.")
		}
		if len(dbs) == 1 {
			database = dbs[0]
		}
		if format != "SQL" && format != "CSV" {
			return nil, invalid("Only SQL and CSV files are supported.")
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		r, err := s.getLocked(project, name)
		if err != nil {
			return nil, err
		}
		if kind == "IMPORT" && str(r.spec, "masterInstanceName") != "" {
			return nil, invalid("Cannot import into a read replica.")
		}
		return s.operationInstance(project, name, kind, func(ctx context.Context) error {
			if kind == "IMPORT" {
				f, _, err := s.opts.Storage.ReadObject(bucket, object, 0)
				if err != nil {
					return err
				}
				defer f.Close()
				var in io.Reader = f
				if strings.HasSuffix(object, ".gz") {
					gz, err := gzip.NewReader(f)
					if err != nil {
						return err
					}
					defer gz.Close()
					in = gz
				}
				if format == "CSV" {
					return s.csv(ctx, project, r, database, cfg, in, nil)
				}
				if versions[str(r.spec, "databaseVersion")].engine == pgEngine {
					user := orDefault(str(cfg, "importUser"), "postgres")
					in = io.MultiReader(strings.NewReader("SET ROLE "+pgIdentifier(user)+";\n"), in)
				}
				return s.loadSQL(ctx, project, r, database, in, false)
			}
			f, err := os.CreateTemp(s.stateDir, "sql-export-*")
			if err != nil {
				return err
			}
			defer os.Remove(f.Name())
			defer f.Close()
			contentType := "application/sql"
			var out io.Writer = f
			var gz *gzip.Writer
			if strings.HasSuffix(object, ".gz") {
				gz = gzip.NewWriter(f)
				out = gz
			}
			if format == "CSV" {
				contentType = "text/csv"
				err = s.csv(ctx, project, r, database, cfg, nil, out)
			} else {
				if versions[str(r.spec, "databaseVersion")].engine == pgEngine {
					database = orDefault(database, "postgres")
				}
				err = s.dump(ctx, project, r, database, out, false)
			}
			if gz != nil {
				contentType = "application/gzip"
				err = errors.Join(err, gz.Close())
			}
			if err != nil {
				return err
			}
			if _, err = f.Seek(0, io.SeekStart); err != nil {
				return err
			}
			return s.opts.Storage.WriteObject(bucket, object, contentType, f)
		})
	}
}

func (s *Service) csv(ctx context.Context, project string, r *row, database string, cfg spec, in io.Reader, out io.Writer) error {
	switch versions[str(r.spec, "databaseVersion")].engine {
	case mysqlEngine:
		return s.mysqlCSV(ctx, project, r, database, cfg, in, out)
	case pgEngine:
	default:
		return invalid("CSV import and export require PostgreSQL or MySQL.")
	}
	cmd := pgCommand("psql", "-X", "-v", "ON_ERROR_STOP=1", "--dbname="+quoteConnValueString(orDefault(database, "postgres")))
	if in == nil {
		query := strings.TrimSuffix(strings.TrimSpace(str(cfg, "csvExportOptions", "selectQuery")), ";")
		if query == "" {
			table := str(cfg, "csvExportOptions", "table")
			if table == "" {
				return invalid("CSV export requires a SELECT query or table.")
			}
			query = "SELECT * FROM " + qualifiedName(table, pgIdentifier)
		}
		cmd = append(cmd, "-c", "COPY ("+query+") TO STDOUT WITH (FORMAT CSV)")
	} else {
		table := str(cfg, "csvImportOptions", "table")
		if table == "" {
			return invalid("CSV import requires csvImportOptions.table.")
		}

		columns := stringsFrom(path(cfg, "csvImportOptions", "columns"))
		for i, col := range columns {
			columns[i] = pgIdentifier(col)
		}
		target := qualifiedName(table, pgIdentifier)
		if len(columns) > 0 {
			target += " (" + strings.Join(columns, ",") + ")"
		}
		cmd = append(cmd, "-c", "COPY "+target+" FROM STDIN WITH (FORMAT CSV)")
	}
	return s.execStream(ctx, project, r.name, in, out, cmd...)
}

func pgIdentifier(name string) string { return `"` + strings.ReplaceAll(name, `"`, `""`) + `"` }

func (s *Service) backupFile(project string, id int64) string {
	return filepath.Join(gcplocal.ProjectDir(s.stateDir, project), "sql-backups", fmt.Sprintf("%d.sql", id))
}

func qualifiedName(name string, quote func(string) string) string {
	parts := strings.Split(name, ".")
	for i, part := range parts {
		parts[i] = quote(part)
	}
	return strings.Join(parts, ".")
}

func (s *Service) dumpMySQLUsers(ctx context.Context, project, name string, out io.Writer) ([]string, error) {
	var accounts bytes.Buffer
	err := s.mysqlSQL(ctx, project, name, `SELECT CONCAT(QUOTE(User),'@',QUOTE(Host)) FROM mysql.user
  WHERE User NOT IN ('mysql.sys','mysql.session','mysql.infoschema','gcp_local_admin','gcp_local_replication')
  AND NOT (User='root' AND Host IN ('localhost','127.0.0.1','::1')) ORDER BY User,Host`, &accounts)
	if err != nil {
		return nil, err
	}
	var grants []string
	for _, account := range strings.Split(strings.TrimSpace(accounts.String()), "\n") {
		if account == "" {
			continue
		}
		var ddl bytes.Buffer
		if err = s.mysqlSQL(ctx, project, name, "SHOW CREATE USER "+account, &ddl); err != nil {
			return nil, err
		}
		// MySQL's bootstrap includes root@% with an empty password.
		if _, err = fmt.Fprintf(out, "DROP USER IF EXISTS %s;\n%s;\n", account, strings.TrimSpace(ddl.String())); err != nil {
			return nil, err
		}
		var result bytes.Buffer
		if err = s.mysqlSQL(ctx, project, name, "SHOW GRANTS FOR "+account, &result); err != nil {
			return nil, err
		}
		for _, grant := range strings.Split(strings.TrimSpace(result.String()), "\n") {
			// Pre-8.0 SHOW GRANTS can include the password; SHOW CREATE USER
			// already contains the account authentication rules.
			if strings.HasPrefix(grant, "GRANT ") {
				grant, _, _ = strings.Cut(grant, " IDENTIFIED BY PASSWORD ")
				grants = append(grants, grant+";")
			}
		}
	}
	return grants, nil
}

type sqlLineReader struct {
	src     *bufio.Reader
	replace func(string) string
	pending string
	err     error
}

func (r *sqlLineReader) Read(p []byte) (int, error) {
	if len(r.pending) == 0 && r.err == nil {
		line, err := r.src.ReadString('\n')
		r.err = err
		r.pending = r.replace(line)
	}
	if len(r.pending) == 0 {
		return 0, r.err
	}
	n := copy(p, r.pending)
	r.pending = r.pending[n:]
	return n, nil
}
