package cloudsql

import (
	"net/http/httptest"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/6cclab/stackyard/pkg/containers"
	"google.golang.org/api/option"
	sqladmin "google.golang.org/api/sqladmin/v1beta4"
)

func TestDockerSQLServer(t *testing.T) {
	dockerTest(t)
	info, err := exec.CommandContext(t.Context(), "docker", "info", "--format", "{{.Architecture}} {{.MemTotal}}").Output()
	if err != nil {
		t.Fatal(err)
	}
	host := strings.Fields(string(info))
	if len(host) != 2 {
		t.Fatalf("unexpected Docker info: %s", info)
	}
	memory, err := strconv.ParseUint(host[1], 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	if memory < 2<<30 {
		t.Skip("Docker has less than 2 GiB available for SQL Server")
	}
	arm := host[0] == "aarch64" || host[0] == "arm64"

	svc, err := Open(t.TempDir(), Options{Runtime: &containers.Docker{}, StartTimeout: 35 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { svc.Close() })
	h, err := svc.Handler()
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(h)
	t.Cleanup(server.Close)
	api, err := sqladmin.NewService(t.Context(), option.WithEndpoint(server.URL), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	op, err := api.Instances.Insert(project, &sqladmin.DatabaseInstance{
		Name: "mssql", DatabaseVersion: "SQLSERVER_2022_STANDARD", RootPassword: "Root-Password1!",
		Settings: &sqladmin.Settings{Tier: "db-custom-2-7680"},
	}).Do()
	if err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(5 * time.Minute); op.Status != "DONE"; {
		if time.Now().After(deadline) {
			t.Fatal("SQL Server creation timed out")
		}
		op, err = api.Operations.Get(project, op.Name).Do()
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(250 * time.Millisecond)
	}
	if op.Error != nil {
		for _, failure := range op.Error.Errors {
			if arm && (strings.Contains(failure.Message, "Verify Docker can run linux/amd64") || strings.Contains(failure.Message, "including amd64 emulation on arm64")) {
				t.Skipf("SQL Server cannot start on this Docker runtime: %s", failure.Message)
			}
		}
		t.Fatalf("create SQL Server: %v", op.Error)
	}
	done := doneFn(t, api)
	done(api.Databases.Insert(project, "mssql", &sqladmin.Database{Name: "orders"}).Do())
	done(api.Users.Insert(project, "mssql", &sqladmin.User{Name: "app", Password: "Client-Password1!"}).Do())
	var out strings.Builder
	err = svc.execStream(t.Context(), project, "mssql", strings.NewReader("SET NOCOUNT ON; SELECT DB_NAME();\n"), &out,
		"sh", "-ec", `export SQLCMDPASSWORD="Client-Password1!"; exec /opt/mssql-tools18/bin/sqlcmd -S localhost -U app -d master -C -b -h -1 -W`)
	if err != nil || !strings.Contains(out.String(), "master") {
		t.Fatalf("SQL Server login: %q, %v", out.String(), err)
	}
	done(api.Instances.Delete(project, "mssql").Do())
}
