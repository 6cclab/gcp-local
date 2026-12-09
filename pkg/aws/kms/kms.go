// Package kms emulates AWS KMS (awsJson 1.1, target prefix TrentService).
// Keys are real: symmetric keys encrypt with AES-256-GCM, asymmetric keys
// are RSA and ECDSA keys, HMAC keys are random bytes. Key material is
// sealed (pkg/seal) in the account's SQLite database, so a copied state
// directory doesn't give up the keys without the seal key file.
//
// KMS is regional: every row is keyed by region. Policies and grants are
// stored and returned, not enforced.
package kms

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
	"github.com/6cclab/stackyard/pkg/seal"
)

// TargetPrefix is KMS's X-Amz-Target prefix.
const TargetPrefix = "TrentService"

var steps = []string{
	`CREATE TABLE kms_keys (
		region TEXT NOT NULL,
		key_id TEXT NOT NULL,
		data TEXT NOT NULL,
		PRIMARY KEY (region, key_id)
	)`,
	`CREATE TABLE kms_aliases (
		region TEXT NOT NULL,
		name TEXT NOT NULL,
		key_id TEXT NOT NULL,
		data TEXT NOT NULL,
		PRIMARY KEY (region, name)
	)`,
}

// Service is KMS.
type Service struct {
	authorizeForwarded func(context.Context, string, string, string, string) error
	dbs                *awslocal.DBs
	stateDir           string
	sealer             *seal.Sealer
	now                func() time.Time
	table              *protocol.Table
}

// Open opens KMS's state. The seal key sits in the state directory's global
// folder and is shared with the other services that keep secrets at rest.
func Open(stateDir string, _ *awslocal.Targets, now func() time.Time) (*Service, error) {
	if now == nil {
		now = time.Now
	}
	sealer, err := seal.FromFile(filepath.Join(awslocal.GlobalDir(stateDir), "seal.key"))
	if err != nil {
		return nil, fmt.Errorf("open the seal key: %w", err)
	}
	s := &Service{dbs: awslocal.NewDBs(stateDir, "kms", steps), stateDir: stateDir, sealer: sealer, now: now, table: protocol.NewTable("kms")}
	s.registerKeys()
	s.registerAliases()
	s.registerPolicy()
	s.registerRotation()
	s.registerTags()
	s.registerGrants()
	s.registerRetirable()
	s.registerCrypto()
	return s, nil
}

// Close closes the databases.
func (s *Service) Close() error { return s.dbs.Close() }

// Table is KMS's operations.
func (s *Service) Table() *protocol.Table { return s.table }

// Handler serves KMS over awsJson 1.1.
func (s *Service) Handler() http.Handler { return protocol.JSONHandler(s.table, TargetPrefix, "1.1") }

func kerr(code, format string, args ...any) *protocol.Error {
	return protocol.Errorf(http.StatusBadRequest, code, format, args...)
}

func invalid(format string, args ...any) *protocol.Error {
	return kerr("ValidationException", format, args...)
}

// Tag is a KMS tag.
type Tag struct {
	TagKey   string `json:"TagKey"`
	TagValue string `json:"TagValue"`
}

// KeyMetadata is KMS's KeyMetadata shape.
type KeyMetadata struct {
	AWSAccountId                string                    `json:"AWSAccountId"`
	KeyId                       string                    `json:"KeyId"`
	Arn                         string                    `json:"Arn"`
	CreationDate                protocol.Time             `json:"CreationDate"`
	Enabled                     bool                      `json:"Enabled"`
	Description                 string                    `json:"Description"`
	KeyUsage                    string                    `json:"KeyUsage"`
	KeyState                    string                    `json:"KeyState"`
	DeletionDate                *protocol.Time            `json:"DeletionDate,omitempty"`
	Origin                      string                    `json:"Origin"`
	KeyManager                  string                    `json:"KeyManager"`
	CustomerMasterKeySpec       string                    `json:"CustomerMasterKeySpec"`
	KeySpec                     string                    `json:"KeySpec"`
	EncryptionAlgorithms        []string                  `json:"EncryptionAlgorithms,omitempty"`
	SigningAlgorithms           []string                  `json:"SigningAlgorithms,omitempty"`
	MacAlgorithms               []string                  `json:"MacAlgorithms,omitempty"`
	MultiRegion                 bool                      `json:"MultiRegion"`
	MultiRegionConfiguration    *multiRegionConfiguration `json:"MultiRegionConfiguration,omitempty"`
	PendingDeletionWindowInDays int                       `json:"PendingDeletionWindowInDays,omitempty"`
}

type multiRegionConfiguration struct {
	MultiRegionKeyType string `json:"MultiRegionKeyType"`
	PrimaryKey         struct {
		Arn    string `json:"Arn"`
		Region string `json:"Region"`
	} `json:"PrimaryKey"`
}

type keyRec struct {
	Meta   KeyMetadata `json:"meta"`
	Policy string      `json:"policy"`
	// Material is the key material, sealed.
	Material        []byte         `json:"material"`
	RotationEnabled bool           `json:"rotation_enabled,omitempty"`
	RotationDays    int            `json:"rotation_days,omitempty"`
	NextRotation    *protocol.Time `json:"next_rotation,omitempty"`
	Tags            []Tag          `json:"tags,omitempty"`
	Grants          []grantRec     `json:"grants,omitempty"`
}

type aliasRec struct {
	AliasName       string         `json:"AliasName"`
	AliasArn        string         `json:"AliasArn"`
	TargetKeyId     string         `json:"TargetKeyId"`
	CreationDate    protocol.Time  `json:"CreationDate"`
	LastUpdatedDate *protocol.Time `json:"LastUpdatedDate,omitempty"`
}

func keyArn(region, account, id string) string {
	return "arn:aws:kms:" + region + ":" + account + ":key/" + id
}

func aliasArn(region, account, name string) string {
	return "arn:aws:kms:" + region + ":" + account + ":" + name
}

// target is what a KeyId (or alias) points at.
type target struct {
	account, region string
	id              string // a key id, when the reference names a key
	alias           string // "alias/name", when it names an alias
}

var keyIDPattern = regexp.MustCompile(`^(mrk-)?[0-9a-f]{8}-?[0-9a-f]{4}-?[0-9a-f]{4}-?[0-9a-f]{4}-?[0-9a-f]{12}$|^mrk-[0-9a-f]{32}$`)

// parseRef reads a KeyId: a key id, a key ARN, an alias name or an alias ARN.
// The ARN's account and region win over the caller's, so one account's key
// can be named from another.
func parseRef(c protocol.Caller, ref string) (target, error) {
	t := target{account: c.Account, region: c.Region}
	switch {
	case ref == "":
		return t, invalid("1 validation error detected: Value null at 'keyId' failed to satisfy constraint: Member must not be null")
	case strings.HasPrefix(ref, "arn:"):
		parts := strings.SplitN(ref, ":", 6)
		if len(parts) != 6 || parts[2] != "kms" || !awslocal.ValidAccount(parts[4]) {
			return t, kerr("NotFoundException", "Invalid arn %s", ref)
		}
		t.region, t.account = parts[3], parts[4]
		kind, name, _ := strings.Cut(parts[5], "/")
		switch kind {
		case "key":
			t.id = name
		case "alias":
			t.alias = "alias/" + name
		default:
			return t, kerr("NotFoundException", "Invalid arn %s", ref)
		}
	case strings.HasPrefix(ref, "alias/"):
		t.alias = ref
	default:
		t.id = ref
	}
	return t, nil
}

type querier interface {
	QueryRowContext(ctx context.Context, q string, args ...any) *sql.Row
	QueryContext(ctx context.Context, q string, args ...any) (*sql.Rows, error)
}

func notFoundKey(account, region, id string) error {
	return kerr("NotFoundException", "Key '%s' does not exist", keyArn(region, account, id))
}

func loadKey(ctx context.Context, q querier, account, region, id string) (*keyRec, error) {
	var data string
	err := q.QueryRowContext(ctx, `SELECT data FROM kms_keys WHERE region = ? AND key_id = ?`, region, id).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, notFoundKey(account, region, id)
	}
	if err != nil {
		return nil, err
	}
	var r keyRec
	return &r, json.Unmarshal([]byte(data), &r)
}

func saveKey(ctx context.Context, tx *sql.Tx, region string, r *keyRec) error {
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT OR REPLACE INTO kms_keys (region, key_id, data) VALUES (?, ?, ?)`, region, r.Meta.KeyId, string(data))
	return err
}

func loadAlias(ctx context.Context, q querier, account, region, name string) (*aliasRec, error) {
	var data string
	err := q.QueryRowContext(ctx, `SELECT data FROM kms_aliases WHERE region = ? AND name = ?`, region, name).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, kerr("NotFoundException", "Alias %s is not found.", aliasArn(region, account, name))
	}
	if err != nil {
		return nil, err
	}
	var a aliasRec
	return &a, json.Unmarshal([]byte(data), &a)
}

// find resolves a reference to its key.
func find(ctx context.Context, q querier, t target) (*keyRec, error) {
	if t.alias != "" {
		a, err := loadAlias(ctx, q, t.account, t.region, t.alias)
		if err != nil {
			return nil, err
		}
		return loadKey(ctx, q, t.account, t.region, a.TargetKeyId)
	}
	return loadKey(ctx, q, t.account, t.region, t.id)
}

// lookup reads the key a reference names.
func (s *Service) lookup(ctx context.Context, c protocol.Caller, ref string) (*keyRec, target, error) {
	t, err := parseRef(c, ref)
	if err != nil {
		return nil, t, err
	}
	db, err := s.dbs.For(t.account)
	if err != nil {
		return nil, t, err
	}
	r, err := find(ctx, db, t)
	return r, t, err
}

// modify changes the key a reference names, in one transaction.
func (s *Service) modify(ctx context.Context, c protocol.Caller, ref string, f func(r *keyRec, tx *sql.Tx) error) (*keyRec, error) {
	t, err := parseRef(c, ref)
	if err != nil {
		return nil, err
	}
	var out *keyRec
	err = s.tx(ctx, t.account, func(tx *sql.Tx) error {
		r, err := find(ctx, tx, t)
		if err != nil {
			return err
		}
		if err := f(r, tx); err != nil {
			return err
		}
		out = r
		return saveKey(ctx, tx, t.region, r)
	})
	return out, err
}

func (s *Service) tx(ctx context.Context, account string, f func(tx *sql.Tx) error) error {
	db, err := s.dbs.For(account)
	if err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := f(tx); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

func (r *keyRec) region() string {
	parts := strings.Split(r.Meta.Arn, ":")
	return parts[3]
}

// usable is nil for an enabled key, and the error KMS gives for a key in
// any other state.
func (r *keyRec) usable() error {
	switch r.Meta.KeyState {
	case "Enabled":
		return nil
	case "Disabled":
		return kerr("DisabledException", "%s is disabled.", r.Meta.Arn)
	case "PendingDeletion":
		return kerr("KMSInvalidStateException", "%s is pending deletion.", r.Meta.Arn)
	}
	return kerr("KMSInvalidStateException", "%s is in state %s.", r.Meta.Arn, r.Meta.KeyState)
}

// sealName binds a key's material to where it lives.
func sealName(r *keyRec) string {
	return "kms/" + r.Meta.AWSAccountId + "/" + r.region() + "/" + r.Meta.KeyId
}

func (s *Service) material(r *keyRec) ([]byte, error) { return s.sealer.Open(r.Material, sealName(r)) }

// Paging: Marker is the index of the next item.
func pageOf[T any](items []T, limit int, marker string, def int) (out []T, truncated bool, next string, err error) {
	start := 0
	if marker != "" {
		n, err := strconv.Atoi(marker)
		if err != nil || n < 0 || n > len(items) {
			return nil, false, "", kerr("InvalidMarkerException", "The marker %q isn't one aws-local returned.", marker)
		}
		start = n
	}
	if limit <= 0 {
		limit = def
	}
	if limit > 1000 {
		return nil, false, "", invalid("1 validation error detected: Value '%d' at 'limit' failed to satisfy constraint: Member must have value less than or equal to 1000", limit)
	}
	end := min(start+limit, len(items))
	out = items[start:end]
	if out == nil {
		out = []T{}
	}
	if end < len(items) {
		return out, true, strconv.Itoa(end), nil
	}
	return out, false, "", nil
}

type page struct {
	Truncated  bool   `json:"Truncated"`
	NextMarker string `json:"NextMarker,omitempty"`
}

func defaultPolicy(account string) string {
	return `{"Version":"2012-10-17","Id":"key-default-1","Statement":[{"Sid":"Enable IAM User Permissions","Effect":"Allow","Principal":{"AWS":"arn:aws:iam::` + account + `:root"},"Action":"kms:*","Resource":"*"}]}`
}

func validPolicy(doc string) error {
	var v struct {
		Statement json.RawMessage `json:"Statement"`
	}
	if err := json.Unmarshal([]byte(doc), &v); err != nil || len(v.Statement) == 0 {
		return kerr("MalformedPolicyDocumentException", "The new key policy is not valid JSON, or has no Statement.")
	}
	return nil
}

func checkTags(tags []Tag) error {
	seen := map[string]bool{}
	for _, t := range tags {
		if t.TagKey == "" || len(t.TagKey) > 128 || len(t.TagValue) > 256 {
			return invalid("A tag key must be 1 to 128 characters and a value at most 256.")
		}
		if strings.HasPrefix(strings.ToLower(t.TagKey), "aws:") {
			return kerr("TagException", "Tags with the aws: prefix are reserved.")
		}
		if seen[t.TagKey] {
			return kerr("TagException", "Tag key %q is given twice.", t.TagKey)
		}
		seen[t.TagKey] = true
	}
	return nil
}

func mergeTags(have, add []Tag) ([]Tag, error) {
	if err := checkTags(add); err != nil {
		return nil, err
	}
	for _, t := range add {
		if i := slices.IndexFunc(have, func(x Tag) bool { return x.TagKey == t.TagKey }); i >= 0 {
			have[i] = t
		} else {
			have = append(have, t)
		}
	}
	if len(have) > 50 {
		return nil, kerr("TagException", "A KMS key can have at most 50 tags.")
	}
	return have, nil
}

type createKeyIn struct {
	Policy                         string `json:"Policy"`
	Description                    string `json:"Description"`
	KeyUsage                       string `json:"KeyUsage"`
	CustomerMasterKeySpec          string `json:"CustomerMasterKeySpec"`
	KeySpec                        string `json:"KeySpec"`
	Origin                         string `json:"Origin"`
	BypassPolicyLockoutSafetyCheck bool   `json:"BypassPolicyLockoutSafetyCheck"`
	Tags                           []Tag  `json:"Tags"`
	MultiRegion                    bool   `json:"MultiRegion"`
}

type keyOut struct {
	KeyMetadata KeyMetadata `json:"KeyMetadata"`
}

func (r *keyRec) out() *keyOut { return &keyOut{KeyMetadata: r.Meta} }

type keyIDIn struct {
	GrantTokens []string `json:"GrantTokens"`
	KeyId       string   `json:"KeyId"`
}

func (s *Service) createKey(ctx context.Context, in *createKeyIn) (*keyOut, error) {
	c := protocol.CallerFrom(ctx)
	spec := in.KeySpec
	if spec == "" {
		spec = in.CustomerMasterKeySpec
	}
	if spec == "" {
		spec = specSymmetric
	}
	usages := specUsages(spec)
	if usages == nil {
		return nil, invalid("1 validation error detected: Value '%s' at 'keySpec' failed to satisfy constraint: Member must satisfy enum value set: %v", spec, keySpecs)
	}
	usage := in.KeyUsage
	if usage == "" {
		if spec != specSymmetric {
			return nil, kerr("ValidationException", "You must specify a KeyUsage value for all KMS keys except for symmetric encryption KMS keys.")
		}
		usage = usageEncrypt
	}
	if !slices.Contains(usages, usage) {
		return nil, kerr("UnsupportedOperationException", "KeyUsage %s is not compatible with KeySpec %s.", usage, spec)
	}
	if in.Origin != "" && in.Origin != "AWS_KMS" {
		return nil, kerr("UnsupportedOperationException", "aws-local creates keys with Origin AWS_KMS only.")
	}
	if len(in.Description) > 8192 {
		return nil, invalid("Description must be at most 8192 characters.")
	}
	policy := in.Policy
	if policy == "" {
		policy = defaultPolicy(c.Account)
	} else if err := validPolicy(policy); err != nil {
		return nil, err
	}
	if err := checkTags(in.Tags); err != nil {
		return nil, err
	}
	material, err := newMaterial(spec)
	if err != nil {
		return nil, err
	}
	id := uuid.NewString()
	if in.MultiRegion {
		id = "mrk-" + strings.ReplaceAll(id, "-", "")
	}
	arn := keyArn(c.Region, c.Account, id)
	r := &keyRec{Policy: policy, Tags: in.Tags}
	r.Meta = KeyMetadata{
		AWSAccountId: c.Account, KeyId: id, Arn: arn, CreationDate: protocol.At(s.now()), Enabled: true,
		Description: in.Description, KeyUsage: usage, KeyState: "Enabled", Origin: "AWS_KMS", KeyManager: "CUSTOMER",
		CustomerMasterKeySpec: spec, KeySpec: spec,
		EncryptionAlgorithms: encryptionAlgorithms(spec, usage), SigningAlgorithms: signingAlgorithms(spec, usage),
		MacAlgorithms: macAlgorithms(spec), MultiRegion: in.MultiRegion,
	}
	if in.MultiRegion {
		m := &multiRegionConfiguration{MultiRegionKeyType: "PRIMARY"}
		m.PrimaryKey.Arn, m.PrimaryKey.Region = arn, c.Region
		r.Meta.MultiRegionConfiguration = m
	}
	r.Material = s.sealer.Seal(material, sealName(r))
	err = s.tx(ctx, c.Account, func(tx *sql.Tx) error { return saveKey(ctx, tx, c.Region, r) })
	if err != nil {
		return nil, err
	}
	return r.out(), nil
}

type listKeysIn struct {
	Limit  int    `json:"Limit"`
	Marker string `json:"Marker"`
}

type listKeysOut struct {
	Keys []struct {
		KeyId  string `json:"KeyId"`
		KeyArn string `json:"KeyArn"`
	} `json:"Keys"`
	page
}

type scheduleDeletionIn struct {
	KeyId               string `json:"KeyId"`
	PendingWindowInDays int    `json:"PendingWindowInDays"`
}

type scheduleDeletionOut struct {
	KeyId               string         `json:"KeyId"`
	DeletionDate        *protocol.Time `json:"DeletionDate"`
	KeyState            string         `json:"KeyState"`
	PendingWindowInDays int            `json:"PendingWindowInDays"`
}

func (s *Service) registerKeys() {
	t := s.table
	protocol.Register(t, "CreateKey", s.createKey)
	protocol.Register(t, "DescribeKey", func(ctx context.Context, in *keyIDIn) (*keyOut, error) {
		r, _, err := s.lookup(ctx, protocol.CallerFrom(ctx), in.KeyId)
		if err != nil {
			return nil, err
		}
		return r.out(), nil
	})
	protocol.Register(t, "ListKeys", func(ctx context.Context, in *listKeysIn) (*listKeysOut, error) {
		c := protocol.CallerFrom(ctx)
		db, err := s.dbs.For(c.Account)
		if err != nil {
			return nil, err
		}
		rows, err := db.QueryContext(ctx, `SELECT key_id FROM kms_keys WHERE region = ? ORDER BY key_id`, c.Region)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var ids []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return nil, err
			}
			ids = append(ids, id)
		}
		items, trunc, next, err := pageOf(ids, in.Limit, in.Marker, 100)
		if err != nil {
			return nil, err
		}
		out := &listKeysOut{page: page{trunc, next}}
		for _, id := range items {
			out.Keys = append(out.Keys, struct {
				KeyId  string `json:"KeyId"`
				KeyArn string `json:"KeyArn"`
			}{id, keyArn(c.Region, c.Account, id)})
		}
		return out, nil
	})
	protocol.Register(t, "EnableKey", func(ctx context.Context, in *keyIDIn) (*struct{}, error) {
		_, err := s.modify(ctx, protocol.CallerFrom(ctx), in.KeyId, func(r *keyRec, _ *sql.Tx) error {
			if r.Meta.KeyState == "PendingDeletion" {
				return r.usable()
			}
			r.Meta.Enabled, r.Meta.KeyState = true, "Enabled"
			return nil
		})
		return nil, err
	})
	protocol.Register(t, "DisableKey", func(ctx context.Context, in *keyIDIn) (*struct{}, error) {
		_, err := s.modify(ctx, protocol.CallerFrom(ctx), in.KeyId, func(r *keyRec, _ *sql.Tx) error {
			if r.Meta.KeyState == "PendingDeletion" {
				return r.usable()
			}
			r.Meta.Enabled, r.Meta.KeyState = false, "Disabled"
			return nil
		})
		return nil, err
	})
	protocol.Register(t, "UpdateKeyDescription", func(ctx context.Context, in *struct {
		KeyId       string `json:"KeyId"`
		Description string `json:"Description"`
	}) (*struct{}, error) {
		if len(in.Description) > 8192 {
			return nil, invalid("Description must be at most 8192 characters.")
		}
		_, err := s.modify(ctx, protocol.CallerFrom(ctx), in.KeyId, func(r *keyRec, _ *sql.Tx) error {
			if r.Meta.KeyState == "PendingDeletion" {
				return r.usable()
			}
			r.Meta.Description = in.Description
			return nil
		})
		return nil, err
	})
	protocol.Register(t, "ScheduleKeyDeletion", func(ctx context.Context, in *scheduleDeletionIn) (*scheduleDeletionOut, error) {
		days := in.PendingWindowInDays
		if days == 0 {
			days = 30
		}
		if days < 7 || days > 30 {
			return nil, invalid("1 validation error detected: Value '%d' at 'pendingWindowInDays' failed to satisfy constraint: Member must have value between 7 and 30", days)
		}
		var out *scheduleDeletionOut
		_, err := s.modify(ctx, protocol.CallerFrom(ctx), in.KeyId, func(r *keyRec, _ *sql.Tx) error {
			if r.Meta.KeyState == "PendingDeletion" {
				return r.usable()
			}
			r.Meta.Enabled, r.Meta.KeyState = false, "PendingDeletion"
			r.Meta.DeletionDate = protocol.TimePtr(s.now().AddDate(0, 0, days))
			r.Meta.PendingDeletionWindowInDays = days
			out = &scheduleDeletionOut{KeyId: r.Meta.Arn, DeletionDate: r.Meta.DeletionDate, KeyState: r.Meta.KeyState, PendingWindowInDays: days}
			return nil
		})
		return out, err
	})
	protocol.Register(t, "CancelKeyDeletion", func(ctx context.Context, in *keyIDIn) (*keyIDIn, error) {
		var out *keyIDIn
		_, err := s.modify(ctx, protocol.CallerFrom(ctx), in.KeyId, func(r *keyRec, _ *sql.Tx) error {
			if r.Meta.KeyState != "PendingDeletion" {
				return kerr("KMSInvalidStateException", "%s is not pending deletion.", r.Meta.Arn)
			}
			// As AWS does: the key comes back disabled.
			r.Meta.KeyState, r.Meta.Enabled = "Disabled", false
			r.Meta.DeletionDate, r.Meta.PendingDeletionWindowInDays = nil, 0
			out = &keyIDIn{KeyId: r.Meta.Arn}
			return nil
		})
		return out, err
	})
}

// Tick removes the keys whose deletion date has passed, with their aliases.
func (s *Service) Tick(ctx context.Context) {
	accounts, err := awslocal.ListAccounts(s.stateDir)
	if err != nil {
		return
	}
	now := s.now()
	for _, account := range accounts {
		db, err := s.dbs.For(account)
		if err != nil {
			continue
		}
		rows, err := db.QueryContext(ctx, `SELECT region, data FROM kms_keys WHERE data LIKE '%"PendingDeletion"%'`)
		if err != nil {
			continue
		}
		type due struct{ region, id string }
		var dues []due
		for rows.Next() {
			var region, data string
			var r keyRec
			if rows.Scan(&region, &data) == nil && json.Unmarshal([]byte(data), &r) == nil &&
				r.Meta.KeyState == "PendingDeletion" && r.Meta.DeletionDate != nil && !r.Meta.DeletionDate.After(now) {
				dues = append(dues, due{region, r.Meta.KeyId})
			}
		}
		rows.Close()
		for _, d := range dues {
			s.tx(ctx, account, func(tx *sql.Tx) error {
				if _, err := tx.ExecContext(ctx, `DELETE FROM kms_aliases WHERE region = ? AND key_id = ?`, d.region, d.id); err != nil {
					return err
				}
				_, err := tx.ExecContext(ctx, `DELETE FROM kms_keys WHERE region = ? AND key_id = ?`, d.region, d.id)
				return err
			})
		}
	}
}

var aliasPattern = regexp.MustCompile(`^alias/[a-zA-Z0-9:/_-]{1,250}$`)

func checkAlias(name string) error {
	switch {
	case !aliasPattern.MatchString(name):
		return invalid("1 validation error detected: Value '%s' at 'aliasName' failed to satisfy constraint: Member must satisfy regular expression pattern: ^alias/[a-zA-Z0-9/_-]+$", name)
	case strings.HasPrefix(name, "alias/aws/"):
		return kerr("NotAuthorizedException", "Aliases starting with alias/aws/ are reserved for AWS managed keys.")
	}
	return nil
}

type aliasIn struct {
	AliasName   string `json:"AliasName"`
	TargetKeyId string `json:"TargetKeyId"`
}

type listAliasesIn struct {
	KeyId  string `json:"KeyId"`
	Limit  int    `json:"Limit"`
	Marker string `json:"Marker"`
}

type listAliasesOut struct {
	Aliases []aliasRec `json:"Aliases"`
	page
}

func (s *Service) registerAliases() {
	t := s.table
	// An alias can only point at a key id: the target is resolved to the id
	// of an existing key in the caller's region.
	target := func(ctx context.Context, tx *sql.Tx, c protocol.Caller, ref string) (*keyRec, error) {
		if strings.HasPrefix(ref, "alias/") || strings.Contains(ref, ":alias/") {
			return nil, kerr("ValidationException", "TargetKeyId must be a key id or key ARN, not an alias.")
		}
		tg, err := parseRef(c, ref)
		if err != nil {
			return nil, err
		}
		r, err := find(ctx, tx, tg)
		if err != nil {
			return nil, err
		}
		if r.Meta.KeyState == "PendingDeletion" {
			return nil, r.usable()
		}
		return r, nil
	}
	protocol.Register(t, "CreateAlias", func(ctx context.Context, in *aliasIn) (*struct{}, error) {
		c := protocol.CallerFrom(ctx)
		if err := checkAlias(in.AliasName); err != nil {
			return nil, err
		}
		return nil, s.tx(ctx, c.Account, func(tx *sql.Tx) error {
			key, err := target(ctx, tx, c, in.TargetKeyId)
			if err != nil {
				return err
			}
			if _, err := loadAlias(ctx, tx, c.Account, c.Region, in.AliasName); err == nil {
				return kerr("AlreadyExistsException", "An alias with the name %s already exists", aliasArn(c.Region, c.Account, in.AliasName))
			}
			a := aliasRec{AliasName: in.AliasName, AliasArn: aliasArn(c.Region, c.Account, in.AliasName), TargetKeyId: key.Meta.KeyId, CreationDate: protocol.At(s.now())}
			a.LastUpdatedDate = &a.CreationDate
			data, _ := json.Marshal(a)
			_, err = tx.ExecContext(ctx, `INSERT INTO kms_aliases (region, name, key_id, data) VALUES (?, ?, ?, ?)`, c.Region, a.AliasName, a.TargetKeyId, string(data))
			return err
		})
	})
	protocol.Register(t, "DeleteAlias", func(ctx context.Context, in *aliasIn) (*struct{}, error) {
		c := protocol.CallerFrom(ctx)
		if err := checkAlias(in.AliasName); err != nil {
			return nil, err
		}
		return nil, s.tx(ctx, c.Account, func(tx *sql.Tx) error {
			if _, err := loadAlias(ctx, tx, c.Account, c.Region, in.AliasName); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `DELETE FROM kms_aliases WHERE region = ? AND name = ?`, c.Region, in.AliasName)
			return err
		})
	})
	protocol.Register(t, "UpdateAlias", func(ctx context.Context, in *aliasIn) (*struct{}, error) {
		c := protocol.CallerFrom(ctx)
		if err := checkAlias(in.AliasName); err != nil {
			return nil, err
		}
		return nil, s.tx(ctx, c.Account, func(tx *sql.Tx) error {
			a, err := loadAlias(ctx, tx, c.Account, c.Region, in.AliasName)
			if err != nil {
				return err
			}
			key, err := target(ctx, tx, c, in.TargetKeyId)
			if err != nil {
				return err
			}
			a.TargetKeyId, a.LastUpdatedDate = key.Meta.KeyId, protocol.TimePtr(s.now())
			data, _ := json.Marshal(a)
			_, err = tx.ExecContext(ctx, `UPDATE kms_aliases SET key_id = ?, data = ? WHERE region = ? AND name = ?`, a.TargetKeyId, string(data), c.Region, a.AliasName)
			return err
		})
	})
	protocol.Register(t, "ListAliases", func(ctx context.Context, in *listAliasesIn) (*listAliasesOut, error) {
		c := protocol.CallerFrom(ctx)
		db, err := s.dbs.For(c.Account)
		if err != nil {
			return nil, err
		}
		query, args := `SELECT data FROM kms_aliases WHERE region = ?`, []any{c.Region}
		if in.KeyId != "" {
			key, _, err := s.lookup(ctx, c, in.KeyId)
			if err != nil {
				return nil, err
			}
			query, args = query+` AND key_id = ?`, append(args, key.Meta.KeyId)
		}
		rows, err := db.QueryContext(ctx, query+` ORDER BY name`, args...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var all []aliasRec
		for rows.Next() {
			var data string
			var a aliasRec
			if err := rows.Scan(&data); err != nil {
				return nil, err
			}
			if err := json.Unmarshal([]byte(data), &a); err != nil {
				return nil, err
			}
			all = append(all, a)
		}
		items, trunc, next, err := pageOf(all, in.Limit, in.Marker, 50)
		return &listAliasesOut{Aliases: items, page: page{trunc, next}}, err
	})
}

type keyPolicyIn struct {
	KeyId                          string `json:"KeyId"`
	PolicyName                     string `json:"PolicyName"`
	Policy                         string `json:"Policy"`
	BypassPolicyLockoutSafetyCheck bool   `json:"BypassPolicyLockoutSafetyCheck"`
}

func checkPolicyName(name string) error {
	if name != "" && name != "default" {
		return kerr("NotFoundException", "No such policy exists. The only valid policy name is default.")
	}
	return nil
}

func (s *Service) registerPolicy() {
	t := s.table
	protocol.Register(t, "GetKeyPolicy", func(ctx context.Context, in *keyPolicyIn) (*struct {
		Policy     string `json:"Policy"`
		PolicyName string `json:"PolicyName"`
	}, error) {
		if err := checkPolicyName(in.PolicyName); err != nil {
			return nil, err
		}
		r, _, err := s.lookup(ctx, protocol.CallerFrom(ctx), in.KeyId)
		if err != nil {
			return nil, err
		}
		return &struct {
			Policy     string `json:"Policy"`
			PolicyName string `json:"PolicyName"`
		}{r.Policy, "default"}, nil
	})
	protocol.Register(t, "PutKeyPolicy", func(ctx context.Context, in *keyPolicyIn) (*struct{}, error) {
		if err := checkPolicyName(in.PolicyName); err != nil {
			return nil, err
		}
		if err := validPolicy(in.Policy); err != nil {
			return nil, err
		}
		_, err := s.modify(ctx, protocol.CallerFrom(ctx), in.KeyId, func(r *keyRec, _ *sql.Tx) error {
			if r.Meta.KeyState == "PendingDeletion" {
				return r.usable()
			}
			r.Policy = in.Policy
			return nil
		})
		return nil, err
	})
	protocol.Register(t, "ListKeyPolicies", func(ctx context.Context, in *struct {
		KeyId  string `json:"KeyId"`
		Limit  int    `json:"Limit"`
		Marker string `json:"Marker"`
	}) (*struct {
		PolicyNames []string `json:"PolicyNames"`
		page
	}, error) {
		if _, _, err := s.lookup(ctx, protocol.CallerFrom(ctx), in.KeyId); err != nil {
			return nil, err
		}
		return &struct {
			PolicyNames []string `json:"PolicyNames"`
			page
		}{PolicyNames: []string{"default"}}, nil
	})
}

type rotationOut struct {
	KeyId                string         `json:"KeyId"`
	KeyRotationEnabled   bool           `json:"KeyRotationEnabled"`
	NextRotationDate     *protocol.Time `json:"NextRotationDate,omitempty"`
	RotationPeriodInDays int            `json:"RotationPeriodInDays,omitempty"`
}

func (r *keyRec) rotation() *rotationOut {
	o := &rotationOut{KeyId: r.Meta.KeyId, KeyRotationEnabled: r.RotationEnabled}
	if r.RotationEnabled {
		o.NextRotationDate, o.RotationPeriodInDays = r.NextRotation, r.RotationDays
	}
	return o
}

func (s *Service) registerRotation() {
	t := s.table
	// Only symmetric keys rotate. aws-local keeps one backing key: rotation
	// is a stored setting, and old ciphertexts decrypt as they always did.
	rotatable := func(r *keyRec) error {
		if r.Meta.KeySpec != specSymmetric {
			return kerr("UnsupportedOperationException", "%s origin is AWS_KMS and its key spec is %s: only symmetric encryption keys can be rotated.", r.Meta.Arn, r.Meta.KeySpec)
		}
		if r.Meta.KeyState == "PendingDeletion" || r.Meta.KeyState == "Disabled" {
			return r.usable()
		}
		return nil
	}
	protocol.Register(t, "EnableKeyRotation", func(ctx context.Context, in *struct {
		KeyId                string `json:"KeyId"`
		RotationPeriodInDays int    `json:"RotationPeriodInDays"`
	}) (*struct{}, error) {
		days := in.RotationPeriodInDays
		if days == 0 {
			days = 365
		}
		if days < 90 || days > 2560 {
			return nil, invalid("1 validation error detected: Value '%d' at 'rotationPeriodInDays' failed to satisfy constraint: Member must have value between 90 and 2560", days)
		}
		_, err := s.modify(ctx, protocol.CallerFrom(ctx), in.KeyId, func(r *keyRec, _ *sql.Tx) error {
			if err := rotatable(r); err != nil {
				return err
			}
			r.RotationEnabled, r.RotationDays = true, days
			r.NextRotation = protocol.TimePtr(s.now().AddDate(0, 0, days))
			return nil
		})
		return nil, err
	})
	protocol.Register(t, "DisableKeyRotation", func(ctx context.Context, in *keyIDIn) (*struct{}, error) {
		_, err := s.modify(ctx, protocol.CallerFrom(ctx), in.KeyId, func(r *keyRec, _ *sql.Tx) error {
			if err := rotatable(r); err != nil {
				return err
			}
			r.RotationEnabled, r.RotationDays, r.NextRotation = false, 0, nil
			return nil
		})
		return nil, err
	})
	protocol.Register(t, "GetKeyRotationStatus", func(ctx context.Context, in *keyIDIn) (*rotationOut, error) {
		r, _, err := s.lookup(ctx, protocol.CallerFrom(ctx), in.KeyId)
		if err != nil {
			return nil, err
		}
		if r.Meta.KeySpec != specSymmetric {
			return nil, kerr("UnsupportedOperationException", "%s origin is AWS_KMS and its key spec is %s: only symmetric encryption keys can be rotated.", r.Meta.Arn, r.Meta.KeySpec)
		}
		return r.rotation(), nil
	})
}

func (s *Service) registerTags() {
	t := s.table
	protocol.Register(t, "TagResource", func(ctx context.Context, in *struct {
		KeyId string `json:"KeyId"`
		Tags  []Tag  `json:"Tags"`
	}) (*struct{}, error) {
		_, err := s.modify(ctx, protocol.CallerFrom(ctx), in.KeyId, func(r *keyRec, _ *sql.Tx) error {
			if r.Meta.KeyState == "PendingDeletion" {
				return r.usable()
			}
			tags, err := mergeTags(r.Tags, in.Tags)
			r.Tags = tags
			return err
		})
		return nil, err
	})
	protocol.Register(t, "UntagResource", func(ctx context.Context, in *struct {
		KeyId   string   `json:"KeyId"`
		TagKeys []string `json:"TagKeys"`
	}) (*struct{}, error) {
		_, err := s.modify(ctx, protocol.CallerFrom(ctx), in.KeyId, func(r *keyRec, _ *sql.Tx) error {
			if r.Meta.KeyState == "PendingDeletion" {
				return r.usable()
			}
			r.Tags = slices.DeleteFunc(r.Tags, func(t Tag) bool { return slices.Contains(in.TagKeys, t.TagKey) })
			return nil
		})
		return nil, err
	})
	protocol.Register(t, "ListResourceTags", func(ctx context.Context, in *listKeysIn2) (*struct {
		Tags []Tag `json:"Tags"`
		page
	}, error) {
		r, _, err := s.lookup(ctx, protocol.CallerFrom(ctx), in.KeyId)
		if err != nil {
			return nil, err
		}
		items, trunc, next, err := pageOf(r.Tags, in.Limit, in.Marker, 50)
		return &struct {
			Tags []Tag `json:"Tags"`
			page
		}{items, page{trunc, next}}, err
	})
}

type listKeysIn2 struct {
	KeyId  string `json:"KeyId"`
	Limit  int    `json:"Limit"`
	Marker string `json:"Marker"`
}

// A grant lets its grantee do the listed operations on the key. The IAM
// authorizer evaluates grants (GrantAllows) when IAM enforcement is on.
type grantRec struct {
	KeyId             string         `json:"KeyId"`
	GrantId           string         `json:"GrantId"`
	Name              string         `json:"Name,omitempty"`
	CreationDate      protocol.Time  `json:"CreationDate"`
	GranteePrincipal  string         `json:"GranteePrincipal"`
	RetiringPrincipal string         `json:"RetiringPrincipal,omitempty"`
	IssuingAccount    string         `json:"IssuingAccount"`
	Operations        []string       `json:"Operations"`
	Constraints       map[string]any `json:"Constraints,omitempty"`
}

var grantOperations = []string{"Decrypt", "Encrypt", "GenerateDataKey", "GenerateDataKeyWithoutPlaintext", "ReEncryptFrom",
	"ReEncryptTo", "Sign", "Verify", "GetPublicKey", "CreateGrant", "RetireGrant", "DescribeKey",
	"GenerateDataKeyPair", "GenerateDataKeyPairWithoutPlaintext", "GenerateMac", "VerifyMac"}

func grantToken(region, account, keyID, grantID string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(strings.Join([]string{region, account, keyID, grantID}, "/")))
}

func parseGrantToken(tok string) (region, account, keyID, grantID string, ok bool) {
	b, err := base64.RawURLEncoding.DecodeString(tok)
	parts := strings.Split(string(b), "/")
	if err != nil || len(parts) != 4 {
		return "", "", "", "", false
	}
	return parts[0], parts[1], parts[2], parts[3], true
}

func (s *Service) registerGrants() {
	t := s.table
	protocol.Register(t, "CreateGrant", func(ctx context.Context, in *struct {
		GrantTokens       []string       `json:"GrantTokens"`
		KeyId             string         `json:"KeyId"`
		GranteePrincipal  string         `json:"GranteePrincipal"`
		RetiringPrincipal string         `json:"RetiringPrincipal"`
		Operations        []string       `json:"Operations"`
		Constraints       map[string]any `json:"Constraints"`
		Name              string         `json:"Name"`
	}) (*struct {
		GrantToken string `json:"GrantToken"`
		GrantId    string `json:"GrantId"`
	}, error) {
		c := protocol.CallerFrom(ctx)
		if in.GranteePrincipal == "" || len(in.Operations) == 0 {
			return nil, invalid("GranteePrincipal and Operations are required.")
		}
		for _, op := range in.Operations {
			if !slices.Contains(grantOperations, op) {
				return nil, invalid("Value '%s' at 'operations' failed to satisfy constraint: Member must satisfy enum value set: %v", op, grantOperations)
			}
		}
		var out struct {
			GrantToken string `json:"GrantToken"`
			GrantId    string `json:"GrantId"`
		}
		_, err := s.modify(ctx, c, in.KeyId, func(r *keyRec, _ *sql.Tx) error {
			if err := r.usable(); err != nil {
				return err
			}
			// A named grant is idempotent: the same name returns the grant.
			if in.Name != "" {
				for _, g := range r.Grants {
					if g.Name == in.Name {
						out.GrantId, out.GrantToken = g.GrantId, grantToken(r.region(), r.Meta.AWSAccountId, r.Meta.KeyId, g.GrantId)
						return nil
					}
				}
			}
			id := strings.ReplaceAll(uuid.NewString(), "-", "") + strings.ReplaceAll(uuid.NewString(), "-", "")[:32]
			r.Grants = append(r.Grants, grantRec{KeyId: r.Meta.Arn, GrantId: id, Name: in.Name, CreationDate: protocol.At(s.now()),
				GranteePrincipal: in.GranteePrincipal, RetiringPrincipal: in.RetiringPrincipal, IssuingAccount: "arn:aws:iam::" + c.Account + ":root",
				Operations: in.Operations, Constraints: in.Constraints})
			out.GrantId, out.GrantToken = id, grantToken(r.region(), r.Meta.AWSAccountId, r.Meta.KeyId, id)
			return nil
		})
		return &out, err
	})
	protocol.Register(t, "ListGrants", func(ctx context.Context, in *struct {
		KeyId            string `json:"KeyId"`
		Limit            int    `json:"Limit"`
		Marker           string `json:"Marker"`
		GrantId          string `json:"GrantId"`
		GranteePrincipal string `json:"GranteePrincipal"`
	}) (*struct {
		Grants []grantRec `json:"Grants"`
		page
	}, error) {
		r, _, err := s.lookup(ctx, protocol.CallerFrom(ctx), in.KeyId)
		if err != nil {
			return nil, err
		}
		all := slices.DeleteFunc(slices.Clone(r.Grants), func(g grantRec) bool {
			return (in.GrantId != "" && g.GrantId != in.GrantId) || (in.GranteePrincipal != "" && g.GranteePrincipal != in.GranteePrincipal)
		})
		items, trunc, next, err := pageOf(all, in.Limit, in.Marker, 50)
		return &struct {
			Grants []grantRec `json:"Grants"`
			page
		}{items, page{trunc, next}}, err
	})
	remove := func(ctx context.Context, keyRef, grantID string) error {
		found := false
		_, err := s.modify(ctx, protocol.CallerFrom(ctx), keyRef, func(r *keyRec, _ *sql.Tx) error {
			r.Grants = slices.DeleteFunc(r.Grants, func(g grantRec) bool {
				if g.GrantId == grantID {
					found = true
				}
				return g.GrantId == grantID
			})
			if !found {
				return kerr("InvalidGrantIdException", "Grant ID %s not found", grantID)
			}
			return nil
		})
		return err
	}
	protocol.Register(t, "RevokeGrant", func(ctx context.Context, in *struct {
		KeyId   string `json:"KeyId"`
		GrantId string `json:"GrantId"`
	}) (*struct{}, error) {
		return nil, remove(ctx, in.KeyId, in.GrantId)
	})
	protocol.Register(t, "RetireGrant", func(ctx context.Context, in *struct {
		GrantToken string `json:"GrantToken"`
		KeyId      string `json:"KeyId"`
		GrantId    string `json:"GrantId"`
	}) (*struct{}, error) {
		if in.GrantToken != "" {
			region, account, keyID, grantID, ok := parseGrantToken(in.GrantToken)
			if !ok {
				return nil, kerr("InvalidGrantTokenException", "The grant token isn't one aws-local issued.")
			}
			return nil, remove(ctx, keyArn(region, account, keyID), grantID)
		}
		if in.KeyId == "" || in.GrantId == "" {
			return nil, invalid("RetireGrant needs a GrantToken, or a KeyId and a GrantId.")
		}
		return nil, remove(ctx, in.KeyId, in.GrantId)
	})
}
