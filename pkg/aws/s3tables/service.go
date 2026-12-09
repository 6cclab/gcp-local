// Package s3tables emulates Amazon S3 Tables' control plane (restJson): table
// buckets, namespaces and Iceberg tables with their metadata locations, table
// bucket and table policies, encryption, maintenance configuration and tags.
//
// Each table gets a backing S3 bucket named ID--table-s3 that aws-local
// manages: its initial Iceberg metadata file is written there, and a client
// that writes data and metadata files to the table's warehouseLocation can
// move the table forward with UpdateTableMetadataLocation. Nothing here runs
// queries or maintenance, and the Iceberg REST catalog endpoint isn't served.
package s3tables

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

var schema = []string{
	`CREATE TABLE table_buckets (
		region TEXT NOT NULL, name TEXT NOT NULL, id TEXT NOT NULL, created INTEGER NOT NULL,
		policy TEXT NOT NULL DEFAULT '', encryption TEXT NOT NULL DEFAULT '', maintenance TEXT NOT NULL DEFAULT '{}',
		tags TEXT NOT NULL DEFAULT '{}',
		PRIMARY KEY (region, name)
	);
	CREATE TABLE namespaces (
		region TEXT NOT NULL, bucket TEXT NOT NULL, name TEXT NOT NULL, id TEXT NOT NULL,
		created INTEGER NOT NULL, created_by TEXT NOT NULL,
		PRIMARY KEY (region, bucket, name)
	);
	CREATE TABLE tables (
		region TEXT NOT NULL, bucket TEXT NOT NULL, namespace TEXT NOT NULL, name TEXT NOT NULL, id TEXT NOT NULL UNIQUE,
		created INTEGER NOT NULL, modified INTEGER NOT NULL, created_by TEXT NOT NULL, format TEXT NOT NULL,
		metadata_location TEXT NOT NULL DEFAULT '', warehouse_location TEXT NOT NULL, version_token TEXT NOT NULL,
		policy TEXT NOT NULL DEFAULT '', maintenance TEXT NOT NULL DEFAULT '{}', encryption TEXT NOT NULL DEFAULT '',
		tags TEXT NOT NULL DEFAULT '{}', store TEXT NOT NULL,
		PRIMARY KEY (region, bucket, namespace, name)
	)`,
}

// Store is the S3 that holds a table's files.
type Store interface {
	CreateTableStore(ctx context.Context, account, region, name string) error
	DeleteTableStore(ctx context.Context, name string) error
	PutObject(ctx context.Context, account, region, bucket, key string, body []byte) error
}

// Service is S3 Tables.
type Service struct {
	dbs   *awslocal.DBs
	table *protocol.Table
	now   func() time.Time
	store Store
}

// Open opens S3 Tables' state. store may be nil, which leaves tables without
// backing buckets or metadata files.
func Open(stateDir string, now func() time.Time, store Store) *Service {
	if now == nil {
		now = time.Now
	}
	s := &Service{dbs: awslocal.NewDBs(stateDir, "s3tables", schema), table: protocol.NewTable("s3tables"), now: now, store: store}
	s.register()
	return s
}

func (s *Service) Close() error           { return s.dbs.Close() }
func (s *Service) Table() *protocol.Table { return s.table }

func notFound(format string, args ...any) error {
	return protocol.NotFound("NotFoundException", format, args...)
}
func conflict(format string, args ...any) error {
	return protocol.Conflict("ConflictException", format, args...)
}
func badRequest(format string, args ...any) error {
	return protocol.Errorf(400, "BadRequestException", format, args...)
}

var (
	bucketName    = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,61}[a-z0-9]$`)
	identifier    = regexp.MustCompile(`^[0-9a-z_]{1,255}$`)
	bucketARNForm = regexp.MustCompile(`^bucket/([^/]+)$`)
	tableARNForm  = regexp.MustCompile(`^bucket/([^/]+)/table/([0-9a-f-]+)$`)
)

// checkBucketName applies the table bucket naming rules.
func checkBucketName(name string) error {
	if !bucketName.MatchString(name) || strings.Contains(name, "..") {
		return badRequest("The table bucket name must be 3 to 63 characters: lowercase letters, numbers and hyphens, starting and ending with a letter or number.")
	}
	for _, prefix := range []string{"xn--", "sthree-", "amzn-s3-demo-"} {
		if strings.HasPrefix(name, prefix) {
			return badRequest("The table bucket name can't start with %s.", prefix)
		}
	}
	for _, suffix := range []string{"-s3alias", "--ol-s3", "--x-s3", "--table-s3"} {
		if strings.HasSuffix(name, suffix) {
			return badRequest("The table bucket name can't end with %s.", suffix)
		}
	}
	return nil
}

// checkIdentifier applies the namespace and table naming rules: 1 to 255
// lowercase letters, numbers and underscores, starting and ending with a
// letter or number, and not starting with "aws".
func checkIdentifier(kind, name string) error {
	if !identifier.MatchString(name) || strings.HasPrefix(name, "_") || strings.HasSuffix(name, "_") {
		return badRequest("The %s name must be 1 to 255 characters: lowercase letters, numbers and underscores, starting and ending with a letter or number.", kind)
	}
	if strings.HasPrefix(name, "aws") {
		return badRequest("The %s name can't start with aws.", kind)
	}
	return nil
}

// parseBucketARN reads arn:aws:s3tables:REGION:ACCOUNT:bucket/NAME.
func parseBucketARN(arn string) (region, account, name string, err error) {
	a, perr := awslocal.ParseARN(arn)
	if perr != nil || a.Service != "s3tables" {
		return "", "", "", badRequest("%q isn't a table bucket ARN.", arn)
	}
	m := bucketARNForm.FindStringSubmatch(a.Resource)
	if m == nil {
		return "", "", "", badRequest("%q isn't a table bucket ARN.", arn)
	}
	return a.Region, a.Account, m[1], nil
}

func bucketARN(region, account, name string) string {
	return awslocal.MakeARN("s3tables", region, account, "bucket/"+name)
}

func tableARN(region, account, bucket, id string) string {
	return awslocal.MakeARN("s3tables", region, account, "bucket/"+bucket+"/table/"+id)
}

func iso(ms int64) string { return time.UnixMilli(ms).UTC().Format("2006-01-02T15:04:05.000Z") }

func marshal(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// bucketIn is the part of a request that names a table bucket.
type bucketIn struct {
	TableBucketARN string `json:"tableBucketARN"`
}

func (b bucketIn) AuthorizationFields() map[string]any {
	return map[string]any{"ResourceArn": b.TableBucketARN}
}

// tableIn names a table by its bucket, namespace and name.
type tableIn struct {
	bucketIn
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

func (t tableIn) AuthorizationFields() map[string]any {
	_, _, bucket, _ := parseBucketARN(t.TableBucketARN)
	return map[string]any{"TableBucketName": bucket, "TableID": "*"}
}

// resolved is a table bucket looked up for a caller.
type resolved struct {
	db      *sql.DB
	region  string
	account string
	name    string
	id      string
	created int64
}

func (s *Service) bucket(ctx context.Context, arn string) (*resolved, error) {
	region, account, name, err := parseBucketARN(arn)
	if err != nil {
		return nil, err
	}
	caller := protocol.CallerFrom(ctx)
	if account != caller.Account {
		return nil, protocol.Errorf(403, "AccessDeniedException", "The table bucket %s belongs to another account.", arn)
	}
	db, err := s.dbs.For(account)
	if err != nil {
		return nil, err
	}
	r := &resolved{db: db, region: region, account: account, name: name}
	err = db.QueryRowContext(ctx, `SELECT id, created FROM table_buckets WHERE region = ? AND name = ?`, region, name).Scan(&r.id, &r.created)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, notFound("The specified table bucket %s doesn't exist.", name)
	}
	return r, err
}

func (r *resolved) arn() string { return bucketARN(r.region, r.account, r.name) }

// page works out a list's limit, start and next token.
func page(max string, def, ceiling int) (int, error) {
	if max == "" {
		return def, nil
	}
	n, err := strconv.Atoi(max)
	if err != nil || n < 1 || n > ceiling {
		return 0, badRequest("The maximum must be a number from 1 to %d.", ceiling)
	}
	return n, nil
}

type tableBucketOut struct {
	ARN            string `json:"arn"`
	Name           string `json:"name"`
	OwnerAccountID string `json:"ownerAccountId"`
	CreatedAt      string `json:"createdAt"`
	TableBucketID  string `json:"tableBucketId"`
	Type           string `json:"type"`
}

type createBucketIn struct {
	Name                      string            `json:"name"`
	EncryptionConfiguration   *encryption       `json:"encryptionConfiguration,omitempty"`
	StorageClassConfiguration json.RawMessage   `json:"storageClassConfiguration,omitempty"`
	Tags                      map[string]string `json:"tags,omitempty"`
}

type encryption struct {
	SSEAlgorithm string `json:"sseAlgorithm"`
	KMSKeyARN    string `json:"kmsKeyArn,omitempty"`
}

var defaultEncryption = encryption{SSEAlgorithm: "AES256"}

func (e *encryption) validate() error {
	if e == nil {
		return nil
	}
	switch e.SSEAlgorithm {
	case "AES256":
		if e.KMSKeyARN != "" {
			return badRequest("A KMS key ARN needs the aws:kms algorithm.")
		}
	case "aws:kms":
		if e.KMSKeyARN == "" {
			return badRequest("The aws:kms algorithm needs a KMS key ARN.")
		}
	default:
		return badRequest("The encryption algorithm must be AES256 or aws:kms.")
	}
	return nil
}

func (s *Service) createTableBucket(ctx context.Context, in *createBucketIn) (*struct {
	ARN string `json:"arn"`
}, error) {
	if err := checkBucketName(in.Name); err != nil {
		return nil, err
	}
	if err := in.EncryptionConfiguration.validate(); err != nil {
		return nil, err
	}
	caller := protocol.CallerFrom(ctx)
	db, err := s.dbs.For(caller.Account)
	if err != nil {
		return nil, err
	}
	enc := ""
	if in.EncryptionConfiguration != nil {
		enc = marshal(in.EncryptionConfiguration)
	}
	result, err := db.ExecContext(ctx, `INSERT INTO table_buckets (region, name, id, created, encryption, tags) VALUES (?,?,?,?,?,?) ON CONFLICT DO NOTHING`,
		caller.Region, in.Name, uuid.NewString(), s.now().UnixMilli(), enc, marshal(orEmpty(in.Tags)))
	if err != nil {
		return nil, err
	}
	if n, _ := result.RowsAffected(); n == 0 {
		return nil, conflict("A table bucket named %s already exists.", in.Name)
	}
	return &struct {
		ARN string `json:"arn"`
	}{bucketARN(caller.Region, caller.Account, in.Name)}, nil
}

func orEmpty(m map[string]string) map[string]string {
	if m == nil {
		return map[string]string{}
	}
	return m
}

func (s *Service) getTableBucket(ctx context.Context, in *bucketIn) (*tableBucketOut, error) {
	b, err := s.bucket(ctx, in.TableBucketARN)
	if err != nil {
		return nil, err
	}
	return b.out(), nil
}

func (r *resolved) out() *tableBucketOut {
	return &tableBucketOut{ARN: r.arn(), Name: r.name, OwnerAccountID: r.account, CreatedAt: iso(r.created), TableBucketID: r.id, Type: "customer"}
}

type listBucketsIn struct {
	Prefix            string `json:"prefix"`
	ContinuationToken string `json:"continuationToken"`
	MaxBuckets        string `json:"maxBuckets"`
	Type              string `json:"type"`
}

func (s *Service) listTableBuckets(ctx context.Context, in *listBucketsIn) (*struct {
	TableBuckets      []*tableBucketOut `json:"tableBuckets"`
	ContinuationToken string            `json:"continuationToken,omitempty"`
}, error) {
	limit, err := page(in.MaxBuckets, 1000, 1000)
	if err != nil {
		return nil, err
	}
	caller := protocol.CallerFrom(ctx)
	db, err := s.dbs.For(caller.Account)
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, `SELECT name, id, created FROM table_buckets WHERE region = ? AND name > ? AND substr(name, 1, ?) = ? ORDER BY name LIMIT ?`,
		caller.Region, in.ContinuationToken, len(in.Prefix), in.Prefix, limit+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := &struct {
		TableBuckets      []*tableBucketOut `json:"tableBuckets"`
		ContinuationToken string            `json:"continuationToken,omitempty"`
	}{TableBuckets: []*tableBucketOut{}}
	for rows.Next() {
		r := &resolved{region: caller.Region, account: caller.Account}
		if err := rows.Scan(&r.name, &r.id, &r.created); err != nil {
			return nil, err
		}
		out.TableBuckets = append(out.TableBuckets, r.out())
	}
	if len(out.TableBuckets) > limit {
		out.TableBuckets = out.TableBuckets[:limit]
		out.ContinuationToken = out.TableBuckets[limit-1].Name
	}
	return out, rows.Err()
}

func (s *Service) deleteTableBucket(ctx context.Context, in *bucketIn) (*struct{}, error) {
	b, err := s.bucket(ctx, in.TableBucketARN)
	if err != nil {
		return nil, err
	}
	var n int
	if err := b.db.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM namespaces WHERE region = ? AND bucket = ?) + (SELECT COUNT(*) FROM tables WHERE region = ? AND bucket = ?)`,
		b.region, b.name, b.region, b.name).Scan(&n); err != nil {
		return nil, err
	}
	if n > 0 {
		return nil, conflict("The table bucket %s isn't empty. Delete its tables and namespaces first.", b.name)
	}
	_, err = b.db.ExecContext(ctx, `DELETE FROM table_buckets WHERE region = ? AND name = ?`, b.region, b.name)
	return nil, err
}

type bucketPolicyIn struct {
	bucketIn
	ResourcePolicy string `json:"resourcePolicy"`
}

type policyOut struct {
	ResourcePolicy string `json:"resourcePolicy"`
}

func checkPolicy(document string) error {
	var doc struct{ Statement json.RawMessage }
	if json.Unmarshal([]byte(document), &doc) != nil || len(doc.Statement) == 0 {
		return badRequest("The resource policy must be a JSON policy document with a Statement.")
	}
	return nil
}

func (s *Service) putBucketPolicy(ctx context.Context, in *bucketPolicyIn) (*struct{}, error) {
	b, err := s.bucket(ctx, in.TableBucketARN)
	if err != nil {
		return nil, err
	}
	if err := checkPolicy(in.ResourcePolicy); err != nil {
		return nil, err
	}
	_, err = b.db.ExecContext(ctx, `UPDATE table_buckets SET policy = ? WHERE region = ? AND name = ?`, in.ResourcePolicy, b.region, b.name)
	return nil, err
}

func (s *Service) getBucketPolicy(ctx context.Context, in *bucketIn) (*policyOut, error) {
	b, err := s.bucket(ctx, in.TableBucketARN)
	if err != nil {
		return nil, err
	}
	var doc string
	if err := b.db.QueryRowContext(ctx, `SELECT policy FROM table_buckets WHERE region = ? AND name = ?`, b.region, b.name).Scan(&doc); err != nil {
		return nil, err
	}
	if doc == "" {
		return nil, notFound("The table bucket %s has no policy.", b.name)
	}
	return &policyOut{doc}, nil
}

func (s *Service) deleteBucketPolicy(ctx context.Context, in *bucketIn) (*struct{}, error) {
	b, err := s.bucket(ctx, in.TableBucketARN)
	if err != nil {
		return nil, err
	}
	_, err = b.db.ExecContext(ctx, `UPDATE table_buckets SET policy = '' WHERE region = ? AND name = ?`, b.region, b.name)
	return nil, err
}

type bucketEncryptionIn struct {
	bucketIn
	EncryptionConfiguration *encryption `json:"encryptionConfiguration"`
}

func (s *Service) putBucketEncryption(ctx context.Context, in *bucketEncryptionIn) (*struct{}, error) {
	b, err := s.bucket(ctx, in.TableBucketARN)
	if err != nil {
		return nil, err
	}
	if in.EncryptionConfiguration == nil {
		return nil, badRequest("An encryption configuration is required.")
	}
	if err := in.EncryptionConfiguration.validate(); err != nil {
		return nil, err
	}
	_, err = b.db.ExecContext(ctx, `UPDATE table_buckets SET encryption = ? WHERE region = ? AND name = ?`, marshal(in.EncryptionConfiguration), b.region, b.name)
	return nil, err
}

func storedEncryption(raw string) *encryption {
	e := defaultEncryption
	if raw != "" {
		json.Unmarshal([]byte(raw), &e)
	}
	return &e
}

func (s *Service) getBucketEncryption(ctx context.Context, in *bucketIn) (*struct {
	EncryptionConfiguration *encryption `json:"encryptionConfiguration"`
}, error) {
	b, err := s.bucket(ctx, in.TableBucketARN)
	if err != nil {
		return nil, err
	}
	var raw string
	if err := b.db.QueryRowContext(ctx, `SELECT encryption FROM table_buckets WHERE region = ? AND name = ?`, b.region, b.name).Scan(&raw); err != nil {
		return nil, err
	}
	return &struct {
		EncryptionConfiguration *encryption `json:"encryptionConfiguration"`
	}{storedEncryption(raw)}, nil
}

func (s *Service) deleteBucketEncryption(ctx context.Context, in *bucketIn) (*struct{}, error) {
	b, err := s.bucket(ctx, in.TableBucketARN)
	if err != nil {
		return nil, err
	}
	_, err = b.db.ExecContext(ctx, `UPDATE table_buckets SET encryption = '' WHERE region = ? AND name = ?`, b.region, b.name)
	return nil, err
}

// Namespaces.

type createNamespaceIn struct {
	bucketIn
	Namespace []string `json:"namespace"`
}

type namespaceOut struct {
	Namespace      []string `json:"namespace"`
	CreatedAt      string   `json:"createdAt"`
	CreatedBy      string   `json:"createdBy"`
	OwnerAccountID string   `json:"ownerAccountId"`
	NamespaceID    string   `json:"namespaceId"`
	TableBucketID  string   `json:"tableBucketId"`
}

func (s *Service) createNamespace(ctx context.Context, in *createNamespaceIn) (*struct {
	TableBucketARN string   `json:"tableBucketARN"`
	Namespace      []string `json:"namespace"`
}, error) {
	b, err := s.bucket(ctx, in.TableBucketARN)
	if err != nil {
		return nil, err
	}
	if len(in.Namespace) != 1 {
		return nil, badRequest("A namespace has exactly one level.")
	}
	if err := checkIdentifier("namespace", in.Namespace[0]); err != nil {
		return nil, err
	}
	result, err := b.db.ExecContext(ctx, `INSERT INTO namespaces (region, bucket, name, id, created, created_by) VALUES (?,?,?,?,?,?) ON CONFLICT DO NOTHING`,
		b.region, b.name, in.Namespace[0], uuid.NewString(), s.now().UnixMilli(), protocol.CallerFrom(ctx).Arn)
	if err != nil {
		return nil, err
	}
	if n, _ := result.RowsAffected(); n == 0 {
		return nil, conflict("The namespace %s already exists.", in.Namespace[0])
	}
	return &struct {
		TableBucketARN string   `json:"tableBucketARN"`
		Namespace      []string `json:"namespace"`
	}{b.arn(), in.Namespace}, nil
}

type namespaceIn struct {
	bucketIn
	Namespace string `json:"namespace"`
}

func (s *Service) namespace(ctx context.Context, b *resolved, name string) (*namespaceOut, error) {
	out := &namespaceOut{Namespace: []string{name}, OwnerAccountID: b.account, TableBucketID: b.id}
	var created int64
	err := b.db.QueryRowContext(ctx, `SELECT id, created, created_by FROM namespaces WHERE region = ? AND bucket = ? AND name = ?`, b.region, b.name, name).
		Scan(&out.NamespaceID, &created, &out.CreatedBy)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, notFound("The namespace %s doesn't exist in table bucket %s.", name, b.name)
	}
	out.CreatedAt = iso(created)
	return out, err
}

func (s *Service) getNamespace(ctx context.Context, in *namespaceIn) (*namespaceOut, error) {
	b, err := s.bucket(ctx, in.TableBucketARN)
	if err != nil {
		return nil, err
	}
	return s.namespace(ctx, b, in.Namespace)
}

type listNamespacesIn struct {
	bucketIn
	Prefix            string `json:"prefix"`
	ContinuationToken string `json:"continuationToken"`
	MaxNamespaces     string `json:"maxNamespaces"`
}

func (s *Service) listNamespaces(ctx context.Context, in *listNamespacesIn) (*struct {
	Namespaces        []*namespaceOut `json:"namespaces"`
	ContinuationToken string          `json:"continuationToken,omitempty"`
}, error) {
	b, err := s.bucket(ctx, in.TableBucketARN)
	if err != nil {
		return nil, err
	}
	limit, err := page(in.MaxNamespaces, 1000, 1000)
	if err != nil {
		return nil, err
	}
	rows, err := b.db.QueryContext(ctx, `SELECT name FROM namespaces WHERE region = ? AND bucket = ? AND name > ? AND substr(name, 1, ?) = ? ORDER BY name LIMIT ?`,
		b.region, b.name, in.ContinuationToken, len(in.Prefix), in.Prefix, limit+1)
	if err != nil {
		return nil, err
	}
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return nil, err
		}
		names = append(names, name)
	}
	rows.Close()
	out := &struct {
		Namespaces        []*namespaceOut `json:"namespaces"`
		ContinuationToken string          `json:"continuationToken,omitempty"`
	}{Namespaces: []*namespaceOut{}}
	if len(names) > limit {
		names = names[:limit]
		out.ContinuationToken = names[limit-1]
	}
	for _, name := range names {
		ns, err := s.namespace(ctx, b, name)
		if err != nil {
			return nil, err
		}
		out.Namespaces = append(out.Namespaces, ns)
	}
	return out, nil
}

func (s *Service) deleteNamespace(ctx context.Context, in *namespaceIn) (*struct{}, error) {
	b, err := s.bucket(ctx, in.TableBucketARN)
	if err != nil {
		return nil, err
	}
	if _, err := s.namespace(ctx, b, in.Namespace); err != nil {
		return nil, err
	}
	var n int
	if err := b.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM tables WHERE region = ? AND bucket = ? AND namespace = ?`, b.region, b.name, in.Namespace).Scan(&n); err != nil {
		return nil, err
	}
	if n > 0 {
		return nil, conflict("The namespace %s still has tables. Delete them first.", in.Namespace)
	}
	_, err = b.db.ExecContext(ctx, `DELETE FROM namespaces WHERE region = ? AND bucket = ? AND name = ?`, b.region, b.name, in.Namespace)
	return nil, err
}

// Tags, shared by table buckets and tables.

type tagIn struct {
	ResourceArn string            `json:"resourceArn"`
	Tags        map[string]string `json:"tags"`
	TagKeys     []string          `json:"tagKeys"`
}

func (t tagIn) AuthorizationFields() map[string]any {
	return map[string]any{"ResourceArn": t.ResourceArn}
}

// tagTarget is the table or bucket row a tag operation changes.
func (s *Service) tagTarget(ctx context.Context, arn string) (db *sql.DB, query, update string, args []any, err error) {
	a, perr := awslocal.ParseARN(arn)
	if perr != nil || a.Service != "s3tables" {
		return nil, "", "", nil, badRequest("%q isn't an S3 Tables ARN.", arn)
	}
	if a.Account != protocol.CallerFrom(ctx).Account {
		return nil, "", "", nil, protocol.Errorf(403, "AccessDeniedException", "The resource %s belongs to another account.", arn)
	}
	if db, err = s.dbs.For(a.Account); err != nil {
		return nil, "", "", nil, err
	}
	if m := tableARNForm.FindStringSubmatch(a.Resource); m != nil {
		return db, `SELECT tags FROM tables WHERE id = ? AND bucket = ? AND region = ?`, `UPDATE tables SET tags = ? WHERE id = ? AND bucket = ? AND region = ?`, []any{m[2], m[1], a.Region}, nil
	}
	if m := bucketARNForm.FindStringSubmatch(a.Resource); m != nil {
		return db, `SELECT tags FROM table_buckets WHERE name = ? AND region = ?`, `UPDATE table_buckets SET tags = ? WHERE name = ? AND region = ?`, []any{m[1], a.Region}, nil
	}
	return nil, "", "", nil, badRequest("%q isn't a table bucket or table ARN.", arn)
}

func (s *Service) changeTags(ctx context.Context, arn string, change func(map[string]string)) (map[string]string, error) {
	db, query, update, args, err := s.tagTarget(ctx, arn)
	if err != nil {
		return nil, err
	}
	var raw string
	if err := db.QueryRowContext(ctx, query, args...).Scan(&raw); errors.Is(err, sql.ErrNoRows) {
		return nil, notFound("The resource %s doesn't exist.", arn)
	} else if err != nil {
		return nil, err
	}
	tags := map[string]string{}
	json.Unmarshal([]byte(raw), &tags)
	change(tags)
	_, err = db.ExecContext(ctx, update, append([]any{marshal(tags)}, args...)...)
	return tags, err
}

func (s *Service) tagResource(ctx context.Context, in *tagIn) (*struct{}, error) {
	_, err := s.changeTags(ctx, in.ResourceArn, func(tags map[string]string) {
		for k, v := range in.Tags {
			tags[k] = v
		}
	})
	return nil, err
}

func (s *Service) untagResource(ctx context.Context, in *tagIn) (*struct{}, error) {
	_, err := s.changeTags(ctx, in.ResourceArn, func(tags map[string]string) {
		for _, k := range in.TagKeys {
			delete(tags, k)
		}
	})
	return nil, err
}

func (s *Service) listTags(ctx context.Context, in *tagIn) (*struct {
	Tags map[string]string `json:"tags"`
}, error) {
	tags, err := s.changeTags(ctx, in.ResourceArn, func(map[string]string) {})
	return &struct {
		Tags map[string]string `json:"tags"`
	}{tags}, err
}

func newVersionToken() string { return strings.ReplaceAll(uuid.NewString(), "-", "")[:20] }
