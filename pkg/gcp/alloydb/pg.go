package alloydb

import (
	"context"
	"database/sql"
	"strings"

	"github.com/6cclab/stackyard/pkg/gcp/cloudsql"
)

// Account is a user in a cluster's server: its login name and the roles it
// belongs to.
type Account struct {
	Name  string
	Roles []string
	IAM   bool
}

// Postgres is a connection to a cluster's server, as its admin. The same
// PostgreSQL server Cloud SQL runs serves AlloyDB users, over its own protocol.
type Postgres interface {
	// Accounts lists the users that can log in, except gcp-local's own.
	Accounts(ctx context.Context) ([]Account, error)
	// CreateUser adds a user that can log in. It returns cloudsql.ErrExists
	// when the name is taken.
	CreateUser(ctx context.Context, name, password string) error
	SetPassword(ctx context.Context, name, password string) error
	// Grant and Revoke change a user's roles. They return cloudsql.ErrNotFound
	// for a user or role that doesn't exist.
	Grant(ctx context.Context, role, user string) error
	Revoke(ctx context.Context, role, user string) error
	// DeleteUser returns cloudsql.ErrNotFound for a user that doesn't exist.
	DeleteUser(ctx context.Context, name string) error
	Close() error
}

// Dial connects to the server at addr (host:port) as its admin. It fails until
// the server accepts logins.
type Dial func(ctx context.Context, addr, adminPassword string) (Postgres, error)

func dial(ctx context.Context, addr, adminPassword string) (Postgres, error) {
	db, err := cloudsql.DialPostgres(ctx, addr, adminPassword)
	if err != nil {
		return nil, err
	}
	return &pgServer{db}, nil
}

type pgServer struct{ db *sql.DB }

func (s *pgServer) Close() error { return s.db.Close() }

func (s *pgServer) exec(ctx context.Context, template string, args ...any) error {
	return cloudsql.PostgresErr(cloudsql.ExecFormat(ctx, s.db, template, args...))
}

func (s *pgServer) Accounts(ctx context.Context) ([]Account, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT r.rolname, coalesce(string_agg(g.rolname, ',' ORDER BY g.rolname), ''),
 coalesce(shobj_description(r.oid, 'pg_authid') = $2, false)
		FROM pg_roles r
		LEFT JOIN pg_auth_members m ON m.member = r.oid
		LEFT JOIN pg_roles g ON g.oid = m.roleid
		WHERE r.rolcanlogin AND r.rolname <> $1 AND r.rolname NOT LIKE 'pg\_%'
		GROUP BY r.oid, r.rolname ORDER BY r.rolname`, localAdmin, iamRoleComment)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Account
	for rows.Next() {
		var a Account
		var roles string
		if err := rows.Scan(&a.Name, &roles, &a.IAM); err != nil {
			return nil, err
		}
		if roles != "" {
			a.Roles = strings.Split(roles, ",")
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func (s *pgServer) CreateUser(ctx context.Context, name, password string) error {
	if password == "" {
		return s.exec(ctx, "CREATE ROLE %I LOGIN", name)
	}
	return s.exec(ctx, "CREATE ROLE %I LOGIN PASSWORD %L", name, password)
}

func (s *pgServer) SetPassword(ctx context.Context, name, password string) error {
	if password == "" {
		return s.exec(ctx, "ALTER ROLE %I PASSWORD NULL", name)
	}
	return s.exec(ctx, "ALTER ROLE %I PASSWORD %L", name, password)
}

func (s *pgServer) Grant(ctx context.Context, role, user string) error {
	return s.exec(ctx, "GRANT %I TO %I", role, user)
}

func (s *pgServer) Revoke(ctx context.Context, role, user string) error {
	return s.exec(ctx, "REVOKE %I FROM %I", role, user)
}

func (s *pgServer) DeleteUser(ctx context.Context, name string) error {
	return s.exec(ctx, "DROP ROLE %I", name)
}
