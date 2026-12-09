package cloudsql

import (
	"context"
	"database/sql"
	"github.com/6cclab/stackyard/pkg/containers/dbserver"
)

// engine is a kind of database server gcp-local runs.
type engine struct {
	name string // "postgres" or "mysql"
	port string // the port in the container
}

// adminUser is the account gcp-local manages every server with. It is never
// listed as a Cloud SQL user.
const adminUser = "gcp_local_admin"

var (
	pgEngine    = engine{name: "postgres", port: "5432"}
	mysqlEngine = engine{name: "mysql", port: "3306"}
)

// versions maps each databaseVersion gcp-local can run to its engine and
// image.
var versions = map[string]struct {
	engine engine
	image  string
}{
	"POSTGRES_12": {pgEngine, "postgres:12.22"},
	"POSTGRES_13": {pgEngine, "postgres:13.23"},
	"POSTGRES_14": {pgEngine, "postgres:14.23"},
	"POSTGRES_15": {pgEngine, "postgres:15.18"},
	"POSTGRES_16": {pgEngine, "postgres:16.14"},
	"POSTGRES_17": {pgEngine, "postgres:17.12"},
	"MYSQL_5_7":   {mysqlEngine, "mysql:5.7.44"},
	"MYSQL_8_0":   {mysqlEngine, "mysql:8.0.46"},
	"MYSQL_8_4":   {mysqlEngine, "mysql:8.4.9"},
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
		script = `chmod 1777 /cloudsql && mkdir -p "$GCP_LOCAL_CLOUDSQL_SOCKET" && chown postgres:postgres "$GCP_LOCAL_CLOUDSQL_SOCKET" && ` +
			`exec docker-entrypoint.sh postgres -c "unix_socket_directories=/var/run/postgresql,$GCP_LOCAL_CLOUDSQL_SOCKET"`
	case "mysql":
		if len(path) > maxSocketPath {
			return nil, nil, false
		}
		script = `chmod 1777 /cloudsql && exec docker-entrypoint.sh mysqld "--socket=$GCP_LOCAL_CLOUDSQL_SOCKET"`
	default:
		return nil, nil, false
	}
	return []string{"sh", "-c", script}, map[string]string{"GCP_LOCAL_CLOUDSQL_SOCKET": path}, true
}

// PullImages are the images `stackyard gcp pull` fetches ahead of time: the
// newest PostgreSQL and MySQL gcp-local runs.
var PullImages = []string{versions["POSTGRES_16"].image, versions["MYSQL_8_0"].image}

// supportedVersions is the list for error messages.
const supportedVersions = "POSTGRES_12 through POSTGRES_17, MYSQL_5_7, MYSQL_8_0, MYSQL_8_4, SQLSERVER_2019 and SQLSERVER_2022 editions"

const AdminUser = adminUser
const superRole = "cloudsqlsuperuser"

type Database = dbserver.Database
type User = dbserver.User
type Server = dbserver.Server
type Dial = dbserver.DialFunc

var (
	ErrNotFound    = dbserver.ErrNotFound
	ErrExists      = dbserver.ErrExists
	ExecFormat     = dbserver.ExecFormat
	PostgresErr    = dbserver.PostgresErr
	quoteConnValue = dbserver.QuoteConnValue
	ident          = dbserver.QuoteIdentifier
	charsets       = dbserver.MySQLCharsets
	orDefault      = dbserver.OrDefault
)

func DialPostgres(ctx context.Context, addr, password string) (*sql.DB, error) {
	return dbserver.DialPostgres(ctx, addr, adminUser, password)
}

func canUpgrade(from, to string) bool {
	v, found := versions[to]
	if !found || v.engine != versions[from].engine {
		return false
	}
	switch v.engine {
	case pgEngine:
		return to > from
	case mysqlEngine:
		return from == "MYSQL_5_7" && to == "MYSQL_8_0" || from == "MYSQL_8_0" && to == "MYSQL_8_4"
	}
	return false
}
