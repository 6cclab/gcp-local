package s3tables

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

func splitARN(arn string) (region, account, resource string, err error) {
	a, perr := awslocal.ParseARN(arn)
	if perr != nil || a.Service != "s3tables" {
		return "", "", "", badRequest("%q isn't an S3 Tables ARN.", arn)
	}
	return a.Region, a.Account, a.Resource, nil
}

// Maintenance configuration is stored as sent, and returned with AWS's
// defaults for what hasn't been set. Nothing runs maintenance.

type maintenanceValue struct {
	Status   string          `json:"status"`
	Settings json.RawMessage `json:"settings,omitempty"`
}

func defaultMaintenance(forTable bool) map[string]maintenanceValue {
	removal := maintenanceValue{"enabled", json.RawMessage(`{"icebergUnreferencedFileRemoval":{"unreferencedDays":3,"nonCurrentDays":10}}`)}
	if !forTable {
		return map[string]maintenanceValue{"icebergUnreferencedFileRemoval": removal}
	}
	return map[string]maintenanceValue{
		"icebergCompaction":              {"enabled", json.RawMessage(`{"icebergCompaction":{"targetFileSizeMB":512,"strategy":"auto"}}`)},
		"icebergSnapshotManagement":      {"enabled", json.RawMessage(`{"icebergSnapshotManagement":{"minSnapshotsToKeep":1,"maxSnapshotAgeHours":120}}`)},
		"icebergUnreferencedFileRemoval": removal,
	}
}

// mergeMaintenance is the defaults with the stored settings over them.
func mergeMaintenance(stored string, forTable bool) map[string]maintenanceValue {
	out := defaultMaintenance(forTable)
	var set map[string]maintenanceValue
	json.Unmarshal([]byte(stored), &set)
	for k, v := range set {
		out[k] = v
	}
	return out
}

func checkMaintenance(kind string, forTable bool, value *maintenanceValue) error {
	if _, ok := defaultMaintenance(forTable)[kind]; !ok {
		return badRequest("%q isn't a maintenance type for this resource.", kind)
	}
	if value == nil || value.Status != "enabled" && value.Status != "disabled" {
		return badRequest("The maintenance status must be enabled or disabled.")
	}
	return nil
}

type bucketMaintenanceIn struct {
	bucketIn
	Type  string            `json:"type"`
	Value *maintenanceValue `json:"value"`
}

func (s *Service) putBucketMaintenance(ctx context.Context, in *bucketMaintenanceIn) (*struct{}, error) {
	b, err := s.bucket(ctx, in.TableBucketARN)
	if err != nil {
		return nil, err
	}
	if err := checkMaintenance(in.Type, false, in.Value); err != nil {
		return nil, err
	}
	var stored string
	if err := b.db.QueryRowContext(ctx, `SELECT maintenance FROM table_buckets WHERE region = ? AND name = ?`, b.region, b.name).Scan(&stored); err != nil {
		return nil, err
	}
	set := map[string]maintenanceValue{}
	json.Unmarshal([]byte(stored), &set)
	set[in.Type] = *in.Value
	_, err = b.db.ExecContext(ctx, `UPDATE table_buckets SET maintenance = ? WHERE region = ? AND name = ?`, marshal(set), b.region, b.name)
	return nil, err
}

func (s *Service) getBucketMaintenance(ctx context.Context, in *bucketIn) (*struct {
	TableBucketARN string                      `json:"tableBucketARN"`
	Configuration  map[string]maintenanceValue `json:"configuration"`
}, error) {
	b, err := s.bucket(ctx, in.TableBucketARN)
	if err != nil {
		return nil, err
	}
	var stored string
	if err := b.db.QueryRowContext(ctx, `SELECT maintenance FROM table_buckets WHERE region = ? AND name = ?`, b.region, b.name).Scan(&stored); err != nil {
		return nil, err
	}
	return &struct {
		TableBucketARN string                      `json:"tableBucketARN"`
		Configuration  map[string]maintenanceValue `json:"configuration"`
	}{b.arn(), mergeMaintenance(stored, false)}, nil
}

type tableMaintenanceIn struct {
	tableIn
	Type  string            `json:"type"`
	Value *maintenanceValue `json:"value"`
}

func (s *Service) putTableMaintenance(ctx context.Context, in *tableMaintenanceIn) (*struct{}, error) {
	b, err := s.bucket(ctx, in.TableBucketARN)
	if err != nil {
		return nil, err
	}
	t, err := s.loadTable(ctx, b, in.Namespace, in.Name)
	if err != nil {
		return nil, err
	}
	if err := checkMaintenance(in.Type, true, in.Value); err != nil {
		return nil, err
	}
	set := map[string]maintenanceValue{}
	json.Unmarshal([]byte(t.Maintenance), &set)
	set[in.Type] = *in.Value
	_, err = b.db.ExecContext(ctx, `UPDATE tables SET maintenance = ? WHERE id = ?`, marshal(set), t.ID)
	return nil, err
}

func (s *Service) getTableMaintenance(ctx context.Context, in *tableIn) (*struct {
	TableARN      string                      `json:"tableARN"`
	Configuration map[string]maintenanceValue `json:"configuration"`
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
		TableARN      string                      `json:"tableARN"`
		Configuration map[string]maintenanceValue `json:"configuration"`
	}{tableARN(b.region, b.account, b.name, t.ID), mergeMaintenance(t.Maintenance, true)}, nil
}

func (s *Service) getMaintenanceJobStatus(ctx context.Context, in *tableIn) (*struct {
	TableARN string                       `json:"tableARN"`
	Status   map[string]map[string]string `json:"status"`
}, error) {
	b, err := s.bucket(ctx, in.TableBucketARN)
	if err != nil {
		return nil, err
	}
	t, err := s.loadTable(ctx, b, in.Namespace, in.Name)
	if err != nil {
		return nil, err
	}
	status := map[string]map[string]string{}
	for kind, value := range mergeMaintenance(t.Maintenance, true) {
		state := "Not_Yet_Run"
		if value.Status == "disabled" {
			state = "Disabled"
		}
		status[kind] = map[string]string{"status": state}
	}
	return &struct {
		TableARN string                       `json:"tableARN"`
		Status   map[string]map[string]string `json:"status"`
	}{tableARN(b.region, b.account, b.name, t.ID), status}, nil
}

func (s *Service) register() {
	t := s.table
	protocol.Register(t, "CreateTableBucket", s.createTableBucket)
	protocol.Register(t, "GetTableBucket", s.getTableBucket)
	protocol.Register(t, "ListTableBuckets", s.listTableBuckets)
	protocol.Register(t, "DeleteTableBucket", s.deleteTableBucket)
	protocol.Register(t, "PutTableBucketPolicy", s.putBucketPolicy)
	protocol.Register(t, "GetTableBucketPolicy", s.getBucketPolicy)
	protocol.Register(t, "DeleteTableBucketPolicy", s.deleteBucketPolicy)
	protocol.Register(t, "PutTableBucketEncryption", s.putBucketEncryption)
	protocol.Register(t, "GetTableBucketEncryption", s.getBucketEncryption)
	protocol.Register(t, "DeleteTableBucketEncryption", s.deleteBucketEncryption)
	protocol.Register(t, "PutTableBucketMaintenanceConfiguration", s.putBucketMaintenance)
	protocol.Register(t, "GetTableBucketMaintenanceConfiguration", s.getBucketMaintenance)
	protocol.Register(t, "CreateNamespace", s.createNamespace)
	protocol.Register(t, "GetNamespace", s.getNamespace)
	protocol.Register(t, "ListNamespaces", s.listNamespaces)
	protocol.Register(t, "DeleteNamespace", s.deleteNamespace)
	protocol.Register(t, "CreateTable", s.createTable)
	protocol.Register(t, "GetTable", s.getTable)
	protocol.Register(t, "ListTables", s.listTables)
	protocol.Register(t, "DeleteTable", s.deleteTable)
	protocol.Register(t, "RenameTable", s.renameTable)
	protocol.Register(t, "UpdateTableMetadataLocation", s.updateMetadataLocation)
	protocol.Register(t, "GetTableMetadataLocation", s.getMetadataLocation)
	protocol.Register(t, "PutTablePolicy", s.putTablePolicy)
	protocol.Register(t, "GetTablePolicy", s.getTablePolicy)
	protocol.Register(t, "DeleteTablePolicy", s.deleteTablePolicy)
	protocol.Register(t, "GetTableEncryption", s.getTableEncryption)
	protocol.Register(t, "PutTableMaintenanceConfiguration", s.putTableMaintenance)
	protocol.Register(t, "GetTableMaintenanceConfiguration", s.getTableMaintenance)
	protocol.Register(t, "GetTableMaintenanceJobStatus", s.getMaintenanceJobStatus)
	protocol.Register(t, "TagResource", s.tagResource)
	protocol.Register(t, "UntagResource", s.untagResource)
	protocol.Register(t, "ListTagsForResource", s.listTags)
}

// Handler serves the REST API. Path labels, query parameters and the JSON
// body are merged into one document, which the operation's input reads.
func (s *Service) Handler() http.Handler {
	mux := http.NewServeMux()
	bucket := "/buckets/{tableBucketARN}"
	table := "/tables/{tableBucketARN}/{namespace}/{name}"
	for _, route := range []struct{ pattern, operation string }{
		{"PUT /buckets", "CreateTableBucket"},
		{"GET /buckets", "ListTableBuckets"},
		{"GET " + bucket, "GetTableBucket"},
		{"DELETE " + bucket, "DeleteTableBucket"},
		{"PUT " + bucket + "/policy", "PutTableBucketPolicy"},
		{"GET " + bucket + "/policy", "GetTableBucketPolicy"},
		{"DELETE " + bucket + "/policy", "DeleteTableBucketPolicy"},
		{"PUT " + bucket + "/encryption", "PutTableBucketEncryption"},
		{"GET " + bucket + "/encryption", "GetTableBucketEncryption"},
		{"DELETE " + bucket + "/encryption", "DeleteTableBucketEncryption"},
		{"PUT " + bucket + "/maintenance/{type}", "PutTableBucketMaintenanceConfiguration"},
		{"GET " + bucket + "/maintenance", "GetTableBucketMaintenanceConfiguration"},
		{"PUT /namespaces/{tableBucketARN}", "CreateNamespace"},
		{"GET /namespaces/{tableBucketARN}", "ListNamespaces"},
		{"GET /namespaces/{tableBucketARN}/{namespace}", "GetNamespace"},
		{"DELETE /namespaces/{tableBucketARN}/{namespace}", "DeleteNamespace"},
		{"PUT /tables/{tableBucketARN}/{namespace}", "CreateTable"},
		{"GET /tables/{tableBucketARN}", "ListTables"},
		{"GET /get-table", "GetTable"},
		{"DELETE " + table, "DeleteTable"},
		{"PUT " + table + "/rename", "RenameTable"},
		{"PUT " + table + "/metadata-location", "UpdateTableMetadataLocation"},
		{"GET " + table + "/metadata-location", "GetTableMetadataLocation"},
		{"PUT " + table + "/policy", "PutTablePolicy"},
		{"GET " + table + "/policy", "GetTablePolicy"},
		{"DELETE " + table + "/policy", "DeleteTablePolicy"},
		{"GET " + table + "/encryption", "GetTableEncryption"},
		{"PUT " + table + "/maintenance/{type}", "PutTableMaintenanceConfiguration"},
		{"GET " + table + "/maintenance", "GetTableMaintenanceConfiguration"},
		{"GET " + table + "/maintenance-job-status", "GetTableMaintenanceJobStatus"},
		{"POST /tag/{resourceArn}", "TagResource"},
		{"DELETE /tag/{resourceArn}", "UntagResource"},
		{"GET /tag/{resourceArn}", "ListTagsForResource"},
	} {
		operation := route.operation
		mux.HandleFunc(route.pattern, func(w http.ResponseWriter, r *http.Request) {
			fail := func(err error) { protocol.WriteJSONError(w, "application/json", protocol.AsError(err)) }
			fields := map[string]any{}
			if r.ContentLength != 0 {
				if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&fields); err != nil {
					fail(badRequest("The request body isn't valid JSON: %v", err))
					return
				}
				if fields == nil {
					fields = map[string]any{}
				}
			}
			for key, values := range r.URL.Query() {
				if key == "tagKeys" {
					fields[key] = values
				} else {
					fields[key] = values[0]
				}
			}
			for _, label := range []string{"tableBucketARN", "namespace", "name", "type", "resourceArn"} {
				if v := r.PathValue(label); v != "" {
					fields[label] = v
				}
			}
			body, err := json.Marshal(fields)
			if err != nil {
				fail(err)
				return
			}
			out, err := s.table.CallJSON(r.Context(), operation, body)
			if err != nil {
				fail(err)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-Amzn-RequestId", protocol.RequestID())
			if strings.TrimSpace(string(out)) == "null" {
				out = []byte("{}")
			}
			w.Write(out)
		})
	}
	return mux
}
