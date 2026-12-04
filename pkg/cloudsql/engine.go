package cloudsql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"strings"

	"github.com/go-sql-driver/mysql"
	_ "github.com/jackc/pgx/v5/stdlib"
)

func init() {
	// The driver logs every connection that closes while a server starts.
	mysql.SetLogger(log.New(io.Discard, "", 0))
}

// engine is a kind of database server local-stack runs.
type engine struct {
	name string // "postgres" or "mysql"
	port string // the port in the container
}

// adminUser is the account local-stack manages every server with. It is never
// listed as a Cloud SQL user.
const adminUser = "local_stack_admin"

var (
	pgEngine    = engine{name: "postgres", port: "5432"}
	mysqlEngine = engine{name: "mysql", port: "3306"}
)

// versions maps each databaseVersion local-stack can run to its engine and
// image.
var versions = map[string]struct {
	engine engine
	image  string
}{
	"POSTGRES_14": {pgEngine, "postgres:14"},
	"POSTGRES_15": {pgEngine, "postgres:15"},
	"POSTGRES_16": {pgEngine, "postgres:16"},
	"MYSQL_8_0":   {mysqlEngine, "mysql:8.0"},
}

// connectionName is how Cloud Run and the Cloud SQL connectors name an
// instance: PROJECT:REGION:INSTANCE.
func connectionName(project, region, name string) string {
	return project + ":" + region + ":" + name
}

// socketDir is where the Cloud SQL socket volume is mounted in a database
// server's container.
const socketDir = "/cloudsql"

// maxSocketPath is the longest path a Unix socket can have on Linux (108
// bytes with the terminating NUL).
const maxSocketPath = 107

// socketCommand starts a database server so it also listens on a Unix socket
// in the socket volume, where Cloud Run puts it: a directory named for the
// instance holding .s.PGSQL.5432 for PostgreSQL, the socket itself for MySQL.
// The volume is shared by every server (they run as different users in
// different images), so its top directory is open to all, like /tmp. Both
// servers replace a socket a killed server left (checked by hand: Docker's
// rm -f, then a start). The connection name reaches the script through the
// environment, never as shell text. ok
// is false when the socket's path would be too long for Linux to create.
func socketCommand(e engine, conn string) (command []string, env map[string]string, ok bool) {
	path := socketDir + "/" + conn
	var script string
	switch e.name {
	case "postgres":
		if len(path+"/.s.PGSQL."+e.port) > maxSocketPath {
			return nil, nil, false
		}
		script = `chmod 1777 /cloudsql && mkdir -p "$LOCAL_STACK_CLOUDSQL_SOCKET" && chown postgres:postgres "$LOCAL_STACK_CLOUDSQL_SOCKET" && ` +
			`exec docker-entrypoint.sh postgres -c "unix_socket_directories=/var/run/postgresql,$LOCAL_STACK_CLOUDSQL_SOCKET"`
	case "mysql":
		if len(path) > maxSocketPath {
			return nil, nil, false
		}
		script = `chmod 1777 /cloudsql && exec docker-entrypoint.sh mysqld "--socket=$LOCAL_STACK_CLOUDSQL_SOCKET"`
	default:
		return nil, nil, false
	}
	return []string{"sh", "-c", script}, map[string]string{"LOCAL_STACK_CLOUDSQL_SOCKET": path}, true
}

// PullImages are the images `local-stack pull` fetches ahead of time: the
// newest PostgreSQL and MySQL local-stack runs.
var PullImages = []string{versions["POSTGRES_16"].image, versions["MYSQL_8_0"].image}

// supportedVersions is the list for error messages.
const supportedVersions = "POSTGRES_14, POSTGRES_15, POSTGRES_16 and MYSQL_8_0"

// Database is a database in a server.
type Database struct{ Name, Charset, Collation string }

// User is an account in a server. Host is empty for PostgreSQL.
type User struct{ Name, Host string }

// Errors a Server returns for a database or user that doesn't exist, or
// exists already.
var (
	ErrNotFound = errors.New("not found")
	ErrExists   = errors.New("already exists")
)

// Server is a connection to a running database server, as its admin.
type Server interface {
	Databases(ctx context.Context) ([]Database, error)
	CreateDatabase(ctx context.Context, d Database) error
	DeleteDatabase(ctx context.Context, name string) error
	Users(ctx context.Context) ([]User, error)
	// CreateUser adds a user that can log in and use every database.
	CreateUser(ctx context.Context, u User, password string) error
	SetPassword(ctx context.Context, u User, password string) error
	DeleteUser(ctx context.Context, u User) error
	Close() error
}

// Dial connects to the server at addr as its admin. engine is "postgres" or
// "mysql". It fails until the server accepts logins.
type Dial func(ctx context.Context, engine, addr, adminPassword string) (Server, error)

// dial is the Dial that opens a real connection.
func dial(ctx context.Context, engine, addr, adminPassword string) (Server, error) {
	if engine == "postgres" {
		db, err := DialPostgres(ctx, addr, adminPassword)
		if err != nil {
			return nil, err
		}
		return &pgServer{db}, nil
	}
	db, err := sql.Open("mysql", fmt.Sprintf("%s:%s@tcp(%s)/?interpolateParams=true&timeout=5s&charset=utf8mb4",
		adminUser, adminPassword, addr))
	if err != nil {
		return nil, err
	}
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, err
	}
	return &mysqlServer{db}, nil
}

// AdminUser is the PostgreSQL account local-stack manages a server with
// (the one DialPostgres connects as). Services that run PostgreSQL the way
// Cloud SQL does (AlloyDB) set their server up with it.
const AdminUser = adminUser

// DialPostgres connects to the PostgreSQL server at addr (host:port) as its
// admin, and fails until the server accepts logins.
func DialPostgres(ctx context.Context, addr, adminPassword string) (*sql.DB, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	db, err := sql.Open("pgx", fmt.Sprintf("host=%s port=%s user=%s password=%s dbname=postgres sslmode=disable connect_timeout=5",
		host, port, adminUser, quoteConnValue(adminPassword)))
	if err != nil {
		return nil, err
	}
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

// ExecFormat runs a PostgreSQL statement that has to quote identifiers and
// values, which PostgreSQL only does in its own format(): the server builds
// the statement from the template (%I for an identifier, %L for a literal,
// one argument each), and nothing is spliced in here.
func ExecFormat(ctx context.Context, db *sql.DB, template string, args ...any) error {
	call := "SELECT format('" + strings.ReplaceAll(template, "'", "''") + "'"
	for i := range args {
		call += fmt.Sprintf(", $%d::text", i+1)
	}
	var stmt string
	if err := db.QueryRowContext(ctx, call+")", args...).Scan(&stmt); err != nil {
		return err
	}
	_, err := db.ExecContext(ctx, stmt)
	return err
}

// quoteConnValue quotes a value in a libpq key=value connection string.
func quoteConnValue(v string) string {
	return "'" + strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(v) + "'"
}

func orDefault(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

// ---- PostgreSQL ----

// superRole is the role every PostgreSQL user belongs to, as in Cloud SQL.
// Databases are owned by it, so any user can create tables in them.
const superRole = "cloudsqlsuperuser"

type pgServer struct{ db *sql.DB }

func (s *pgServer) Close() error { return s.db.Close() }

func (s *pgServer) exec(ctx context.Context, template string, args ...any) error {
	return ExecFormat(ctx, s.db, template, args...)
}

func (s *pgServer) Databases(ctx context.Context) ([]Database, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT datname, pg_encoding_to_char(encoding), datcollate
		FROM pg_database WHERE NOT datistemplate AND datallowconn ORDER BY datname`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Database
	for rows.Next() {
		var d Database
		if err := rows.Scan(&d.Name, &d.Charset, &d.Collation); err != nil {
			return nil, err
		}
		// Cloud SQL writes the encoding in the collation in capitals.
		d.Collation = strings.Replace(d.Collation, ".utf8", ".UTF8", 1)
		out = append(out, d)
	}
	return out, rows.Err()
}

func (s *pgServer) CreateDatabase(ctx context.Context, d Database) error {
	collation := d.Collation
	if collation == "" {
		// template0 has no locale to inherit: use template1's, which is the
		// server's.
		if err := s.db.QueryRowContext(ctx, `SELECT datcollate FROM pg_database WHERE datname = 'template1'`).Scan(&collation); err != nil {
			return err
		}
	}
	return pgErr(s.exec(ctx, "CREATE DATABASE %I OWNER "+superRole+" TEMPLATE template0 ENCODING %L LC_COLLATE %L LC_CTYPE %L",
		d.Name, orDefault(d.Charset, "UTF8"), collation, collation))
}

func (s *pgServer) DeleteDatabase(ctx context.Context, name string) error {
	return pgErr(s.exec(ctx, "DROP DATABASE %I WITH (FORCE)", name))
}

func (s *pgServer) Users(ctx context.Context) ([]User, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT rolname FROM pg_roles
		WHERE rolcanlogin AND rolname <> $1 AND rolname NOT LIKE 'pg\_%' ORDER BY rolname`, adminUser)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []User
	for rows.Next() {
		var u User
		if err := rows.Scan(&u.Name); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

func (s *pgServer) CreateUser(ctx context.Context, u User, password string) error {
	const attrs = " LOGIN CREATEDB CREATEROLE IN ROLE " + superRole
	if password == "" {
		return pgErr(s.exec(ctx, "CREATE ROLE %I"+attrs, u.Name))
	}
	return pgErr(s.exec(ctx, "CREATE ROLE %I"+attrs+" PASSWORD %L", u.Name, password))
}

func (s *pgServer) SetPassword(ctx context.Context, u User, password string) error {
	if password == "" {
		return pgErr(s.exec(ctx, "ALTER ROLE %I PASSWORD NULL", u.Name))
	}
	return pgErr(s.exec(ctx, "ALTER ROLE %I PASSWORD %L", u.Name, password))
}

func (s *pgServer) DeleteUser(ctx context.Context, u User) error {
	return pgErr(s.exec(ctx, "DROP ROLE %I", u.Name))
}

// pgErr maps PostgreSQL's error codes to ErrNotFound and ErrExists.
func pgErr(err error) error {
	var code interface{ SQLState() string }
	if errors.As(err, &code) {
		switch code.SQLState() {
		case "42P04", "42710": // duplicate database, duplicate object
			return fmt.Errorf("%w: %v", ErrExists, err)
		case "3D000", "42704": // invalid catalog name, undefined object
			return fmt.Errorf("%w: %v", ErrNotFound, err)
		}
	}
	return err
}

// ---- MySQL ----

type mysqlServer struct{ db *sql.DB }

func (s *mysqlServer) Close() error { return s.db.Close() }

// ident quotes an identifier.
func ident(name string) string { return "`" + strings.ReplaceAll(name, "`", "``") + "`" }

// charsets are the names Cloud SQL uses for MySQL's utf8 aliases.
var charsets = strings.NewReplacer("utf8mb3", "utf8")

func (s *mysqlServer) Databases(ctx context.Context) ([]Database, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT schema_name, default_character_set_name, default_collation_name
		FROM information_schema.schemata ORDER BY schema_name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Database
	for rows.Next() {
		var d Database
		if err := rows.Scan(&d.Name, &d.Charset, &d.Collation); err != nil {
			return nil, err
		}
		d.Charset, d.Collation = charsets.Replace(d.Charset), charsets.Replace(d.Collation)
		out = append(out, d)
	}
	return out, rows.Err()
}

func (s *mysqlServer) CreateDatabase(ctx context.Context, d Database) error {
	stmt := "CREATE DATABASE " + ident(d.Name) + " CHARACTER SET ?"
	args := []any{orDefault(d.Charset, "utf8")}
	if d.Collation != "" {
		stmt += " COLLATE ?"
		args = append(args, d.Collation)
	}
	_, err := s.db.ExecContext(ctx, stmt, args...)
	return mysqlCreateErr(err)
}

func (s *mysqlServer) DeleteDatabase(ctx context.Context, name string) error {
	_, err := s.db.ExecContext(ctx, "DROP DATABASE "+ident(name))
	return mysqlErr(err)
}

func (s *mysqlServer) Users(ctx context.Context) ([]User, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT User, Host FROM mysql.user
		WHERE User NOT IN ('mysql.sys', 'mysql.session', 'mysql.infoschema', ?)
		AND NOT (User = 'root' AND Host IN ('localhost', '127.0.0.1', '::1')) ORDER BY User, Host`, adminUser)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []User
	for rows.Next() {
		var u User
		if err := rows.Scan(&u.Name, &u.Host); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

func (s *mysqlServer) CreateUser(ctx context.Context, u User, password string) error {
	if _, err := s.db.ExecContext(ctx, "CREATE USER ?@? IDENTIFIED BY ?", u.Name, u.Host, password); err != nil {
		return mysqlCreateErr(err)
	}
	// Cloud SQL's users can do everything except read files and administer
	// the server.
	if _, err := s.db.ExecContext(ctx, "GRANT ALL PRIVILEGES ON *.* TO ?@? WITH GRANT OPTION", u.Name, u.Host); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, "REVOKE FILE, SUPER ON *.* FROM ?@?", u.Name, u.Host)
	return err
}

func (s *mysqlServer) SetPassword(ctx context.Context, u User, password string) error {
	_, err := s.db.ExecContext(ctx, "ALTER USER ?@? IDENTIFIED BY ?", u.Name, u.Host, password)
	return mysqlErr(err)
}

func (s *mysqlServer) DeleteUser(ctx context.Context, u User) error {
	_, err := s.db.ExecContext(ctx, "DROP USER ?@?", u.Name, u.Host)
	return mysqlErr(err)
}

// mysqlCreateErr maps the errors of creating a database or user to
// ErrExists. MySQL answers 1007 for a database that exists and 1396 for a
// user that does.
func mysqlCreateErr(err error) error {
	var me *mysql.MySQLError
	if errors.As(err, &me) && (me.Number == 1007 || me.Number == 1396) {
		return fmt.Errorf("%w: %v", ErrExists, err)
	}
	return err
}

// mysqlErr maps the errors of changing or dropping a database or user to
// ErrNotFound. MySQL answers 1008 for a database that's missing, and 1396
// for a user.
func mysqlErr(err error) error {
	var me *mysql.MySQLError
	if errors.As(err, &me) && (me.Number == 1008 || me.Number == 1396) {
		return fmt.Errorf("%w: %v", ErrNotFound, err)
	}
	return err
}

// PostgresErr maps PostgreSQL's error codes to ErrNotFound and ErrExists, for
// statements run with ExecFormat.
func PostgresErr(err error) error { return pgErr(err) }
