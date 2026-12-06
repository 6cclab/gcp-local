package cloudsql

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"
)

const userSchema = `
CREATE TABLE sql_iam_users (
 instance TEXT NOT NULL, name TEXT NOT NULL, host TEXT NOT NULL, type TEXT NOT NULL,
 PRIMARY KEY(instance,name,host)
);`

const iamEmailSchema = `ALTER TABLE sql_iam_users ADD COLUMN iam_email TEXT NOT NULL DEFAULT '';`

const (
	builtin           = "BUILT_IN"
	iamUser           = "CLOUD_IAM_USER"
	iamServiceAccount = "CLOUD_IAM_SERVICE_ACCOUNT"
	iamGroup          = "CLOUD_IAM_GROUP"
)

func iamEnabled(sp spec) bool {
	flags, _ := path(sp, "settings", "databaseFlags").([]any)
	for _, flag := range flags {
		if f, ok := flag.(spec); ok && isIAMFlag(str(f, "name")) && strings.EqualFold(str(f, "value"), "on") {
			return true
		}
	}
	return false
}

func isIAMFlag(name string) bool {
	return name == "cloudsql.iam_authentication" || name == "cloudsql_iam_authentication"
}

func iamPassword(admin, user string) string {
	mac := hmac.New(sha256.New, []byte(admin))
	mac.Write([]byte("cloudsql-iam:" + user))
	return hex.EncodeToString(mac.Sum(nil))
}

func (s *Service) userType(project, instance string, u User) string {
	typ, _ := s.userIAM(project, instance, u)
	return typ
}

func (s *Service) userIAM(project, instance string, u User) (typ, email string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return builtin, ""
	}
	if r, err := s.getLocked(project, instance); err == nil {
		instance = orDefault(str(r.spec, "masterInstanceName"), instance)
	}
	if db.QueryRow("SELECT type,iam_email FROM sql_iam_users WHERE instance=? AND name=? AND host=?", instance, u.Name, u.Host).Scan(&typ, &email) != nil {
		return builtin, ""
	}
	return typ, email
}

func (s *Service) users(r *http.Request) ([]User, error) {
	project, instance := r.PathValue("project"), r.PathValue("instance")
	sv, _, err := s.server(r.Context(), project, instance)
	if err != nil {
		return nil, err
	}
	users, err := sv.Users(r.Context())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	rows, err := db.Query("SELECT name,host FROM sql_iam_users WHERE instance=? AND type=? ORDER BY name", instance, iamGroup)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var u User
		if err := rows.Scan(&u.Name, &u.Host); err != nil {
			return nil, err
		}
		users = append(users, u)
	}
	return users, rows.Err()
}

func (s *Service) createUser(r *http.Request, sv Server, u User, typ, password string) error {
	project, instance := r.PathValue("project"), r.PathValue("instance")
	ctx := r.Context()
	s.mu.Lock()
	defer s.mu.Unlock()
	row, err := s.getLocked(project, instance)
	if err != nil {
		return err
	}
	db, err := s.db(project)
	if err != nil {
		return err
	}
	engine := versions[str(row.spec, "databaseVersion")].engine.name
	iamEmail := ""
	if typ != builtin {
		if engine == "sqlserver" {
			return invalid("SQL Server supports built-in database logins.")
		}
		if u.Name == adminUser || password != "" {
			return invalid("Invalid request: IAM database users cannot have a password.")
		}
		if engine == "mysql" && typ != iamGroup {
			username, domain, ok := strings.Cut(u.Name, "@")
			if !ok || username == "" || domain == "" || strings.Contains(domain, "@") || u.Host != "%" {
				return invalid("Invalid request: MySQL IAM database users require a full email address and the default host.")
			}
			iamEmail = u.Name
			if typ == iamServiceAccount && strings.HasSuffix(iamEmail, ".iam") {
				iamEmail += ".gserviceaccount.com"
			}
			u.Name = username
			password = iamPassword(row.adminPassword, iamEmail)
		}
	}
	var existing string
	if db.QueryRow("SELECT type FROM sql_iam_users WHERE instance=? AND name=? AND host=?", instance, u.Name, u.Host).Scan(&existing) == nil {
		return ErrExists
	}
	if typ == iamGroup {
		users, err := sv.Users(ctx)
		if err != nil {
			return err
		}
		for _, user := range users {
			if user == u {
				return ErrExists
			}
		}
	} else {
		create := sv.CreateUser
		if iam, ok := sv.(interface {
			CreateIAMUser(context.Context, User, string) error
		}); ok && typ != builtin {
			create = iam.CreateIAMUser
		}
		if err := create(ctx, u, password); err != nil {
			return err
		}
		if err := configureUser(ctx, sv, u, row.spec); err != nil {
			return errors.Join(err, sv.DeleteUser(ctx, u))
		}
	}
	if typ != builtin {
		if _, err := db.Exec("INSERT INTO sql_iam_users (instance,name,host,type,iam_email) VALUES (?,?,?,?,?)", instance, u.Name, u.Host, typ, iamEmail); err != nil {
			if typ != iamGroup {
				return errors.Join(err, sv.DeleteUser(ctx, u))
			}
			return err
		}
	}
	return nil
}

func configureUser(ctx context.Context, sv Server, u User, sp spec) error {
	if mysql, ok := sv.(interface {
		RequireMySQLCertificate(context.Context, User, bool) error
	}); ok && sslMode(sp) == "TRUSTED_CLIENT_CERTIFICATE_REQUIRED" {
		return mysql.RequireMySQLCertificate(ctx, u, true)
	}
	return nil
}

func (s *Service) deleteUser(r *http.Request, sv Server, u User) error {
	project, instance := r.PathValue("project"), r.PathValue("instance")
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return err
	}
	var typ string
	db.QueryRow("SELECT type FROM sql_iam_users WHERE instance=? AND name=? AND host=?", instance, u.Name, u.Host).Scan(&typ)
	if typ != iamGroup {
		if err := sv.DeleteUser(r.Context(), u); err != nil {
			return err
		}
	}
	_, err = db.Exec("DELETE FROM sql_iam_users WHERE instance=? AND name=? AND host=?", instance, u.Name, u.Host)
	return err
}

func (s *Service) iamLogin(route connectorRoute, u User, typ, member, token string) bool {
	if member == "" && token != "" {
		p, err := s.opts.Tokens.Resolve(token)
		if err != nil {
			return false
		}
		member = p.Member
	}
	if !iamMatches(route.run.engine, u.Name, typ, member) {
		return false
	}
	s.mu.Lock()
	row, err := s.getLocked(route.project, route.instance)
	s.mu.Unlock()
	if err != nil || !iamEnabled(row.spec) {
		return false
	}
	if route.run.engine == "mysql" {
		_, expected := s.userIAM(route.project, route.instance, u)
		_, email, _ := strings.Cut(member, ":")
		if expected == "" || !strings.EqualFold(expected, email) {
			return false
		}
	}
	if s.opts.Allowed == nil {
		return true
	}
	resource := "projects/" + route.project + "/instances/" + route.instance
	return s.opts.Allowed(member, "cloudsql.instances.connect", resource) && s.opts.Allowed(member, "cloudsql.instances.login", resource)
}

func iamMatches(engine, name, typ, member string) bool {
	kind, email, _ := strings.Cut(member, ":")
	switch typ {
	case iamUser:
		if kind != "user" {
			return false
		}
	case iamServiceAccount:
		if kind != "serviceAccount" {
			return false
		}
		if engine == "postgres" {
			email = strings.TrimSuffix(email, ".gserviceaccount.com")
		}
	default:
		return false
	}
	if engine == "mysql" {
		email, _, _ = strings.Cut(email, "@")
	}
	return email != "" && strings.EqualFold(name, email)
}

func copyIAMUsers(db *sql.DB, source, destination string) error {
	_, err := db.Exec(`INSERT OR REPLACE INTO sql_iam_users(instance,name,host,type,iam_email)
 SELECT ?,name,host,type,iam_email FROM sql_iam_users WHERE instance=?`, destination, source)
	return err
}
