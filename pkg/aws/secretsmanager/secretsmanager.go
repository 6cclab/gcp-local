// Package secretsmanager emulates AWS Secrets Manager (awsJson 1.1, target
// prefix "secretsmanager"). Secret values are sealed at rest (pkg/seal) and,
// for a secret with a KmsKeyId, encrypted under that KMS key first, so a
// disabled or deleted key stops the secret from being read, as in AWS.
//
// Secrets are regional: each is one row per region holding a JSON record of
// the secret and its versions. RotateSecret and the rotation schedule run the
// rotation function's four steps (rotation.go).
package secretsmanager

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
	"github.com/6cclab/stackyard/pkg/seal"
)

// TargetPrefix is Secrets Manager's X-Amz-Target prefix.
const TargetPrefix = "secretsmanager"

// Time is an API timestamp.
type Time = protocol.Time

// KMS is what Secrets Manager needs of the KMS service: aws-local's kms
// package implements it.
type KMS interface {
	EncryptFor(ctx context.Context, account, region, keyID string, plaintext []byte) ([]byte, error)
	DecryptFor(ctx context.Context, account, region, keyID string, blob []byte) ([]byte, error)
	CheckKey(ctx context.Context, account, region, keyID string) error
	// Ready opens the account's KMS database, which must happen before a
	// write transaction on the account's other databases calls KMS.
	Ready(account string) error
}

var steps = []string{
	`CREATE TABLE sm_secrets (
		region TEXT NOT NULL,
		name TEXT NOT NULL,
		data TEXT NOT NULL,
		PRIMARY KEY (region, name)
	)`,
}

// Service is Secrets Manager.
type Service struct {
	dbs      *awslocal.DBs
	stateDir string
	sealer   *seal.Sealer
	kms      KMS
	now      func() time.Time
	table    *protocol.Table
	targets  *awslocal.Targets
	rotating rotations
}

// Open opens Secrets Manager's state. kms resolves KmsKeyId references; nil
// accepts any key id and keeps values under the seal key alone.
func Open(stateDir string, targets *awslocal.Targets, now func() time.Time, kms KMS) (*Service, error) {
	if now == nil {
		now = time.Now
	}
	sealer, err := seal.FromFile(filepath.Join(awslocal.GlobalDir(stateDir), "seal.key"))
	if err != nil {
		return nil, fmt.Errorf("open the seal key: %w", err)
	}
	s := &Service{dbs: awslocal.NewDBs(stateDir, "secretsmanager", steps), stateDir: stateDir, sealer: sealer, kms: kms, now: now, targets: targets,
		table: protocol.NewTable("secretsmanager")}
	s.registerSecrets()
	s.registerValues()
	s.registerMisc()
	return s, nil
}

// Close closes the databases.
func (s *Service) Close() error { return s.dbs.Close() }

// Table is Secrets Manager's operations.
func (s *Service) Table() *protocol.Table { return s.table }

// Handler serves Secrets Manager over awsJson 1.1.
func (s *Service) Handler() http.Handler { return protocol.JSONHandler(s.table, TargetPrefix, "1.1") }

func smerr(code, format string, args ...any) *protocol.Error {
	return protocol.Errorf(http.StatusBadRequest, code, format, args...)
}

func invalidParam(format string, args ...any) *protocol.Error {
	return smerr("InvalidParameterException", format, args...)
}

func invalidReq(format string, args ...any) *protocol.Error {
	return smerr("InvalidRequestException", format, args...)
}

func errNotFound() *protocol.Error {
	return smerr("ResourceNotFoundException", "Secrets Manager can't find the specified secret.")
}

var errDeleted = invalidReq("You can't perform this operation on the secret because it was marked for deletion.")

// Tag is a Secrets Manager tag.
type Tag struct {
	Key   string `json:"Key"`
	Value string `json:"Value"`
}

// RotationRules are a secret's rotation schedule.
type RotationRules struct {
	AutomaticallyAfterDays int64  `json:"AutomaticallyAfterDays,omitempty"`
	Duration               string `json:"Duration,omitempty"`
	ScheduleExpression     string `json:"ScheduleExpression,omitempty"`
}

// ReplicaRegion is a region a secret is replicated to.
type ReplicaRegion struct {
	KmsKeyId string `json:"KmsKeyId,omitempty"`
	Region   string `json:"Region"`
}

// ReplicationStatus is a replica's state; replicas are recorded, not made.
type ReplicationStatus struct {
	Region        string `json:"Region"`
	KmsKeyId      string `json:"KmsKeyId,omitempty"`
	Status        string `json:"Status"`
	StatusMessage string `json:"StatusMessage"`
}

type secretRec struct {
	ARN             string                 `json:"arn"`
	Name            string                 `json:"name"`
	Description     string                 `json:"description,omitempty"`
	KmsKeyId        string                 `json:"kms_key_id,omitempty"`
	Created         Time                   `json:"created"`
	LastChanged     Time                   `json:"last_changed"`
	LastAccessed    *Time                  `json:"last_accessed,omitempty"`
	DeletedDate     *Time                  `json:"deleted_date,omitempty"`
	Tags            []Tag                  `json:"tags,omitempty"`
	Policy          string                 `json:"policy,omitempty"`
	Versions        map[string]*versionRec `json:"versions"`
	RotationEnabled bool                   `json:"rotation_enabled,omitempty"`
	RotationEver    bool                   `json:"rotation_ever,omitempty"`
	RotationLambda  string                 `json:"rotation_lambda,omitempty"`
	RotationRules   *RotationRules         `json:"rotation_rules,omitempty"`
	LastRotated     *Time                  `json:"last_rotated,omitempty"`
	NextRotation    *Time                  `json:"next_rotation,omitempty"`
	RotationError   string                 `json:"rotation_error,omitempty"`
	RetryAfter      *Time                  `json:"retry_after,omitempty"`
	Replicas        []ReplicaRegion        `json:"replicas,omitempty"`
}

func (r *secretRec) region() string { return strings.Split(r.ARN, ":")[3] }

func (r *secretRec) account() string { return strings.Split(r.ARN, ":")[4] }

func (r *secretRec) replication() []ReplicationStatus {
	var out []ReplicationStatus
	for _, rp := range r.Replicas {
		out = append(out, ReplicationStatus{Region: rp.Region, KmsKeyId: rp.KmsKeyId, Status: "InSync", StatusMessage: "Replication succeeded"})
	}
	return out
}

const arnChars = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"

// secretARN is the ARN of a new secret: the name and a random 6-character
// suffix, which keeps a deleted and re-created name apart.
func secretARN(region, account, name string) string {
	suffix := make([]byte, 6)
	for i := range suffix {
		n, _ := rand.Int(rand.Reader, big.NewInt(int64(len(arnChars))))
		suffix[i] = arnChars[n.Int64()]
	}
	return "arn:aws:secretsmanager:" + region + ":" + account + ":secret:" + name + "-" + string(suffix)
}

var suffixPattern = regexp.MustCompile(`-[a-zA-Z0-9]{6}$`)

// parseSecretID reads a SecretId: a name, a full ARN or a partial ARN (no
// suffix). For an ARN it returns the region and account in it, and the names
// it could mean: a full ARN's name is the part before the suffix, but a
// partial ARN may name a secret whose own name ends like a suffix.
func parseSecretID(c protocol.Caller, id string) (region, account string, names []string, err error) {
	region, account = c.Region, c.Account
	if !strings.HasPrefix(id, "arn:") {
		if id == "" {
			return "", "", nil, invalidParam("SecretId is required.")
		}
		return region, account, []string{id}, nil
	}
	parts := strings.SplitN(id, ":", 7)
	if len(parts) != 7 || parts[2] != "secretsmanager" || parts[5] != "secret" || parts[6] == "" || !awslocal.ValidAccount(parts[4]) {
		return "", "", nil, invalidParam("Invalid secret ARN %q.", id)
	}
	rest := parts[6]
	if suffixPattern.MatchString(rest) {
		names = append(names, suffixPattern.ReplaceAllString(rest, ""))
	}
	return parts[3], parts[4], append(names, rest), nil
}

type querier interface {
	QueryRowContext(ctx context.Context, q string, args ...any) *sql.Row
	QueryContext(ctx context.Context, q string, args ...any) (*sql.Rows, error)
}

func loadByName(ctx context.Context, q querier, region, name string) (*secretRec, error) {
	var data string
	err := q.QueryRowContext(ctx, `SELECT data FROM sm_secrets WHERE region = ? AND name = ?`, region, name).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errNotFound()
	}
	if err != nil {
		return nil, err
	}
	var r secretRec
	return &r, json.Unmarshal([]byte(data), &r)
}

func save(ctx context.Context, tx *sql.Tx, r *secretRec) error {
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT OR REPLACE INTO sm_secrets (region, name, data) VALUES (?, ?, ?)`, r.region(), r.Name, string(data))
	return err
}

// find resolves a SecretId to its secret.
func find(ctx context.Context, q querier, c protocol.Caller, id string) (*secretRec, error) {
	region, account, names, err := parseSecretID(c, id)
	if err != nil {
		return nil, err
	}
	prefix := "arn:aws:secretsmanager:" + region + ":" + account + ":secret:"
	for _, n := range names {
		r, err := loadByName(ctx, q, region, n)
		if err != nil {
			if pe, ok := err.(*protocol.Error); ok && pe.Code == "ResourceNotFoundException" {
				continue
			}
			return nil, err
		}
		if !strings.HasPrefix(id, "arn:") || id == r.ARN || id == prefix+r.Name {
			return r, nil
		}
	}
	return nil, errNotFound()
}

// accountOf is the account a SecretId lives in: its ARN's, else the caller's.
func accountOf(c protocol.Caller, id string) string {
	if _, account, _, err := parseSecretID(c, id); err == nil {
		return account
	}
	return c.Account
}

func (s *Service) tx(ctx context.Context, account string, f func(tx *sql.Tx) error) error {
	if s.kms != nil {
		if err := s.kms.Ready(account); err != nil {
			return err
		}
	}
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

// read gets a secret, whatever its state.
func (s *Service) read(ctx context.Context, id string) (*secretRec, error) {
	c := protocol.CallerFrom(ctx)
	db, err := s.dbs.For(accountOf(c, id))
	if err != nil {
		return nil, err
	}
	return find(ctx, db, c, id)
}

// modify changes a secret in one transaction. A secret scheduled for deletion
// refuses changes unless allowDeleted.
func (s *Service) modify(ctx context.Context, id string, allowDeleted bool, f func(c protocol.Caller, r *secretRec) error) (*secretRec, error) {
	c := protocol.CallerFrom(ctx)
	var out *secretRec
	err := s.tx(ctx, accountOf(c, id), func(tx *sql.Tx) error {
		r, err := find(ctx, tx, c, id)
		if err != nil {
			return err
		}
		if isDeleted(r) && !allowDeleted {
			return errDeleted
		}
		if err := f(c, r); err != nil {
			return err
		}
		out = r
		return save(ctx, tx, r)
	})
	return out, err
}

func (r *secretRec) sealName(versionID string) string {
	return "secretsmanager/" + r.account() + "/" + r.region() + "/" + r.Name + "/" + versionID
}

// protect seals a value for storage under the secret's key.
func (s *Service) protect(ctx context.Context, r *secretRec, versionID string, plain []byte) (*versionRec, error) {
	v := &versionRec{KeyID: r.KmsKeyId, Created: protocol.At(s.now())}
	if r.KmsKeyId != "" && s.kms != nil {
		blob, err := s.kms.EncryptFor(kmsContext(ctx, r), r.account(), r.region(), r.KmsKeyId, plain)
		if err != nil {
			return nil, kmsErr(err)
		}
		plain = blob
	}
	v.Value = s.sealer.Seal(plain, r.sealName(versionID))
	return v, nil
}

// reveal returns a version's value.
func (s *Service) reveal(ctx context.Context, r *secretRec, versionID string) ([]byte, error) {
	v := r.Versions[versionID]
	plain, err := s.sealer.Open(v.Value, r.sealName(versionID))
	if err != nil {
		return nil, err
	}
	if v.KeyID != "" && s.kms != nil {
		if plain, err = s.kms.DecryptFor(kmsContext(ctx, r), r.account(), r.region(), v.KeyID, plain); err != nil {
			return nil, kmsErr(err)
		}
	}
	return plain, nil
}

// kmsErr maps a KMS "no such key" to Secrets Manager's own error; any other
// KMS error (a disabled key) passes through under its KMS code.
func kmsErr(err error) error {
	var pe *protocol.Error
	if errors.As(err, &pe) && pe.Code == "NotFoundException" {
		return smerr("ResourceNotFoundException", "Secrets Manager can't find the KMS key: %s", pe.Message)
	}
	return err
}

func (s *Service) checkKey(ctx context.Context, account, region, key string) error {
	if key == "" || s.kms == nil {
		return nil
	}
	if err := s.kms.CheckKey(ctx, account, region, key); err != nil {
		return kmsErr(err)
	}
	return nil
}

var namePattern = regexp.MustCompile(`^[\w/+=.@-]{1,512}$`)

func checkTags(tags []Tag) error {
	seen := map[string]bool{}
	for _, t := range tags {
		if t.Key == "" || len(t.Key) > 128 || len(t.Value) > 256 {
			return invalidParam("A tag key must be 1 to 128 characters and a value at most 256.")
		}
		if strings.HasPrefix(strings.ToLower(t.Key), "aws:") {
			return invalidParam("Tag keys starting with aws: are reserved.")
		}
		if seen[t.Key] {
			return invalidParam("Tag key %q is given twice.", t.Key)
		}
		seen[t.Key] = true
	}
	return nil
}

func mergeTags(have, add []Tag) ([]Tag, error) {
	if err := checkTags(add); err != nil {
		return nil, err
	}
	for _, t := range add {
		if i := slices.IndexFunc(have, func(x Tag) bool { return x.Key == t.Key }); i >= 0 {
			have[i] = t
		} else {
			have = append(have, t)
		}
	}
	if len(have) > 50 {
		return nil, invalidParam("A secret can have at most 50 tags.")
	}
	return have, nil
}

func checkToken(tok string) (string, error) {
	if tok == "" {
		return uuid.NewString(), nil
	}
	if len(tok) < 32 || len(tok) > 64 {
		return "", invalidParam("ClientRequestToken must be 32 to 64 characters long.")
	}
	return tok, nil
}

// value is the SecretString or SecretBinary of a request.
type value struct {
	SecretString string `json:"SecretString"`
	SecretBinary []byte `json:"SecretBinary"`
}

// bytes returns the value, whether it's binary and whether there is one.
func (v value) bytes() (plain []byte, binary, present bool, err error) {
	switch {
	case v.SecretString != "" && len(v.SecretBinary) > 0:
		return nil, false, false, invalidReq("You can't specify both SecretString and SecretBinary.")
	case v.SecretString != "":
		plain, present = []byte(v.SecretString), true
	case len(v.SecretBinary) > 0:
		plain, binary, present = v.SecretBinary, true, true
	}
	if len(plain) > 65536 {
		return nil, false, false, invalidParam("The secret value can be at most 65536 bytes.")
	}
	return plain, binary, present, nil
}

type createSecretIn struct {
	Name                        string          `json:"Name"`
	ClientRequestToken          string          `json:"ClientRequestToken"`
	Description                 string          `json:"Description"`
	KmsKeyId                    string          `json:"KmsKeyId"`
	Tags                        []Tag           `json:"Tags"`
	AddReplicaRegions           []ReplicaRegion `json:"AddReplicaRegions"`
	ForceOverwriteReplicaSecret bool            `json:"ForceOverwriteReplicaSecret"`
	value
}

type secretRef struct {
	ARN               string              `json:"ARN"`
	Name              string              `json:"Name"`
	VersionId         string              `json:"VersionId,omitempty"`
	ReplicationStatus []ReplicationStatus `json:"ReplicationStatus,omitempty"`
}

func (s *Service) createSecret(ctx context.Context, in *createSecretIn) (*secretRef, error) {
	c := protocol.CallerFrom(ctx)
	if !namePattern.MatchString(in.Name) {
		return nil, invalidParam("Invalid name. Must be a valid name containing alphanumeric characters, or any of the following: -/_+=.@!")
	}
	if len(in.Description) > 2048 {
		return nil, invalidParam("Description must be at most 2048 characters.")
	}
	token, err := checkToken(in.ClientRequestToken)
	if err != nil {
		return nil, err
	}
	plain, binary, present, err := in.value.bytes()
	if err != nil {
		return nil, err
	}
	if err := checkTags(in.Tags); err != nil {
		return nil, err
	}
	for _, rp := range in.AddReplicaRegions {
		if !awslocal.ValidRegion(rp.Region) {
			return nil, invalidParam("%q isn't a region.", rp.Region)
		}
	}
	if err := s.checkKey(ctx, c.Account, c.Region, in.KmsKeyId); err != nil {
		return nil, err
	}
	var out *secretRec
	err = s.tx(ctx, c.Account, func(tx *sql.Tx) error {
		if existing, err := loadByName(ctx, tx, c.Region, in.Name); err == nil {
			if isDeleted(existing) {
				return invalidReq("You can't create this secret because a secret with this name is already scheduled for deletion.")
			}
			// The same request again (same token, same value) succeeds.
			if _, ok := existing.Versions[token]; ok && present {
				if got, err := s.reveal(ctx, existing, token); err == nil && string(got) == string(plain) {
					out = existing
					return nil
				}
			}
			return smerr("ResourceExistsException", "The operation failed because the secret %s already exists.", in.Name)
		}
		now := protocol.At(s.now())
		r := &secretRec{ARN: secretARN(c.Region, c.Account, in.Name), Name: in.Name, Description: in.Description, KmsKeyId: in.KmsKeyId,
			Created: now, LastChanged: now, Tags: in.Tags, Versions: map[string]*versionRec{}, Replicas: in.AddReplicaRegions}
		if present {
			v, err := s.protect(ctx, r, token, plain)
			if err != nil {
				return err
			}
			v.Binary = binary
			addVersion(r.Versions, token, v, nil)
		}
		out = r
		return save(ctx, tx, r)
	})
	if err != nil {
		return nil, err
	}
	ref := &secretRef{ARN: out.ARN, Name: out.Name, ReplicationStatus: out.replication()}
	if _, ok := out.Versions[token]; ok {
		ref.VersionId = token
	}
	return ref, nil
}

type secretIDIn struct {
	SecretId string `json:"SecretId"`
}

// SecretDescription is DescribeSecret's output.
type SecretDescription struct {
	ARN                string              `json:"ARN"`
	Name               string              `json:"Name"`
	Description        string              `json:"Description,omitempty"`
	KmsKeyId           string              `json:"KmsKeyId,omitempty"`
	RotationEnabled    bool                `json:"RotationEnabled,omitempty"`
	RotationLambdaARN  string              `json:"RotationLambdaARN,omitempty"`
	RotationRules      *RotationRules      `json:"RotationRules,omitempty"`
	LastRotatedDate    *Time               `json:"LastRotatedDate,omitempty"`
	LastChangedDate    Time                `json:"LastChangedDate"`
	LastAccessedDate   *Time               `json:"LastAccessedDate,omitempty"`
	DeletedDate        *Time               `json:"DeletedDate,omitempty"`
	NextRotationDate   *Time               `json:"NextRotationDate,omitempty"`
	Tags               []Tag               `json:"Tags,omitempty"`
	VersionIdsToStages map[string][]string `json:"VersionIdsToStages,omitempty"`
	CreatedDate        Time                `json:"CreatedDate"`
	PrimaryRegion      string              `json:"PrimaryRegion,omitempty"`
	ReplicationStatus  []ReplicationStatus `json:"ReplicationStatus,omitempty"`
}

func (r *secretRec) describe() *SecretDescription {
	d := &SecretDescription{ARN: r.ARN, Name: r.Name, Description: r.Description, KmsKeyId: r.KmsKeyId, RotationEnabled: r.RotationEnabled,
		RotationLambdaARN: r.RotationLambda, RotationRules: r.RotationRules, LastRotatedDate: r.LastRotated, LastChangedDate: r.LastChanged,
		LastAccessedDate: r.LastAccessed, DeletedDate: r.DeletedDate, NextRotationDate: r.NextRotation, Tags: r.Tags,
		VersionIdsToStages: stagesOf(r.Versions), CreatedDate: r.Created, ReplicationStatus: r.replication()}
	if len(r.Replicas) > 0 {
		d.PrimaryRegion = r.region()
	}
	return d
}

type listSecretsIn struct {
	Filters                []Filter `json:"Filters"`
	IncludePlannedDeletion bool     `json:"IncludePlannedDeletion"`
	MaxResults             int      `json:"MaxResults"`
	NextToken              string   `json:"NextToken"`
	SortOrder              string   `json:"SortOrder"`
}

type secretListEntry struct {
	SecretDescription
	SecretVersionsToStages map[string][]string `json:"SecretVersionsToStages,omitempty"`
}

// pageOf pages items by NextToken, an offset.
func pageOf[T any](items []T, max int, token string, def, limit int) (out []T, next string, err error) {
	start := 0
	if token != "" {
		n, err := strconv.Atoi(token)
		if err != nil || n < 0 || n > len(items) {
			return nil, "", smerr("InvalidNextTokenException", "The NextToken %q isn't one aws-local returned.", token)
		}
		start = n
	}
	if max == 0 {
		max = def
	}
	if max < 1 || max > limit {
		return nil, "", invalidParam("MaxResults must be between 1 and %d.", limit)
	}
	end := min(start+max, len(items))
	out = items[start:end]
	if out == nil {
		out = []T{}
	}
	if end < len(items) {
		next = strconv.Itoa(end)
	}
	return out, next, nil
}

func (s *Service) listAll(ctx context.Context, filters []Filter, includeDeleted bool, desc bool) ([]*secretRec, error) {
	c := protocol.CallerFrom(ctx)
	db, err := s.dbs.For(c.Account)
	if err != nil {
		return nil, err
	}
	for _, f := range filters {
		if !slices.Contains([]string{"name", "description", "tag-key", "tag-value", "primary-region", "owning-service", "all"}, f.Key) {
			return nil, invalidParam("Filter key %q isn't one of description, name, tag-key, tag-value, primary-region, owning-service, all.", f.Key)
		}
	}
	rows, err := db.QueryContext(ctx, `SELECT data FROM sm_secrets WHERE region = ? ORDER BY name`, c.Region)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*secretRec
	for rows.Next() {
		var data string
		if err := rows.Scan(&data); err != nil {
			return nil, err
		}
		r := &secretRec{}
		if err := json.Unmarshal([]byte(data), r); err != nil {
			return nil, err
		}
		if (includeDeleted || !isDeleted(r)) && matches(r, filters) {
			out = append(out, r)
		}
	}
	if desc {
		slices.Reverse(out)
	}
	return out, rows.Err()
}

type updateSecretIn struct {
	SecretId           string  `json:"SecretId"`
	ClientRequestToken string  `json:"ClientRequestToken"`
	Description        *string `json:"Description"`
	KmsKeyId           string  `json:"KmsKeyId"`
	value
}

type deleteSecretIn struct {
	SecretId                   string `json:"SecretId"`
	RecoveryWindowInDays       int64  `json:"RecoveryWindowInDays"`
	ForceDeleteWithoutRecovery bool   `json:"ForceDeleteWithoutRecovery"`
}

type deleteSecretOut struct {
	ARN          string `json:"ARN"`
	Name         string `json:"Name"`
	DeletionDate *Time  `json:"DeletionDate,omitempty"`
}

func (s *Service) registerSecrets() {
	t := s.table
	protocol.Register(t, "CreateSecret", s.createSecret)
	protocol.Register(t, "DescribeSecret", func(ctx context.Context, in *secretIDIn) (*SecretDescription, error) {
		r, err := s.read(ctx, in.SecretId)
		if err != nil {
			return nil, err
		}
		return r.describe(), nil
	})
	protocol.Register(t, "ListSecrets", func(ctx context.Context, in *listSecretsIn) (*struct {
		SecretList []secretListEntry `json:"SecretList"`
		NextToken  string            `json:"NextToken,omitempty"`
	}, error) {
		if in.SortOrder != "" && in.SortOrder != "asc" && in.SortOrder != "desc" {
			return nil, invalidParam("SortOrder must be asc or desc.")
		}
		all, err := s.listAll(ctx, in.Filters, in.IncludePlannedDeletion, in.SortOrder == "desc")
		if err != nil {
			return nil, err
		}
		items, next, err := pageOf(all, in.MaxResults, in.NextToken, 100, 100)
		if err != nil {
			return nil, err
		}
		out := &struct {
			SecretList []secretListEntry `json:"SecretList"`
			NextToken  string            `json:"NextToken,omitempty"`
		}{SecretList: []secretListEntry{}, NextToken: next}
		for _, r := range items {
			d := r.describe()
			stages := d.VersionIdsToStages
			d.VersionIdsToStages, d.ReplicationStatus = nil, nil
			out.SecretList = append(out.SecretList, secretListEntry{*d, stages})
		}
		return out, nil
	})
	protocol.Register(t, "UpdateSecret", func(ctx context.Context, in *updateSecretIn) (*secretRef, error) {
		token, err := checkToken(in.ClientRequestToken)
		if err != nil {
			return nil, err
		}
		plain, binary, present, err := in.value.bytes()
		if err != nil {
			return nil, err
		}
		if in.Description != nil && len(*in.Description) > 2048 {
			return nil, invalidParam("Description must be at most 2048 characters.")
		}
		var versionID string
		r, err := s.modify(ctx, in.SecretId, false, func(c protocol.Caller, r *secretRec) error {
			if in.KmsKeyId != "" {
				if err := s.checkKey(ctx, r.account(), r.region(), in.KmsKeyId); err != nil {
					return err
				}
				r.KmsKeyId = in.KmsKeyId
			}
			if in.Description != nil {
				r.Description = *in.Description
			}
			r.LastChanged = protocol.At(s.now())
			if present {
				v, err := s.putVersion(ctx, r, token, plain, binary, nil)
				if err != nil {
					return err
				}
				versionID = v
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		return &secretRef{ARN: r.ARN, Name: r.Name, VersionId: versionID}, nil
	})
	protocol.Register(t, "DeleteSecret", func(ctx context.Context, in *deleteSecretIn) (*deleteSecretOut, error) {
		if in.ForceDeleteWithoutRecovery && in.RecoveryWindowInDays != 0 {
			return nil, invalidParam("You can't use ForceDeleteWithoutRecovery in conjunction with RecoveryWindowInDays.")
		}
		days := in.RecoveryWindowInDays
		if days == 0 {
			days = 30
		}
		if !in.ForceDeleteWithoutRecovery && (days < 7 || days > 30) {
			return nil, invalidParam("RecoveryWindowInDays value must be between 7 and 30 days (inclusive).")
		}
		c := protocol.CallerFrom(ctx)
		var out *deleteSecretOut
		err := s.tx(ctx, accountOf(c, in.SecretId), func(tx *sql.Tx) error {
			r, err := find(ctx, tx, c, in.SecretId)
			if err != nil {
				return err
			}
			if isDeleted(r) && !in.ForceDeleteWithoutRecovery {
				return errDeleted
			}
			now := protocol.At(s.now())
			out = &deleteSecretOut{ARN: r.ARN, Name: r.Name, DeletionDate: &now}
			if in.ForceDeleteWithoutRecovery {
				_, err := tx.ExecContext(ctx, `DELETE FROM sm_secrets WHERE region = ? AND name = ?`, r.region(), r.Name)
				return err
			}
			due := protocol.At(s.now().AddDate(0, 0, int(days)))
			r.DeletedDate, out.DeletionDate = &due, &due
			return save(ctx, tx, r)
		})
		return out, err
	})
	protocol.Register(t, "RestoreSecret", func(ctx context.Context, in *secretIDIn) (*secretRef, error) {
		r, err := s.modify(ctx, in.SecretId, true, func(_ protocol.Caller, r *secretRec) error {
			r.DeletedDate = nil
			return nil
		})
		if err != nil {
			return nil, err
		}
		return &secretRef{ARN: r.ARN, Name: r.Name}, nil
	})
}

// Tick removes secrets whose recovery window has passed and rotates the ones
// whose schedule is due.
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
		rows, err := db.QueryContext(ctx, `SELECT region, name, data FROM sm_secrets WHERE data LIKE '%"deleted_date"%'`)
		if err != nil {
			continue
		}
		type due struct{ region, name string }
		var dues []due
		for rows.Next() {
			var region, name, data string
			var r secretRec
			if rows.Scan(&region, &name, &data) == nil && json.Unmarshal([]byte(data), &r) == nil &&
				r.DeletedDate != nil && !r.DeletedDate.After(now) {
				dues = append(dues, due{region, name})
			}
		}
		rows.Close()
		for _, d := range dues {
			db.ExecContext(ctx, `DELETE FROM sm_secrets WHERE region = ? AND name = ?`, d.region, d.name)
		}
		s.rotateDue(ctx, db, now)
	}
}

// putVersion adds a version with the given labels (default AWSCURRENT) and
// returns its id. The same token with the same value is the same request
// again; the same token with another value is refused.
func (s *Service) putVersion(ctx context.Context, r *secretRec, token string, plain []byte, binary bool, stages []string) (string, error) {
	if _, ok := r.Versions[token]; ok {
		got, err := s.reveal(ctx, r, token)
		if err == nil && string(got) == string(plain) {
			return token, nil
		}
		return "", smerr("ResourceExistsException", "You can't modify an existing secret version, but you can create a new version.")
	}
	v, err := s.protect(ctx, r, token, plain)
	if err != nil {
		return "", err
	}
	v.Binary = binary
	addVersion(r.Versions, token, v, stages)
	r.LastChanged = protocol.At(s.now())
	return token, nil
}

type getValueIn struct {
	SecretId     string `json:"SecretId"`
	VersionId    string `json:"VersionId"`
	VersionStage string `json:"VersionStage"`
}

// SecretValue is GetSecretValue's output.
type SecretValue struct {
	ARN           string   `json:"ARN"`
	Name          string   `json:"Name"`
	VersionId     string   `json:"VersionId"`
	SecretBinary  []byte   `json:"SecretBinary,omitempty"`
	SecretString  *string  `json:"SecretString,omitempty"`
	VersionStages []string `json:"VersionStages"`
	CreatedDate   Time     `json:"CreatedDate"`
}

// getValue reads a version and records the access (by day, as AWS reports).
func (s *Service) getValue(ctx context.Context, in *getValueIn) (*SecretValue, error) {
	var out *SecretValue
	_, err := s.modify(ctx, in.SecretId, false, func(_ protocol.Caller, r *secretRec) error {
		id := in.VersionId
		switch {
		case id != "" && in.VersionStage != "":
			if v, ok := r.Versions[id]; !ok || !slices.Contains(v.Stages, in.VersionStage) {
				return smerr("ResourceNotFoundException", "Secrets Manager can't find the specified secret value for VersionId: %s and staging label: %s", id, in.VersionStage)
			}
		case id != "":
			if _, ok := r.Versions[id]; !ok {
				return smerr("ResourceNotFoundException", "Secrets Manager can't find the specified secret value for VersionId: %s", id)
			}
		default:
			stage := in.VersionStage
			if stage == "" {
				stage = current
			}
			if id = holder(r.Versions, stage); id == "" {
				return smerr("ResourceNotFoundException", "Secrets Manager can't find the specified secret value for staging label: %s", stage)
			}
		}
		plain, err := s.reveal(ctx, r, id)
		if err != nil {
			return err
		}
		v := r.Versions[id]
		out = &SecretValue{ARN: r.ARN, Name: r.Name, VersionId: id, VersionStages: v.Stages, CreatedDate: v.Created}
		if out.VersionStages == nil {
			out.VersionStages = []string{}
		}
		if v.Binary {
			out.SecretBinary = plain
		} else {
			str := string(plain)
			out.SecretString = &str
		}
		day := protocol.At(s.now().Truncate(24 * time.Hour))
		r.LastAccessed, v.LastAccessed = &day, &day
		return nil
	})
	return out, err
}

type putValueIn struct {
	SecretId           string   `json:"SecretId"`
	ClientRequestToken string   `json:"ClientRequestToken"`
	VersionStages      []string `json:"VersionStages"`
	RotationToken      string   `json:"RotationToken"`
	value
}

type versionEntry struct {
	VersionId        string   `json:"VersionId"`
	VersionStages    []string `json:"VersionStages,omitempty"`
	LastAccessedDate *Time    `json:"LastAccessedDate,omitempty"`
	CreatedDate      Time     `json:"CreatedDate"`
	KmsKeyIds        []string `json:"KmsKeyIds,omitempty"`
}

type moveStageIn struct {
	SecretId            string `json:"SecretId"`
	VersionStage        string `json:"VersionStage"`
	RemoveFromVersionId string `json:"RemoveFromVersionId"`
	MoveToVersionId     string `json:"MoveToVersionId"`
}

func (s *Service) registerValues() {
	t := s.table
	protocol.Register(t, "GetSecretValue", s.getValue)
	protocol.Register(t, "PutSecretValue", func(ctx context.Context, in *putValueIn) (*putValueOut, error) {
		token, err := checkToken(in.ClientRequestToken)
		if err != nil {
			return nil, err
		}
		if err := checkStages(in.VersionStages); err != nil {
			return nil, err
		}
		plain, binary, present, err := in.value.bytes()
		if err != nil {
			return nil, err
		}
		if !present {
			return nil, invalidReq("You must provide either SecretString or SecretBinary.")
		}
		var out putValueOut
		r, err := s.modify(ctx, in.SecretId, false, func(_ protocol.Caller, r *secretRec) error {
			id, err := s.putVersion(ctx, r, token, plain, binary, in.VersionStages)
			if err != nil {
				return err
			}
			out.VersionId, out.VersionStages = id, r.Versions[id].Stages
			return nil
		})
		if err != nil {
			return nil, err
		}
		out.ARN, out.Name = r.ARN, r.Name
		return &out, nil
	})
	protocol.Register(t, "UpdateSecretVersionStage", func(ctx context.Context, in *moveStageIn) (*secretRef, error) {
		if in.VersionStage == "" || (in.RemoveFromVersionId == "" && in.MoveToVersionId == "") {
			return nil, invalidParam("VersionStage and RemoveFromVersionId or MoveToVersionId are required.")
		}
		r, err := s.modify(ctx, in.SecretId, false, func(_ protocol.Caller, r *secretRec) error {
			return moveStage(r.Versions, in)
		})
		if err != nil {
			return nil, err
		}
		return &secretRef{ARN: r.ARN, Name: r.Name}, nil
	})
	protocol.Register(t, "ListSecretVersionIds", func(ctx context.Context, in *struct {
		SecretId          string `json:"SecretId"`
		IncludeDeprecated bool   `json:"IncludeDeprecated"`
		MaxResults        int    `json:"MaxResults"`
		NextToken         string `json:"NextToken"`
	}) (*struct {
		Versions  []versionEntry `json:"Versions"`
		NextToken string         `json:"NextToken,omitempty"`
		ARN       string         `json:"ARN"`
		Name      string         `json:"Name"`
	}, error) {
		r, err := s.read(ctx, in.SecretId)
		if err != nil {
			return nil, err
		}
		var all []versionEntry
		for id, v := range r.Versions {
			if len(v.Stages) == 0 && !in.IncludeDeprecated {
				continue
			}
			e := versionEntry{VersionId: id, VersionStages: v.Stages, LastAccessedDate: v.LastAccessed, CreatedDate: v.Created}
			if v.KeyID != "" {
				e.KmsKeyIds = []string{v.KeyID}
			}
			all = append(all, e)
		}
		sort.Slice(all, func(i, j int) bool {
			return all[i].CreatedDate.Before(all[j].CreatedDate.Time) || (all[i].CreatedDate.Equal(all[j].CreatedDate.Time) && all[i].VersionId < all[j].VersionId)
		})
		items, next, err := pageOf(all, in.MaxResults, in.NextToken, 100, 100)
		return &struct {
			Versions  []versionEntry `json:"Versions"`
			NextToken string         `json:"NextToken,omitempty"`
			ARN       string         `json:"ARN"`
			Name      string         `json:"Name"`
		}{items, next, r.ARN, r.Name}, err
	})
}

type putValueOut struct {
	ARN           string   `json:"ARN"`
	Name          string   `json:"Name"`
	VersionId     string   `json:"VersionId"`
	VersionStages []string `json:"VersionStages"`
}

// moveStage applies UpdateSecretVersionStage's rules.
func moveStage(vers map[string]*versionRec, in *moveStageIn) error {
	for _, id := range []string{in.RemoveFromVersionId, in.MoveToVersionId} {
		if id != "" {
			if _, ok := vers[id]; !ok {
				return smerr("ResourceNotFoundException", "Secrets Manager can't find the specified secret value for VersionId: %s", id)
			}
		}
	}
	if in.RemoveFromVersionId != "" && !slices.Contains(vers[in.RemoveFromVersionId].Stages, in.VersionStage) {
		return invalidParam("The staging label %s isn't attached to version %s.", in.VersionStage, in.RemoveFromVersionId)
	}
	if in.MoveToVersionId == "" {
		detach(vers, in.VersionStage, in.RemoveFromVersionId)
		return nil
	}
	if from := holder(vers, in.VersionStage); from != "" && from != in.MoveToVersionId && from != in.RemoveFromVersionId {
		return invalidParam("The staging label %s is attached to version %s; give that version as RemoveFromVersionId to move it.", in.VersionStage, from)
	}
	attach(vers, in.VersionStage, in.MoveToVersionId)
	return nil
}

func kmsContext(ctx context.Context, secret *secretRec) context.Context {
	return awslocal.WithForwardedCall(ctx, awslocal.ForwardedCall{Service: "secretsmanager", SourceARN: secret.ARN,
		EncryptionContext: map[string]string{"SecretARN": secret.ARN}})
}
