package firestore

// The Firestore Admin API for databases, indexes and fields.

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"regexp"
	"strconv"
	"strings"
	"time"

	"cloud.google.com/go/firestore/apiv1/admin/adminpb"
	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

// adminServer implements the Admin API for its Service.
type adminServer struct {
	adminpb.UnimplementedFirestoreAdminServer
	s *Service
}

var (
	databaseIDPattern = regexp.MustCompile(`^[a-z][a-z0-9-]{2,61}[a-z0-9]$`)
	locationIDPattern = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)
)

func validDatabaseID(id string) bool { return id == "(default)" || databaseIDPattern.MatchString(id) }

// databaseID is the last part of a database's name.
func databaseID(name string) string { return name[strings.LastIndex(name, "/")+1:] }

// parseDatabase checks projects/P/databases/D and returns P.
func parseDatabase(name string) (string, error) {
	p := strings.Split(name, "/")
	if len(p) != 4 || p[0] != "projects" || p[2] != "databases" {
		return "", status.Errorf(codes.InvalidArgument, "Invalid database name %q: use projects/PROJECT_ID/databases/DATABASE_ID.", name)
	}
	if err := gcplocal.ValidateProjectID(p[1]); err != nil {
		return "", status.Errorf(codes.InvalidArgument, "Invalid project ID in %q.", name)
	}
	if !validDatabaseID(p[3]) {
		return "", status.Errorf(codes.InvalidArgument, "Invalid database ID %q: use (default), or 4 to 63 lowercase letters, digits and hyphens, starting with a letter and not ending with a hyphen.", p[3])
	}
	return p[1], nil
}

// parseCollectionGroup checks projects/P/databases/D/collectionGroups/C and
// returns the database name.
func parseCollectionGroup(name string) (string, error) {
	p := strings.Split(name, "/")
	if len(p) != 6 || p[4] != "collectionGroups" || p[5] == "" {
		return "", status.Errorf(codes.InvalidArgument, "Invalid collection group %q: use projects/PROJECT_ID/databases/DATABASE_ID/collectionGroups/COLLECTION_ID.", name)
	}
	db := strings.Join(p[:4], "/")
	_, err := parseDatabase(db)
	return db, err
}

func randomHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func randomUUID() string {
	h := randomHex(16)
	return h[0:8] + "-" + h[8:12] + "-4" + h[13:16] + "-a" + h[17:20] + "-" + h[20:]
}

// ---- Storage ----

// load reads a stored resource into m; ok is false when there's none.
func load(db *sql.DB, table, name string, m proto.Message) (bool, error) {
	var spec string
	err := db.QueryRow(`SELECT spec FROM `+table+` WHERE name = ?`, name).Scan(&spec)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, protojson.Unmarshal([]byte(spec), m)
}

type resourceWriter interface {
	Exec(string, ...any) (sql.Result, error)
}

func save(db resourceWriter, table, name string, m proto.Message) error {
	data, err := protojson.Marshal(m)
	if err != nil {
		return err
	}
	_, err = db.Exec(`INSERT INTO `+table+` (name, spec) VALUES (?, ?) ON CONFLICT (name) DO UPDATE SET spec = excluded.spec`, name, string(data))
	return err
}

// list reads the stored resources whose names start with prefix, in name order.
func list[T proto.Message](db *sql.DB, table, prefix string, newT func() T) ([]T, error) {
	rows, err := db.Query(`SELECT spec FROM `+table+` WHERE substr(name, 1, length(?)) = ? ORDER BY name`, prefix, prefix)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []T
	for rows.Next() {
		var spec string
		if err := rows.Scan(&spec); err != nil {
			return nil, err
		}
		m := newT()
		if err := protojson.Unmarshal([]byte(spec), m); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// doneOp records a finished operation under a database.
func (a *adminServer) doneOp(db *sql.DB, database string, md, res proto.Message) (*longrunningpb.Operation, error) {
	op := &longrunningpb.Operation{Name: database + "/operations/" + randomHex(12)}
	if md != nil {
		mda, err := anypb.New(md)
		if err != nil {
			return nil, err
		}
		op.Metadata = mda
	}
	if err := a.s.SaveLocked(db, op); err != nil {
		return nil, err
	}
	return op, a.s.FinishLocked(db, op, res, nil)
}

// ---- Databases ----

func (a *adminServer) CreateDatabase(_ context.Context, r *adminpb.CreateDatabaseRequest) (*longrunningpb.Operation, error) {
	name := r.GetParent() + "/databases/" + r.GetDatabaseId()
	project, err := parseDatabase(name)
	if err != nil {
		return nil, err
	}
	in := r.GetDatabase()
	if !locationIDPattern.MatchString(in.GetLocationId()) {
		return nil, status.Error(codes.InvalidArgument, "The database needs a location_id, such as eur3 or europe-west1.")
	}
	a.s.tickMu.Lock()
	defer a.s.tickMu.Unlock()
	a.s.mu.Lock()
	defer a.s.mu.Unlock()
	db, err := a.s.db(project)
	if err != nil {
		return nil, err
	}
	if found, err := load(db, "fs_databases", name, &adminpb.Database{}); err != nil {
		return nil, err
	} else if found {
		return nil, status.Errorf(codes.AlreadyExists, "Database %s already exists.", r.GetDatabaseId())
	}
	if err := checkPendingRestore(db, name); err != nil {
		return nil, err
	}
	d := a.newDatabase(name, in)
	if err := a.putDatabase(db, d); err != nil {
		return nil, err
	}
	if d.GetType() != adminpb.Database_DATASTORE_MODE {
		a.s.seen[d.Name] = true
	}
	return a.doneOp(db, name, &adminpb.CreateDatabaseMetadata{}, d)
}

func (a *adminServer) newDatabase(name string, in *adminpb.Database) *adminpb.Database {
	d := proto.Clone(in).(*adminpb.Database)
	now := timestamppb.New(a.s.opts.Now())
	d.Name, d.Uid, d.CreateTime, d.UpdateTime, d.EarliestVersionTime = name, randomUUID(), now, now, now
	if d.Type == adminpb.Database_DATABASE_TYPE_UNSPECIFIED {
		d.Type = adminpb.Database_FIRESTORE_NATIVE
	}
	if d.ConcurrencyMode == adminpb.Database_CONCURRENCY_MODE_UNSPECIFIED {
		d.ConcurrencyMode = adminpb.Database_PESSIMISTIC
	}
	if d.AppEngineIntegrationMode == adminpb.Database_APP_ENGINE_INTEGRATION_MODE_UNSPECIFIED {
		d.AppEngineIntegrationMode = adminpb.Database_DISABLED
	}
	if d.PointInTimeRecoveryEnablement == adminpb.Database_POINT_IN_TIME_RECOVERY_ENABLEMENT_UNSPECIFIED {
		d.PointInTimeRecoveryEnablement = adminpb.Database_POINT_IN_TIME_RECOVERY_DISABLED
	}
	if d.DeleteProtectionState == adminpb.Database_DELETE_PROTECTION_STATE_UNSPECIFIED {
		d.DeleteProtectionState = adminpb.Database_DELETE_PROTECTION_DISABLED
	}
	if d.DatabaseEdition == adminpb.Database_DATABASE_EDITION_UNSPECIFIED {
		d.DatabaseEdition = adminpb.Database_STANDARD
	}
	d.VersionRetentionPeriod = durationpb.New(retention(d))
	d.Etag = etag(d)
	return d
}

func (a *adminServer) putDatabase(db resourceWriter, d *adminpb.Database) error {
	if err := save(db, "fs_databases", d.Name, d); err != nil {
		return err
	}
	if d.GetType() == adminpb.Database_DATASTORE_MODE {
		return nil
	}
	if _, err := db.Exec(`INSERT OR IGNORE INTO fs_seen (database) VALUES (?)`, d.Name); err != nil {
		return err
	}
	return nil
}

// retention is how long Firestore keeps versions: 7 days with point-in-time
// recovery, an hour without.
func retention(d *adminpb.Database) time.Duration {
	if d.PointInTimeRecoveryEnablement == adminpb.Database_POINT_IN_TIME_RECOVERY_ENABLED {
		return 7 * 24 * time.Hour
	}
	return time.Hour
}

func etag(m proto.Message) string {
	data, _ := proto.MarshalOptions{Deterministic: true}.Marshal(m)
	sum := uint64(14695981039346656037)
	for _, b := range data {
		sum = (sum ^ uint64(b)) * 1099511628211
	}
	return strconv.FormatUint(sum, 36)
}

func (a *adminServer) loadDatabase(name string) (*sql.DB, *adminpb.Database, error) {
	project, err := parseDatabase(name)
	if err != nil {
		return nil, nil, err
	}
	db, err := a.s.db(project)
	if err != nil {
		return nil, nil, err
	}
	d := &adminpb.Database{}
	found, err := load(db, "fs_databases", name, d)
	if err != nil {
		return nil, nil, err
	}
	if !found {
		return db, nil, status.Errorf(codes.NotFound, "Database %s doesn't exist.", databaseID(name))
	}
	return db, d, nil
}

func (a *adminServer) GetDatabase(_ context.Context, r *adminpb.GetDatabaseRequest) (*adminpb.Database, error) {
	a.s.mu.Lock()
	defer a.s.mu.Unlock()
	_, d, err := a.loadDatabase(r.GetName())
	return d, err
}

func (a *adminServer) ListDatabases(_ context.Context, r *adminpb.ListDatabasesRequest) (*adminpb.ListDatabasesResponse, error) {
	project := strings.TrimPrefix(r.GetParent(), "projects/")
	if gcplocal.ValidateProjectID(project) != nil || strings.Contains(project, "/") {
		return nil, status.Errorf(codes.InvalidArgument, "Invalid parent %q: use projects/PROJECT_ID.", r.GetParent())
	}
	a.s.mu.Lock()
	defer a.s.mu.Unlock()
	db, err := a.s.db(project)
	if err != nil {
		return nil, err
	}
	dbs, err := list(db, "fs_databases", r.GetParent()+"/databases/", func() *adminpb.Database { return &adminpb.Database{} })
	return &adminpb.ListDatabasesResponse{Databases: dbs}, err
}

func (a *adminServer) UpdateDatabase(_ context.Context, r *adminpb.UpdateDatabaseRequest) (*longrunningpb.Operation, error) {
	a.s.mu.Lock()
	defer a.s.mu.Unlock()
	db, d, err := a.loadDatabase(r.GetDatabase().GetName())
	if err != nil {
		return nil, err
	}
	in := r.GetDatabase()
	paths := r.GetUpdateMask().GetPaths()
	if len(paths) == 0 {
		paths = []string{"delete_protection_state", "point_in_time_recovery_enablement", "app_engine_integration_mode", "concurrency_mode", "tags"}
	}
	for _, p := range paths {
		switch p {
		case "delete_protection_state", "deleteProtectionState":
			d.DeleteProtectionState = in.DeleteProtectionState
		case "point_in_time_recovery_enablement", "pointInTimeRecoveryEnablement":
			d.PointInTimeRecoveryEnablement = in.PointInTimeRecoveryEnablement
		case "app_engine_integration_mode", "appEngineIntegrationMode":
			d.AppEngineIntegrationMode = in.AppEngineIntegrationMode
		case "concurrency_mode", "concurrencyMode":
			d.ConcurrencyMode = in.ConcurrencyMode
		case "tags":
			d.Tags = in.Tags
		default:
			return nil, status.Errorf(codes.InvalidArgument, "Database field %q can't be updated.", p)
		}
	}
	d.VersionRetentionPeriod = durationpb.New(retention(d))
	d.UpdateTime = timestamppb.New(a.s.opts.Now())
	d.Etag = ""
	d.Etag = etag(d)
	if err := save(db, "fs_databases", d.Name, d); err != nil {
		return nil, err
	}
	return a.doneOp(db, d.Name, &adminpb.UpdateDatabaseMetadata{}, d)
}

func (a *adminServer) DeleteDatabase(_ context.Context, r *adminpb.DeleteDatabaseRequest) (*longrunningpb.Operation, error) {
	a.s.tickMu.Lock()
	defer a.s.tickMu.Unlock()
	a.s.mu.Lock()
	db, d, err := a.loadDatabase(r.GetName())
	if err != nil {
		a.s.mu.Unlock()
		return nil, err
	}
	if r.GetEtag() != "" && r.GetEtag() != d.Etag {
		a.s.mu.Unlock()
		return nil, status.Errorf(codes.Aborted, "Database %s has changed since you read it.", databaseID(d.Name))
	}
	if d.DeleteProtectionState == adminpb.Database_DELETE_PROTECTION_ENABLED {
		a.s.mu.Unlock()
		return nil, status.Errorf(codes.FailedPrecondition, "Database %s has delete protection on. Turn it off first.", databaseID(d.Name))
	}
	if d.GetType() == adminpb.Database_DATASTORE_MODE {
		backend := a.s.datastoreSnapshots
		if backend != nil {
			a.s.mu.Unlock()
			err := backend.DeleteSnapshotDatabase(a.s.ctx, d.Name)
			a.s.mu.Lock()
			if err != nil {
				a.s.mu.Unlock()
				return nil, err
			}
		}
	}
	for _, table := range []string{"fs_indexes", "fs_fields", "fs_schedules"} {
		db.Exec(`DELETE FROM `+table+` WHERE name LIKE ?`, d.Name+"/%")
	}
	db.Exec(`DELETE FROM fs_databases WHERE name = ?`, d.Name)
	db.Exec(`DELETE FROM fs_seen WHERE database = ?`, d.Name)
	delete(a.s.seen, d.Name)
	d.DeleteTime = timestamppb.New(a.s.opts.Now())
	op, err := a.doneOp(db, d.Name, &adminpb.DeleteDatabaseMetadata{}, d)
	a.s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	a.s.forget(d.Name) // the emulator's data and the saved exports
	return op, nil
}

// ---- Indexes ----

func (a *adminServer) CreateIndex(_ context.Context, r *adminpb.CreateIndexRequest) (*longrunningpb.Operation, error) {
	database, err := parseCollectionGroup(r.GetParent())
	if err != nil {
		return nil, err
	}
	if len(r.GetIndex().GetFields()) == 0 {
		return nil, status.Error(codes.InvalidArgument, "The index needs at least one field.")
	}
	idx := proto.Clone(r.GetIndex()).(*adminpb.Index)
	for _, f := range idx.Fields {
		if f.GetFieldPath() == "" || f.ValueMode == nil {
			return nil, status.Error(codes.InvalidArgument, "Each index field needs a field_path and an order, array_config or vector_config.")
		}
	}
	if idx.QueryScope == adminpb.Index_QUERY_SCOPE_UNSPECIFIED {
		idx.QueryScope = adminpb.Index_COLLECTION
	}
	if idx.Density == adminpb.Index_DENSITY_UNSPECIFIED {
		idx.Density = adminpb.Index_SPARSE_ALL
	}
	// Firestore ends every index on the document name, in the last field's
	// direction.
	if last := idx.Fields[len(idx.Fields)-1]; last.FieldPath != "__name__" {
		order := adminpb.Index_IndexField_ASCENDING
		if last.GetOrder() == adminpb.Index_IndexField_DESCENDING {
			order = adminpb.Index_IndexField_DESCENDING
		}
		idx.Fields = append(idx.Fields, &adminpb.Index_IndexField{FieldPath: "__name__", ValueMode: &adminpb.Index_IndexField_Order_{Order: order}})
	}
	idx.State = adminpb.Index_CREATING

	a.s.mu.Lock()
	defer a.s.mu.Unlock()
	db, err := a.s.db(strings.Split(database, "/")[1])
	if err != nil {
		return nil, err
	}
	existing, err := list(db, "fs_indexes", r.GetParent()+"/indexes/", func() *adminpb.Index { return &adminpb.Index{} })
	if err != nil {
		return nil, err
	}
	for _, e := range existing {
		other := proto.Clone(e).(*adminpb.Index)
		other.Name, other.State = "", idx.State
		if proto.Equal(other, idx) {
			return nil, status.Error(codes.AlreadyExists, "This index already exists.")
		}
	}
	idx.Name = r.GetParent() + "/indexes/" + "CICAg" + strings.ToUpper(randomHex(4)) + "Kg"
	if err := save(db, "fs_indexes", idx.Name, idx); err != nil {
		return nil, err
	}
	return a.startOp(db, database, &adminpb.IndexOperationMetadata{
		Index: idx.Name, State: adminpb.OperationState_PROCESSING, StartTime: timestamppb.New(a.s.opts.Now()),
	})
}

// indexDB checks projects/P/databases/D/collectionGroups/C/indexes/I.
func (a *adminServer) indexDB(name string) (*sql.DB, error) {
	p := strings.Split(name, "/")
	if len(p) != 8 || p[6] != "indexes" {
		return nil, status.Errorf(codes.InvalidArgument, "Invalid index name %q.", name)
	}
	if _, err := parseCollectionGroup(strings.Join(p[:6], "/")); err != nil {
		return nil, err
	}
	return a.s.db(p[1])
}

func (a *adminServer) GetIndex(_ context.Context, r *adminpb.GetIndexRequest) (*adminpb.Index, error) {
	a.s.mu.Lock()
	defer a.s.mu.Unlock()
	db, err := a.indexDB(r.GetName())
	if err != nil {
		return nil, err
	}
	idx := &adminpb.Index{}
	if found, err := load(db, "fs_indexes", r.GetName(), idx); err != nil || !found {
		if err == nil {
			err = status.Errorf(codes.NotFound, "Index %s doesn't exist.", r.GetName())
		}
		return nil, err
	}
	return idx, nil
}

func (a *adminServer) ListIndexes(_ context.Context, r *adminpb.ListIndexesRequest) (*adminpb.ListIndexesResponse, error) {
	database, err := parseCollectionGroup(r.GetParent())
	if err != nil {
		return nil, err
	}
	a.s.mu.Lock()
	defer a.s.mu.Unlock()
	db, err := a.s.db(strings.Split(database, "/")[1])
	if err != nil {
		return nil, err
	}
	prefix := r.GetParent() + "/indexes/"
	if strings.HasSuffix(r.GetParent(), "/collectionGroups/-") {
		prefix = database + "/collectionGroups/"
	}
	idx, err := list(db, "fs_indexes", prefix, func() *adminpb.Index { return &adminpb.Index{} })
	return &adminpb.ListIndexesResponse{Indexes: idx}, err
}

func (a *adminServer) DeleteIndex(_ context.Context, r *adminpb.DeleteIndexRequest) (*emptypb.Empty, error) {
	a.s.mu.Lock()
	defer a.s.mu.Unlock()
	db, err := a.indexDB(r.GetName())
	if err != nil {
		return nil, err
	}
	res, err := db.Exec(`DELETE FROM fs_indexes WHERE name = ?`, r.GetName())
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, status.Errorf(codes.NotFound, "Index %s doesn't exist.", r.GetName())
	}
	return &emptypb.Empty{}, nil
}

// ---- Fields ----

// fieldDB checks projects/P/databases/D/collectionGroups/C/fields/F.
func (a *adminServer) fieldDB(name string) (*sql.DB, string, error) {
	p := strings.Split(name, "/")
	if len(p) != 8 || p[6] != "fields" || p[7] == "" {
		return nil, "", status.Errorf(codes.InvalidArgument, "Invalid field name %q.", name)
	}
	if _, err := parseCollectionGroup(strings.Join(p[:6], "/")); err != nil {
		return nil, "", err
	}
	db, err := a.s.db(p[1])
	return db, strings.Join(p[:4], "/"), err
}

// defaultField is a field with no settings of its own: it uses the
// database's single-field indexes and has no TTL.
func defaultField(name string) *adminpb.Field {
	p := strings.Split(name, "/")
	group := strings.Join(p[:6], "/")
	scope := func(order adminpb.Index_IndexField_Order) *adminpb.Index {
		return &adminpb.Index{QueryScope: adminpb.Index_COLLECTION, State: adminpb.Index_READY,
			Fields: []*adminpb.Index_IndexField{{FieldPath: "*", ValueMode: &adminpb.Index_IndexField_Order_{Order: order}}}}
	}
	contains := &adminpb.Index{QueryScope: adminpb.Index_COLLECTION, State: adminpb.Index_READY,
		Fields: []*adminpb.Index_IndexField{{FieldPath: "*", ValueMode: &adminpb.Index_IndexField_ArrayConfig_{ArrayConfig: adminpb.Index_IndexField_CONTAINS}}}}
	return &adminpb.Field{Name: name, IndexConfig: &adminpb.Field_IndexConfig{
		Indexes:            []*adminpb.Index{scope(adminpb.Index_IndexField_ASCENDING), scope(adminpb.Index_IndexField_DESCENDING), contains},
		UsesAncestorConfig: true,
		AncestorField:      strings.Replace(group, "/collectionGroups/"+p[5], "/collectionGroups/__default__", 1) + "/fields/*",
	}}
}

func (a *adminServer) GetField(_ context.Context, r *adminpb.GetFieldRequest) (*adminpb.Field, error) {
	a.s.mu.Lock()
	defer a.s.mu.Unlock()
	db, _, err := a.fieldDB(r.GetName())
	if err != nil {
		return nil, err
	}
	f := &adminpb.Field{}
	found, err := load(db, "fs_fields", r.GetName(), f)
	if err != nil {
		return nil, err
	}
	if !found {
		return defaultField(r.GetName()), nil
	}
	return f, nil
}

func (a *adminServer) UpdateField(_ context.Context, r *adminpb.UpdateFieldRequest) (*longrunningpb.Operation, error) {
	in := r.GetField()
	a.s.mu.Lock()
	defer a.s.mu.Unlock()
	db, database, err := a.fieldDB(in.GetName())
	if err != nil {
		return nil, err
	}
	f := defaultField(in.GetName())
	if _, err := load(db, "fs_fields", in.GetName(), f); err != nil {
		return nil, err
	}
	paths := r.GetUpdateMask().GetPaths()
	if len(paths) == 0 {
		paths = []string{"index_config", "ttl_config"}
	}
	for _, p := range paths {
		switch p {
		case "index_config", "indexConfig":
			if in.GetIndexConfig() == nil || in.GetIndexConfig().GetUsesAncestorConfig() {
				f.IndexConfig = defaultField(in.GetName()).IndexConfig
			} else {
				f.IndexConfig = proto.Clone(in.GetIndexConfig()).(*adminpb.Field_IndexConfig)
				for _, idx := range f.IndexConfig.Indexes {
					idx.State = adminpb.Index_READY
				}
			}
		case "ttl_config", "ttlConfig":
			f.TtlConfig = nil
			if in.GetTtlConfig() != nil {
				f.TtlConfig = &adminpb.Field_TtlConfig{State: adminpb.Field_TtlConfig_ACTIVE}
			}
		default:
			return nil, status.Errorf(codes.InvalidArgument, "Field setting %q can't be updated.", p)
		}
	}
	if proto.Equal(f, defaultField(in.GetName())) {
		db.Exec(`DELETE FROM fs_fields WHERE name = ?`, in.GetName())
	} else if err := save(db, "fs_fields", in.GetName(), f); err != nil {
		return nil, err
	}
	return a.doneOp(db, database, &adminpb.FieldOperationMetadata{Field: in.GetName(), State: adminpb.OperationState_SUCCESSFUL}, f)
}

func (a *adminServer) ListFields(_ context.Context, r *adminpb.ListFieldsRequest) (*adminpb.ListFieldsResponse, error) {
	database, err := parseCollectionGroup(r.GetParent())
	if err != nil {
		return nil, err
	}
	a.s.mu.Lock()
	defer a.s.mu.Unlock()
	db, err := a.s.db(strings.Split(database, "/")[1])
	if err != nil {
		return nil, err
	}
	fields, err := list(db, "fs_fields", r.GetParent()+"/fields/", func() *adminpb.Field { return &adminpb.Field{} })
	return &adminpb.ListFieldsResponse{Fields: fields}, err
}
