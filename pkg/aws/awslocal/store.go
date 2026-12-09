package awslocal

import (
	"database/sql"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/6cclab/stackyard/pkg/local"
)

// DBs opens each account's database once for a service and applies the
// service's schema steps to it (see local.Migrate).
type DBs struct {
	stateDir string
	service  string
	steps    []string

	mu  sync.Mutex
	dbs map[string]*sql.DB
}

// NewDBs returns the databases of a service whose tables are made by steps.
func NewDBs(stateDir, service string, steps []string) *DBs {
	return &DBs{stateDir: stateDir, service: service, steps: steps, dbs: map[string]*sql.DB{}}
}

// For returns an account's database, migrated.
func (d *DBs) For(account string) (*sql.DB, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if db, ok := d.dbs[account]; ok {
		return db, nil
	}
	db, err := OpenAccountDB(d.stateDir, account)
	if err != nil {
		return nil, err
	}
	if err := local.Migrate(db, d.service, d.steps); err != nil {
		db.Close()
		return nil, err
	}
	d.dbs[account] = db
	return db, nil
}

// Close closes every database opened.
func (d *DBs) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	var errs []error
	for k, db := range d.dbs {
		errs = append(errs, db.Close())
		delete(d.dbs, k)
	}
	return errors.Join(errs...)
}

// Identity is who an access key acts as.
type Session struct {
	SessionPolicy string
	PolicyARNs    []string
	Tags          map[string]string
	MFA           bool
	// MFATime is when the session's MFA code was checked (Unix seconds), for
	// aws:MultiFactorAuthAge.
	MFATime int64 `json:",omitempty"`
}

type Identity struct {
	Session
	AccessKey    string
	Secret       string
	SessionToken string
	Account      string
	Arn          string
	UserID       string
	Expires      time.Time // zero for keys that don't expire (IAM users')
}

// Credentials are the access keys aws-local has issued, kept across accounts:
// STS session credentials and IAM user keys. A request signed with one acts
// in that key's account, as its identity.
type Credentials struct {
	db *sql.DB
}

var credentialSteps = []string{
	`CREATE TABLE access_keys (
		access_key_id TEXT PRIMARY KEY,
		secret TEXT NOT NULL,
		session_token TEXT NOT NULL DEFAULT '',
		account TEXT NOT NULL,
		arn TEXT NOT NULL,
		user_id TEXT NOT NULL,
		expires INTEGER NOT NULL DEFAULT 0
	)`,
	`ALTER TABLE access_keys ADD COLUMN session TEXT NOT NULL DEFAULT '{}'`,
}

// OpenCredentials opens the global credentials table.
func OpenCredentials(stateDir string) (*Credentials, error) {
	db, err := local.OpenDB(GlobalDir(stateDir))
	if err != nil {
		return nil, err
	}
	if err := local.Migrate(db, "credentials", credentialSteps); err != nil {
		db.Close()
		return nil, err
	}
	return &Credentials{db: db}, nil
}

// Close closes the table.
func (c *Credentials) Close() error { return c.db.Close() }

// Put records an issued key.
func (c *Credentials) Put(id Identity) error {
	var exp int64
	if !id.Expires.IsZero() {
		exp = id.Expires.Unix()
	}
	session, err := json.Marshal(id.Session)
	if err != nil {
		return err
	}
	_, err = c.db.Exec(`INSERT OR REPLACE INTO access_keys (access_key_id, secret, session_token, account, arn, user_id, expires, session) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		id.AccessKey, id.Secret, id.SessionToken, id.Account, id.Arn, id.UserID, exp, string(session))
	return err
}

// Delete forgets a key.
func (c *Credentials) Delete(accessKey string) error {
	_, err := c.db.Exec(`DELETE FROM access_keys WHERE access_key_id = ?`, accessKey)
	return err
}

// Lookup finds an issued key, including expired session keys.
// The edge applies expiry when verifying a signature.
func (c *Credentials) Lookup(accessKey string) (Identity, bool) {
	id := Identity{AccessKey: accessKey}
	var exp int64
	var session string
	err := c.db.QueryRow(`SELECT secret, session_token, account, arn, user_id, expires, session FROM access_keys WHERE access_key_id = ?`, accessKey).
		Scan(&id.Secret, &id.SessionToken, &id.Account, &id.Arn, &id.UserID, &exp, &session)
	if err != nil || json.Unmarshal([]byte(session), &id.Session) != nil {
		return Identity{}, false
	}
	if exp != 0 {
		id.Expires = time.Unix(exp, 0).UTC()
	}
	return id, true
}
