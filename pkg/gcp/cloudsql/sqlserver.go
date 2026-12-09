package cloudsql

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf16"

	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/containers/dbserver"
)

var sqlServerEngine = engine{name: "sqlserver", port: "1433"}

func init() {
	for year, tag := range map[string]string{"2019": "2019-CU32-ubuntu-20.04", "2022": "2022-CU24-ubuntu-22.04"} {
		for _, edition := range []string{"STANDARD", "ENTERPRISE", "EXPRESS", "WEB"} {
			versions["SQLSERVER_"+year+"_"+edition] = struct {
				engine engine
				image  string
			}{sqlServerEngine, "mcr.microsoft.com/mssql/server:" + tag}
		}
	}
}

type sqlServerRuntime interface {
	streamRuntime
	PullPlatform(context.Context, string, string, *bytes.Buffer) error
}

func (s *Service) upSQLServer(ctx context.Context, project, name string, sp spec, rn *run, port int, password, root string) (string, Server, error) {
	rt, ok := s.opts.Runtime.(sqlServerRuntime)
	if !ok {
		return "", nil, fmt.Errorf("SQL Server requires Docker with linux/amd64 support")
	}
	version := str(sp, "databaseVersion")
	image := versions[version].image
	if err := rt.PullPlatform(ctx, image, "linux/amd64", new(bytes.Buffer)); err != nil {
		return "", nil, fmt.Errorf("SQL Server needs a Docker host that can run linux/amd64 containers, including amd64 emulation on arm64: %w", err)
	}
	dir := s.dataDir(project, name)
	data := filepath.Join(dir, "data")
	if err := os.MkdirAll(data, 0770); err != nil {
		return "", nil, err
	}
	if port == 0 {
		port = 1433
	}
	c := containers.Container{
		Image: image, Name: containerName(s.stateKey, project, name), Labels: s.labels(), Platform: "linux/amd64",
		Port: "1433", HostPort: fmt.Sprint(port), Unpublished: privateOnly(sp),
		Mounts:  map[string]string{data: "/var/opt/mssql"},
		Env:     map[string]string{"ACCEPT_EULA": "Y", "MSSQL_PID": "Developer", "MSSQL_SA_PASSWORD": "Local-Sql1!" + password},
		Command: []string{"sh", "-ec", "chown -R 10001:0 /var/opt/mssql; exec setpriv --reuid=10001 --regid=0 --clear-groups /opt/mssql/bin/sqlservr"},
		User:    "0:0",
	}
	if c.Unpublished {
		c.Network = "none"
		c.HostPort = ""
	}
	s.mu.Lock()
	ca, err := s.caLocked(project, name)
	s.mu.Unlock()
	if err != nil {
		return "", nil, err
	}
	if err = prepareConnectorCert(sp, rn, ca); err != nil {
		return "", nil, err
	}
	rn.localDial = s.containerDial(c)
	server := &sqlServer{exec: rt, name: c.Name}
	addr, sv, err := dbserver.Start(ctx, s.opts.Runtime, c, dir, "", s.opts.StartTimeout, func(ctx context.Context, _ string) (Server, error) {
		if _, err := server.query(ctx, "SELECT 1"); err != nil {
			return nil, err
		}
		return server, nil
	})
	if err != nil {
		return addr, sv, fmt.Errorf("SQL Server failed to start. Verify Docker can run linux/amd64 containers and has at least 2 GiB of memory available: %w", err)
	}
	rn.dial = s.backendDial(c, addr)
	if root != "" {
		if _, err = server.query(ctx, "IF SUSER_ID(N'sqlserver') IS NULL CREATE LOGIN [sqlserver] WITH PASSWORD = "+tsLiteral(root)); err == nil {
			_, err = server.query(ctx, "ALTER SERVER ROLE [sysadmin] ADD MEMBER [sqlserver]")
		}
		if err != nil {
			_ = s.opts.Runtime.Stop(ctx, c.Name)
			return "", nil, err
		}
	}
	return addr, sv, nil
}

type sqlServer struct {
	exec streamRuntime
	name string
}

func tsIdent(v string) string     { return "[" + strings.ReplaceAll(v, "]", "]]") + "]" }
func tsLiteral(v string) string   { return "N'" + strings.ReplaceAll(v, "'", "''") + "'" }
func (s *sqlServer) Close() error { return nil }

// Encode dynamic SQL so sqlcmd only sees a fixed batch and does not
// interpret newline-delimited sqlcmd directives in a database identifier.
func sqlServerBatch(query string) string {
	text := utf16.Encode([]rune(query))
	raw := make([]byte, 2*len(text))
	for i, unit := range text {
		binary.LittleEndian.PutUint16(raw[2*i:], unit)
	}
	return "SET NOCOUNT ON; DECLARE @query nvarchar(max)=CONVERT(nvarchar(max),0x" + hex.EncodeToString(raw) + "); EXEC sys.sp_executesql @query;\nGO\n"
}

func (s *sqlServer) query(ctx context.Context, query string) ([]string, error) {
	var out bytes.Buffer
	err := s.exec.ExecStream(ctx, s.name, strings.NewReader(sqlServerBatch(query)), &out,
		"sh", "-ec", `tool=/opt/mssql-tools18/bin/sqlcmd
[ -x "$tool" ] || tool=/opt/mssql-tools/bin/sqlcmd
export SQLCMDPASSWORD="$MSSQL_SA_PASSWORD"
exec "$tool" -S localhost -U sa -C -b -x -h -1 -W -s "|" -r 1`)
	if err != nil {
		return nil, err
	}
	text := strings.TrimSpace(out.String())
	if text == "" {
		return nil, nil
	}
	return strings.Split(text, "\n"), nil
}

func (s *sqlServer) Databases(ctx context.Context) ([]Database, error) {
	rows, err := s.query(ctx, "SELECT name, collation_name FROM sys.databases WHERE database_id > 4 ORDER BY name")
	var out []Database
	for _, line := range rows {
		name, collation, _ := strings.Cut(strings.TrimSpace(line), "|")
		out = append(out, Database{Name: name, Collation: collation})
	}
	return out, err
}

func (s *sqlServer) CreateDatabase(ctx context.Context, d Database) error {
	dbs, err := s.Databases(ctx)
	if err != nil {
		return err
	}
	for _, db := range dbs {
		if strings.EqualFold(db.Name, d.Name) {
			return ErrExists
		}
	}
	_, err = s.query(ctx, "CREATE DATABASE "+tsIdent(d.Name))
	return err
}

func (s *sqlServer) DeleteDatabase(ctx context.Context, name string) error {
	dbs, err := s.Databases(ctx)
	if err != nil {
		return err
	}
	for _, db := range dbs {
		if strings.EqualFold(db.Name, name) {
			_, err = s.query(ctx, "DROP DATABASE "+tsIdent(name))
			return err
		}
	}
	return ErrNotFound
}

func (s *sqlServer) Users(ctx context.Context) ([]User, error) {
	rows, err := s.query(ctx, "SELECT name FROM sys.sql_logins WHERE name <> N'sa' AND LEFT(name, 2) <> N'##' ORDER BY name")
	var out []User
	for _, name := range rows {
		out = append(out, User{Name: strings.TrimSpace(name)})
	}
	return out, err
}

func (s *sqlServer) loginExists(ctx context.Context, name string) (bool, error) {
	rows, err := s.query(ctx, "SELECT 1 FROM sys.sql_logins WHERE name = "+tsLiteral(name))
	return len(rows) > 0, err
}

func (s *sqlServer) CreateUser(ctx context.Context, u User, password string) error {
	exists, err := s.loginExists(ctx, u.Name)
	if err != nil {
		return err
	}
	if exists {
		return ErrExists
	}
	_, err = s.query(ctx, "CREATE LOGIN "+tsIdent(u.Name)+" WITH PASSWORD = "+tsLiteral(password)+"; ALTER SERVER ROLE [dbcreator] ADD MEMBER "+tsIdent(u.Name))
	return err
}

func (s *sqlServer) SetPassword(ctx context.Context, u User, password string) error {
	exists, err := s.loginExists(ctx, u.Name)
	if err != nil {
		return err
	}
	if !exists || strings.EqualFold(u.Name, "sa") {
		return ErrNotFound
	}
	_, err = s.query(ctx, "ALTER LOGIN "+tsIdent(u.Name)+" WITH PASSWORD = "+tsLiteral(password))
	return err
}

func (s *sqlServer) DeleteUser(ctx context.Context, u User) error {
	exists, err := s.loginExists(ctx, u.Name)
	if err != nil {
		return err
	}
	if !exists || strings.EqualFold(u.Name, "sa") {
		return ErrNotFound
	}
	_, err = s.query(ctx, "DROP LOGIN "+tsIdent(u.Name))
	return err
}

var _ Server = (*sqlServer)(nil)
