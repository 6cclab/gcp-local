package aws

import (
	"database/sql"
	"os"
	"strings"
	"testing"

	"github.com/6cclab/stackyard/pkg/containers/dbserver"
)

func init() {
	if os.Getenv("STACKYARD_DOCKER_TESTS") != "1" {
		return
	}
	awsExamples = append(awsExamples, awsExample{
		dir: "rds", resources: 6,
		imports: []importCheck{
			{"aws_db_instance.postgres", "local-postgres", []string{"local-postgres"}},
			{"aws_db_instance.mysql", "local-mysql", []string{"local-mysql"}},
			{"aws_db_parameter_group.mysql", "local-mysql", []string{"max_connections"}},
			{"aws_db_subnet_group.mysql", "local-mysql", []string{"subnet-00000000000000001"}},
			{"aws_rds_cluster.postgres", "local-aurora", []string{"aurora-postgresql"}},
			{"aws_rds_cluster_instance.writer", "local-aurora-writer", []string{"local-aurora"}},
		},
		check: func(t *testing.T, _ *instance, tf func(...string) string) {
			for _, output := range []string{"postgres_address", "mysql_address", "aurora_address", "aurora_reader_address"} {
				addr := strings.TrimSpace(tf("output", "-raw", output))
				var db *sql.DB
				var err error
				if output == "mysql_address" {
					db, err = dbserver.DialMySQL(t.Context(), addr, "localadmin", "local-password")
				} else {
					db, err = dbserver.DialPostgres(t.Context(), addr, "localadmin", "local-password")
				}
				if err != nil {
					t.Fatalf("%s: %v", output, err)
				}
				var one int
				err = db.QueryRowContext(t.Context(), "SELECT 1").Scan(&one)
				if err != nil || one != 1 {
					t.Fatalf("%s: SELECT 1 = %d, %v", output, one, err)
				}
				if output == "mysql_address" {
					var maxConnections int
					if err := db.QueryRowContext(t.Context(), "SELECT @@GLOBAL.max_connections").Scan(&maxConnections); err != nil || maxConnections != 120 {
						t.Fatalf("MySQL max_connections = %d, %v", maxConnections, err)
					}
				}
				db.Close()
			}
		},
	})
}
