package dbserver

import (
	"context"
	"crypto/tls"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

func init() {
	// The driver logs every connection that closes while a server starts.
	mysql.SetLogger(log.New(io.Discard, "", 0))
}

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
type DialFunc func(ctx context.Context, engine, addr, adminPassword string) (Server, error)

// DialAdmin opens a real connection with the administrative credentials.
func DialAdmin(ctx context.Context, engine, addr, adminUser, adminPassword, owner string) (Server, error) {
	if engine == "postgres" {
		db, err := DialPostgres(ctx, addr, adminUser, adminPassword)
		if err != nil {
			return nil, err
		}
		return &pgServer{db: db, admin: adminUser, owner: owner}, nil
	}
	db, err := DialMySQL(ctx, addr, adminUser, adminPassword)
	if err != nil {
		return nil, err
	}
	return &mysqlServer{db: db, admin: adminUser}, nil
}

func DialMySQL(ctx context.Context, addr, user, password string) (*sql.DB, error) {
	cfg := mysql.NewConfig()
	cfg.User, cfg.Passwd, cfg.Net, cfg.Addr = user, password, "tcp", addr
	cfg.InterpolateParams = true
	cfg.Timeout = 5 * time.Second
	cfg.Params = map[string]string{"charset": "utf8mb4"}
	db, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		return nil, err
	}
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

// DialPostgres connects to the PostgreSQL server at addr (host:port) as its
// admin, and fails until the server accepts logins.
func DialPostgres(ctx context.Context, addr, adminUser, adminPassword string) (*sql.DB, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	db, err := sql.Open("pgx", fmt.Sprintf("host=%s port=%s user=%s password=%s dbname=postgres sslmode=disable connect_timeout=5",
		host, port, QuoteConnValue(adminUser), QuoteConnValue(adminPassword)))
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

// QuoteConnValue quotes a value in a libpq key=value connection string.
func QuoteConnValue(v string) string {
	return "'" + strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(v) + "'"
}

func OrDefault(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

// ---- PostgreSQL ----

type pgServer struct {
	db           *sql.DB
	admin, owner string
}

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
	return pgErr(s.exec(ctx, "CREATE DATABASE %I OWNER %I TEMPLATE template0 ENCODING %L LC_COLLATE %L LC_CTYPE %L",
		d.Name, OrDefault(s.owner, s.admin), OrDefault(d.Charset, "UTF8"), collation, collation))
}

func (s *pgServer) DeleteDatabase(ctx context.Context, name string) error {
	err := s.exec(ctx, "DROP DATABASE %I WITH (FORCE)", name)
	var state interface{ SQLState() string }
	if errors.As(err, &state) && state.SQLState() == "42601" {
		// PostgreSQL 12 does not have DROP DATABASE WITH (FORCE).
		if _, err = s.db.ExecContext(ctx, "SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname=$1 AND pid<>pg_backend_pid()", name); err != nil {
			return pgErr(err)
		}
		err = s.exec(ctx, "DROP DATABASE %I", name)
	}
	return pgErr(err)
}

func (s *pgServer) Users(ctx context.Context) ([]User, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT rolname FROM pg_roles
		WHERE rolcanlogin AND rolname <> $1 AND rolname NOT LIKE 'pg\_%' ORDER BY rolname`, s.admin)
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
	attrs := " LOGIN CREATEDB CREATEROLE"
	args := []any{u.Name}
	if s.owner != "" {
		attrs += " IN ROLE %I"
		args = append(args, s.owner)
	}
	if password == "" {
		return pgErr(s.exec(ctx, "CREATE ROLE %I"+attrs, args...))
	}
	return pgErr(s.exec(ctx, "CREATE ROLE %I"+attrs+" PASSWORD %L", append(args, password)...))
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

type mysqlServer struct {
	db    *sql.DB
	admin string
}

func (s *mysqlServer) Close() error { return s.db.Close() }

// QuoteIdentifier quotes a MySQL identifier.
func QuoteIdentifier(name string) string { return "`" + strings.ReplaceAll(name, "`", "``") + "`" }

// MySQLCharsets maps MySQL's utf8 aliases to the names Cloud SQL exposes.
var MySQLCharsets = strings.NewReplacer("utf8mb3", "utf8")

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
		d.Charset, d.Collation = MySQLCharsets.Replace(d.Charset), MySQLCharsets.Replace(d.Collation)
		out = append(out, d)
	}
	return out, rows.Err()
}

func (s *mysqlServer) CreateDatabase(ctx context.Context, d Database) error {
	stmt := "CREATE DATABASE " + QuoteIdentifier(d.Name) + " CHARACTER SET ?"
	args := []any{OrDefault(d.Charset, "utf8")}
	if d.Collation != "" {
		stmt += " COLLATE ?"
		args = append(args, d.Collation)
	}
	_, err := s.db.ExecContext(ctx, stmt, args...)
	return mysqlCreateErr(err)
}

func (s *mysqlServer) DeleteDatabase(ctx context.Context, name string) error {
	_, err := s.db.ExecContext(ctx, "DROP DATABASE "+QuoteIdentifier(name))
	return mysqlErr(err)
}

func (s *mysqlServer) Users(ctx context.Context) ([]User, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT User, Host FROM mysql.user
		WHERE User NOT IN ('mysql.sys', 'mysql.session', 'mysql.infoschema', 'gcp_local_replication', ?)
		AND NOT (User = 'root' AND Host IN ('localhost', '127.0.0.1', '::1')) ORDER BY User, Host`, s.admin)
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

// DialAdminWithTransport opens a TLS database connection over dial.
func DialAdminWithTransport(ctx context.Context, engine, addr, user, password, owner string, dial func(context.Context) (net.Conn, error), tlsConfig *tls.Config) (Server, error) {
	var db *sql.DB
	if engine == "postgres" {
		cfg, err := pgx.ParseConfig("host=localhost user=" + QuoteConnValue(user) + " password=" + QuoteConnValue(password) + " dbname=postgres sslmode=require connect_timeout=5")
		if err != nil {
			return nil, err
		}
		cfg.TLSConfig = tlsConfig
		cfg.DialFunc = func(ctx context.Context, _, _ string) (net.Conn, error) { return dial(ctx) }
		db = stdlib.OpenDB(*cfg)
	} else {
		cfg := mysql.NewConfig()
		cfg.User, cfg.Passwd, cfg.Net, cfg.Addr = user, password, "tcp", addr
		cfg.TLS, cfg.InterpolateParams, cfg.Timeout = tlsConfig, true, 5*time.Second
		if err := cfg.Apply(mysql.Charset("utf8mb4", "")); err != nil {
			return nil, err
		}
		cfg.DialFunc = func(ctx context.Context, _, _ string) (net.Conn, error) { return dial(ctx) }
		connector, err := mysql.NewConnector(cfg)
		if err != nil {
			return nil, err
		}
		db = sql.OpenDB(connector)
	}
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, err
	}
	if engine == "postgres" {
		return &pgServer{db: db, admin: user, owner: owner}, nil
	}
	return &mysqlServer{db: db, admin: user}, nil
}

// CreateIAMUser creates a PostgreSQL role with certificate authentication and no database grants.
func (s *pgServer) CreateIAMUser(ctx context.Context, u User, _ string) error {
	if _, err := s.db.ExecContext(ctx, "DO $$ BEGIN CREATE ROLE cloudsql_iam_users NOLOGIN; EXCEPTION WHEN duplicate_object THEN NULL; END $$"); err != nil {
		return err
	}
	return pgErr(s.exec(ctx, "CREATE ROLE %I LOGIN IN ROLE cloudsql_iam_users", u.Name))
}

// CreateIAMUser creates a MySQL account with a password known only to the local tunnel.
func (s *mysqlServer) CreateIAMUser(ctx context.Context, u User, password string) error {
	_, err := s.db.ExecContext(ctx, "CREATE USER ?@? IDENTIFIED BY ?", u.Name, u.Host, password)
	return mysqlCreateErr(err)
}

// RequireMySQLCertificate sets the native client certificate requirement.
func (s *mysqlServer) RequireMySQLCertificate(ctx context.Context, u User, require bool) error {
	clause := " NONE"
	if require {
		clause = " X509"
	}
	_, err := s.db.ExecContext(ctx, "ALTER USER ?@? REQUIRE"+clause, u.Name, u.Host)
	return err
}

// SetMySQLCertificatePolicy applies the instance's policy to existing users.
func (s *mysqlServer) SetMySQLCertificatePolicy(ctx context.Context, require bool) error {
	users, err := s.Users(ctx)
	if err != nil {
		return err
	}
	for _, u := range append(users, User{Name: s.admin, Host: "%"}) {
		if err := s.RequireMySQLCertificate(ctx, u, require); err != nil {
			return err
		}
	}
	return nil
}
