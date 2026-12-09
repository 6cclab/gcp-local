package s3tables

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

type icebergField struct {
	ID       int    `json:"id,omitempty"`
	Name     string `json:"name"`
	Type     string `json:"type"`
	Required bool   `json:"required,omitempty"`
}

type createTableIn struct {
	tableIn
	Format   string `json:"format"`
	Metadata *struct {
		Iceberg *struct {
			Schema *struct {
				Fields []icebergField `json:"fields"`
			} `json:"schema"`
			Properties map[string]string `json:"properties,omitempty"`
		} `json:"iceberg"`
	} `json:"metadata,omitempty"`
	EncryptionConfiguration   *encryption       `json:"encryptionConfiguration,omitempty"`
	StorageClassConfiguration json.RawMessage   `json:"storageClassConfiguration,omitempty"`
	Tags                      map[string]string `json:"tags,omitempty"`
}

// icebergMetadata is the first metadata file of a table: format version 2,
// the schema the request gave, no snapshots.
func icebergMetadata(location, tableID string, fields []icebergField, properties map[string]string, nowMs int64) []byte {
	columns := make([]map[string]any, 0, len(fields))
	last := 0
	for i, f := range fields {
		id := f.ID
		if id == 0 {
			id = i + 1
		}
		if id > last {
			last = id
		}
		columns = append(columns, map[string]any{"id": id, "name": f.Name, "required": f.Required, "type": f.Type})
	}
	if properties == nil {
		properties = map[string]string{}
	}
	doc, _ := json.Marshal(map[string]any{
		"format-version": 2, "table-uuid": tableID, "location": location, "last-sequence-number": 0,
		"last-updated-ms": nowMs, "last-column-id": last, "current-schema-id": 0,
		"schemas":         []any{map[string]any{"type": "struct", "schema-id": 0, "fields": columns}},
		"default-spec-id": 0, "partition-specs": []any{map[string]any{"spec-id": 0, "fields": []any{}}}, "last-partition-id": 999,
		"default-sort-order-id": 0, "sort-orders": []any{map[string]any{"order-id": 0, "fields": []any{}}},
		"properties": properties, "current-snapshot-id": -1, "snapshots": []any{}, "snapshot-log": []any{}, "metadata-log": []any{},
	})
	return doc
}

func (s *Service) createTable(ctx context.Context, in *createTableIn) (*struct {
	TableARN     string `json:"tableARN"`
	VersionToken string `json:"versionToken"`
}, error) {
	b, err := s.bucket(ctx, in.TableBucketARN)
	if err != nil {
		return nil, err
	}
	if err := checkIdentifier("table", in.Name); err != nil {
		return nil, err
	}
	if in.Format != "" && in.Format != "ICEBERG" {
		return nil, badRequest("The table format must be ICEBERG.")
	}
	if err := in.EncryptionConfiguration.validate(); err != nil {
		return nil, err
	}
	if _, err := s.namespace(ctx, b, in.Namespace); err != nil {
		return nil, err
	}
	id := uuid.NewString()
	store := strings.ReplaceAll(id, "-", "")[:24] + "--table-s3"
	warehouse := "s3://" + store
	var fields []icebergField
	var properties map[string]string
	if in.Metadata != nil && in.Metadata.Iceberg != nil {
		properties = in.Metadata.Iceberg.Properties
		if in.Metadata.Iceberg.Schema != nil {
			fields = in.Metadata.Iceberg.Schema.Fields
		}
	}
	for _, f := range fields {
		if f.Name == "" || f.Type == "" {
			return nil, badRequest("Each schema field needs a name and a type.")
		}
	}
	now := s.now().UnixMilli()
	token := newVersionToken()
	enc := ""
	if in.EncryptionConfiguration != nil {
		enc = marshal(in.EncryptionConfiguration)
	}
	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `INSERT INTO tables (region, bucket, namespace, name, id, created, modified, created_by, format, warehouse_location, version_token, encryption, tags, store)
		VALUES (?,?,?,?,?,?,?,?,'ICEBERG',?,?,?,?,?) ON CONFLICT DO NOTHING`,
		b.region, b.name, in.Namespace, in.Name, id, now, now, protocol.CallerFrom(ctx).Arn, warehouse, token, enc, marshal(orEmpty(in.Tags)), store)
	if err != nil {
		return nil, err
	}
	if n, _ := result.RowsAffected(); n == 0 {
		return nil, conflict("The table %s already exists in namespace %s.", in.Name, in.Namespace)
	}
	metadata := ""
	if s.store != nil {
		if err := s.store.CreateTableStore(ctx, b.account, b.region, store); err != nil {
			return nil, err
		}
		key := fmt.Sprintf("metadata/00000-%s.metadata.json", uuid.NewString())
		if err := s.store.PutObject(ctx, b.account, b.region, store, key, icebergMetadata(warehouse, id, fields, properties, now)); err != nil {
			s.store.DeleteTableStore(ctx, store)
			return nil, err
		}
		metadata = warehouse + "/" + key
		if _, err := tx.ExecContext(ctx, `UPDATE tables SET metadata_location = ? WHERE id = ?`, metadata, id); err != nil {
			s.store.DeleteTableStore(ctx, store)
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		if s.store != nil {
			s.store.DeleteTableStore(ctx, store)
		}
		return nil, err
	}
	return &struct {
		TableARN     string `json:"tableARN"`
		VersionToken string `json:"versionToken"`
	}{tableARN(b.region, b.account, b.name, id), token}, nil
}

// tableRow is a table as stored.
type tableRow struct {
	Namespace, Name, ID, CreatedBy, Format, MetadataLocation, Warehouse, Token string
	Policy, Maintenance, Encryption, Store                                     string
	Created, Modified                                                          int64
}

const tableColumns = `namespace, name, id, created_by, format, metadata_location, warehouse_location, version_token, policy, maintenance, encryption, store, created, modified`

func scanTable(scan func(...any) error) (*tableRow, error) {
	var t tableRow
	err := scan(&t.Namespace, &t.Name, &t.ID, &t.CreatedBy, &t.Format, &t.MetadataLocation, &t.Warehouse, &t.Token, &t.Policy, &t.Maintenance, &t.Encryption, &t.Store, &t.Created, &t.Modified)
	return &t, err
}

func (s *Service) loadTable(ctx context.Context, b *resolved, namespace, name string) (*tableRow, error) {
	t, err := scanTable(b.db.QueryRowContext(ctx, `SELECT `+tableColumns+` FROM tables WHERE region = ? AND bucket = ? AND namespace = ? AND name = ?`,
		b.region, b.name, namespace, name).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, notFound("The table %s doesn't exist in namespace %s.", name, namespace)
	}
	return t, err
}

type getTableIn struct {
	TableBucketARN string `json:"tableBucketARN"`
	Namespace      string `json:"namespace"`
	Name           string `json:"name"`
	TableArn       string `json:"tableArn"`
}

func (g getTableIn) AuthorizationFields() map[string]any {
	arn := g.TableArn
	if arn == "" {
		_, _, bucket, _ := parseBucketARN(g.TableBucketARN)
		return map[string]any{"TableBucketName": bucket, "TableID": "*"}
	}
	return map[string]any{"ResourceArn": arn}
}

// byARN reads a table ARN into the bucket and the table's names.
func (s *Service) byARN(ctx context.Context, arn string) (*resolved, *tableRow, error) {
	a, err := parseTableARN(arn)
	if err != nil {
		return nil, nil, err
	}
	b, err := s.bucket(ctx, bucketARN(a.region, a.account, a.bucket))
	if err != nil {
		return nil, nil, err
	}
	t, err := scanTable(b.db.QueryRowContext(ctx, `SELECT `+tableColumns+` FROM tables WHERE region = ? AND bucket = ? AND id = ?`, b.region, b.name, a.id).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, notFound("The table %s doesn't exist.", arn)
	}
	return b, t, err
}

type tableARNParts struct{ region, account, bucket, id string }

func parseTableARN(arn string) (tableARNParts, error) {
	region, account, resource, err := splitARN(arn)
	if err != nil {
		return tableARNParts{}, err
	}
	m := tableARNForm.FindStringSubmatch(resource)
	if m == nil {
		return tableARNParts{}, badRequest("%q isn't a table ARN.", arn)
	}
	return tableARNParts{region, account, m[1], m[2]}, nil
}

type tableOut struct {
	Name              string   `json:"name"`
	Type              string   `json:"type"`
	TableARN          string   `json:"tableARN"`
	Namespace         []string `json:"namespace"`
	NamespaceID       string   `json:"namespaceId"`
	VersionToken      string   `json:"versionToken"`
	MetadataLocation  string   `json:"metadataLocation,omitempty"`
	WarehouseLocation string   `json:"warehouseLocation"`
	CreatedAt         string   `json:"createdAt"`
	CreatedBy         string   `json:"createdBy"`
	ModifiedAt        string   `json:"modifiedAt"`
	ModifiedBy        string   `json:"modifiedBy"`
	OwnerAccountID    string   `json:"ownerAccountId"`
	Format            string   `json:"format"`
	TableBucketID     string   `json:"tableBucketId"`
}

func (s *Service) getTable(ctx context.Context, in *getTableIn) (*tableOut, error) {
	var b *resolved
	var t *tableRow
	var err error
	if in.TableArn != "" {
		b, t, err = s.byARN(ctx, in.TableArn)
	} else {
		if b, err = s.bucket(ctx, in.TableBucketARN); err == nil {
			t, err = s.loadTable(ctx, b, in.Namespace, in.Name)
		}
	}
	if err != nil {
		return nil, err
	}
	ns, err := s.namespace(ctx, b, t.Namespace)
	if err != nil {
		return nil, err
	}
	return &tableOut{Name: t.Name, Type: "customer", TableARN: tableARN(b.region, b.account, b.name, t.ID), Namespace: []string{t.Namespace}, NamespaceID: ns.NamespaceID,
		VersionToken: t.Token, MetadataLocation: t.MetadataLocation, WarehouseLocation: t.Warehouse, CreatedAt: iso(t.Created), CreatedBy: t.CreatedBy,
		ModifiedAt: iso(t.Modified), ModifiedBy: b.account, OwnerAccountID: b.account, Format: t.Format, TableBucketID: b.id}, nil
}

type listTablesIn struct {
	bucketIn
	Namespace         string `json:"namespace"`
	Prefix            string `json:"prefix"`
	ContinuationToken string `json:"continuationToken"`
	MaxTables         string `json:"maxTables"`
}

func (s *Service) listTables(ctx context.Context, in *listTablesIn) (*struct {
	Tables            []map[string]any `json:"tables"`
	ContinuationToken string           `json:"continuationToken,omitempty"`
}, error) {
	b, err := s.bucket(ctx, in.TableBucketARN)
	if err != nil {
		return nil, err
	}
	limit, err := page(in.MaxTables, 1000, 1000)
	if err != nil {
		return nil, err
	}
	// The continuation token is the last "namespace/name" listed.
	rows, err := b.db.QueryContext(ctx, `SELECT `+tableColumns+` FROM tables WHERE region = ? AND bucket = ? AND (? = '' OR namespace = ?)
		AND substr(name, 1, ?) = ? AND namespace || '/' || name > ? ORDER BY namespace, name LIMIT ?`,
		b.region, b.name, in.Namespace, in.Namespace, len(in.Prefix), in.Prefix, in.ContinuationToken, limit+1)
	if err != nil {
		return nil, err
	}
	var tables []*tableRow
	for rows.Next() {
		t, err := scanTable(rows.Scan)
		if err != nil {
			rows.Close()
			return nil, err
		}
		tables = append(tables, t)
	}
	rows.Close()
	out := &struct {
		Tables            []map[string]any `json:"tables"`
		ContinuationToken string           `json:"continuationToken,omitempty"`
	}{Tables: []map[string]any{}}
	if len(tables) > limit {
		tables = tables[:limit]
		out.ContinuationToken = tables[limit-1].Namespace + "/" + tables[limit-1].Name
	}
	for _, t := range tables {
		ns, err := s.namespace(ctx, b, t.Namespace)
		if err != nil {
			return nil, err
		}
		out.Tables = append(out.Tables, map[string]any{"namespace": []string{t.Namespace}, "name": t.Name, "type": "customer",
			"tableARN": tableARN(b.region, b.account, b.name, t.ID), "createdAt": iso(t.Created), "modifiedAt": iso(t.Modified),
			"namespaceId": ns.NamespaceID, "tableBucketId": b.id})
	}
	return out, nil
}

type deleteTableIn struct {
	tableIn
	VersionToken string `json:"versionToken"`
}

func (s *Service) deleteTable(ctx context.Context, in *deleteTableIn) (*struct{}, error) {
	b, err := s.bucket(ctx, in.TableBucketARN)
	if err != nil {
		return nil, err
	}
	t, err := s.loadTable(ctx, b, in.Namespace, in.Name)
	if err != nil {
		return nil, err
	}
	if in.VersionToken != "" && in.VersionToken != t.Token {
		return nil, conflict("The version token doesn't match the table's current version.")
	}
	if _, err := b.db.ExecContext(ctx, `DELETE FROM tables WHERE id = ?`, t.ID); err != nil {
		return nil, err
	}
	if s.store != nil {
		s.store.DeleteTableStore(ctx, t.Store)
	}
	return nil, nil
}

type renameTableIn struct {
	tableIn
	NewNamespaceName string `json:"newNamespaceName"`
	NewName          string `json:"newName"`
	VersionToken     string `json:"versionToken"`
}

func (s *Service) renameTable(ctx context.Context, in *renameTableIn) (*struct{}, error) {
	b, err := s.bucket(ctx, in.TableBucketARN)
	if err != nil {
		return nil, err
	}
	t, err := s.loadTable(ctx, b, in.Namespace, in.Name)
	if err != nil {
		return nil, err
	}
	if in.NewNamespaceName == "" && in.NewName == "" {
		return nil, badRequest("A rename needs a new namespace, a new name or both.")
	}
	namespace, name := in.NewNamespaceName, in.NewName
	if namespace == "" {
		namespace = t.Namespace
	}
	if name == "" {
		name = t.Name
	}
	if err := checkIdentifier("table", name); err != nil {
		return nil, err
	}
	if in.VersionToken != "" && in.VersionToken != t.Token {
		return nil, conflict("The version token doesn't match the table's current version.")
	}
	if _, err := s.namespace(ctx, b, namespace); err != nil {
		return nil, err
	}
	result, err := b.db.ExecContext(ctx, `UPDATE OR IGNORE tables SET namespace = ?, name = ?, version_token = ?, modified = ? WHERE id = ?`,
		namespace, name, newVersionToken(), s.now().UnixMilli(), t.ID)
	if err != nil {
		return nil, err
	}
	if n, _ := result.RowsAffected(); n == 0 {
		return nil, conflict("The table %s already exists in namespace %s.", name, namespace)
	}
	return nil, nil
}

type metadataLocationIn struct {
	tableIn
	VersionToken     string `json:"versionToken"`
	MetadataLocation string `json:"metadataLocation"`
}

func (s *Service) updateMetadataLocation(ctx context.Context, in *metadataLocationIn) (*struct {
	Name             string   `json:"name"`
	TableARN         string   `json:"tableARN"`
	Namespace        []string `json:"namespace"`
	VersionToken     string   `json:"versionToken"`
	MetadataLocation string   `json:"metadataLocation"`
}, error) {
	b, err := s.bucket(ctx, in.TableBucketARN)
	if err != nil {
		return nil, err
	}
	t, err := s.loadTable(ctx, b, in.Namespace, in.Name)
	if err != nil {
		return nil, err
	}
	if in.VersionToken != t.Token {
		return nil, conflict("The version token doesn't match the table's current version.")
	}
	if !strings.HasPrefix(in.MetadataLocation, t.Warehouse+"/") {
		return nil, badRequest("The metadata location must be in the table's warehouse, %s.", t.Warehouse)
	}
	token := newVersionToken()
	if _, err := b.db.ExecContext(ctx, `UPDATE tables SET metadata_location = ?, version_token = ?, modified = ? WHERE id = ?`,
		in.MetadataLocation, token, s.now().UnixMilli(), t.ID); err != nil {
		return nil, err
	}
	return &struct {
		Name             string   `json:"name"`
		TableARN         string   `json:"tableARN"`
		Namespace        []string `json:"namespace"`
		VersionToken     string   `json:"versionToken"`
		MetadataLocation string   `json:"metadataLocation"`
	}{t.Name, tableARN(b.region, b.account, b.name, t.ID), []string{t.Namespace}, token, in.MetadataLocation}, nil
}

func (s *Service) getMetadataLocation(ctx context.Context, in *tableIn) (*struct {
	VersionToken      string `json:"versionToken"`
	MetadataLocation  string `json:"metadataLocation,omitempty"`
	WarehouseLocation string `json:"warehouseLocation"`
}, error) {
	b, err := s.bucket(ctx, in.TableBucketARN)
	if err != nil {
		return nil, err
	}
	t, err := s.loadTable(ctx, b, in.Namespace, in.Name)
	if err != nil {
		return nil, err
	}
	return &struct {
		VersionToken      string `json:"versionToken"`
		MetadataLocation  string `json:"metadataLocation,omitempty"`
		WarehouseLocation string `json:"warehouseLocation"`
	}{t.Token, t.MetadataLocation, t.Warehouse}, nil
}

type tablePolicyIn struct {
	tableIn
	ResourcePolicy string `json:"resourcePolicy"`
}

func (s *Service) putTablePolicy(ctx context.Context, in *tablePolicyIn) (*struct{}, error) {
	b, err := s.bucket(ctx, in.TableBucketARN)
	if err != nil {
		return nil, err
	}
	t, err := s.loadTable(ctx, b, in.Namespace, in.Name)
	if err != nil {
		return nil, err
	}
	if err := checkPolicy(in.ResourcePolicy); err != nil {
		return nil, err
	}
	_, err = b.db.ExecContext(ctx, `UPDATE tables SET policy = ? WHERE id = ?`, in.ResourcePolicy, t.ID)
	return nil, err
}

func (s *Service) getTablePolicy(ctx context.Context, in *tableIn) (*policyOut, error) {
	b, err := s.bucket(ctx, in.TableBucketARN)
	if err != nil {
		return nil, err
	}
	t, err := s.loadTable(ctx, b, in.Namespace, in.Name)
	if err != nil {
		return nil, err
	}
	if t.Policy == "" {
		return nil, notFound("The table %s has no policy.", t.Name)
	}
	return &policyOut{t.Policy}, nil
}

func (s *Service) deleteTablePolicy(ctx context.Context, in *tableIn) (*struct{}, error) {
	b, err := s.bucket(ctx, in.TableBucketARN)
	if err != nil {
		return nil, err
	}
	t, err := s.loadTable(ctx, b, in.Namespace, in.Name)
	if err != nil {
		return nil, err
	}
	_, err = b.db.ExecContext(ctx, `UPDATE tables SET policy = '' WHERE id = ?`, t.ID)
	return nil, err
}

func (s *Service) getTableEncryption(ctx context.Context, in *tableIn) (*struct {
	EncryptionConfiguration *encryption `json:"encryptionConfiguration"`
}, error) {
	b, err := s.bucket(ctx, in.TableBucketARN)
	if err != nil {
		return nil, err
	}
	t, err := s.loadTable(ctx, b, in.Namespace, in.Name)
	if err != nil {
		return nil, err
	}
	raw := t.Encryption
	if raw == "" { // a table takes its bucket's encryption
		if err := b.db.QueryRowContext(ctx, `SELECT encryption FROM table_buckets WHERE region = ? AND name = ?`, b.region, b.name).Scan(&raw); err != nil {
			return nil, err
		}
	}
	return &struct {
		EncryptionConfiguration *encryption `json:"encryptionConfiguration"`
	}{storedEncryption(raw)}, nil
}
