package bigquery

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"

	cp "cloud.google.com/go/bigquery/connection/apiv1/connectionpb"
	tp "cloud.google.com/go/bigquery/datatransfer/apiv1/datatransferpb"
	rp "cloud.google.com/go/bigquery/reservation/apiv1/reservationpb"
	annotations "google.golang.org/genproto/googleapis/api/annotations"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/rest"
)

const adminMigration = `
CREATE TABLE bigquery_admin_resources (
 name TEXT PRIMARY KEY,
 payload BLOB NOT NULL
);
CREATE TABLE bigquery_connection_credentials (
 name TEXT PRIMARY KEY,
 ciphertext BLOB NOT NULL
);
CREATE TABLE bigquery_transfer_owners (
 name TEXT PRIMARY KEY,
 principal TEXT NOT NULL
);
`

type adminStore struct {
	s  *Service
	mu sync.Mutex
}

type adminResource interface {
	proto.Message
	GetName() string
}

func (a *adminStore) register() (*rest.Handler, error) {
	h := &rest.Handler{}
	connection := &connections{adminStore: a}
	reservation := &reservations{adminStore: a}
	transfer := &transfers{adminStore: a}
	cp.RegisterConnectionServiceServer(a.s.grpc, connection)
	rp.RegisterReservationServiceServer(a.s.grpc, reservation)
	tp.RegisterDataTransferServiceServer(a.s.grpc, transfer)
	for _, api := range []struct {
		descriptor protoreflect.ServiceDescriptor
		impl       any
		exclude    []string
	}{
		{cp.File_google_cloud_bigquery_connection_v1_connection_proto.Services().ByName("ConnectionService"), connection, nil},
		{rp.File_google_cloud_bigquery_reservation_v1_reservation_proto.Services().ByName("ReservationService"), reservation, []string{"FailoverReservation", "GetBiReservation", "UpdateBiReservation", "CreateReservationGroup", "GetReservationGroup", "DeleteReservationGroup", "ListReservationGroups", "UpdateReservationGroup"}},
		{tp.File_google_cloud_bigquery_datatransfer_v1_datatransfer_proto.Services().ByName("DataTransferService"), transfer, []string{"EnrollDataSources", "UnenrollDataSources"}},
	} {
		skip := map[string]bool{}
		for _, name := range api.exclude {
			skip[name] = true
		}
		methods := api.descriptor.Methods()
		for i := 0; i < methods.Len(); i++ {
			method := methods.Get(i)
			if skip[string(method.Name())] {
				continue
			}
			opts, _ := method.Options().(*descriptorpb.MethodOptions)
			if rule, _ := proto.GetExtension(opts, annotations.E_Http).(*annotations.HttpRule); rule != nil {
				if err := h.AddRule(method, rule, api.impl); err != nil {
					return nil, err
				}
			}
		}
	}
	return h, nil
}

func isAdminREST(r *http.Request) bool { return strings.HasPrefix(r.URL.Path, "/v1/projects/") }

var resourceID = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_-]{0,127}$`)
var locationID = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9-]{0,62}$`)

func locationParent(parent string) (string, error) {
	p := strings.Split(parent, "/")
	if len(p) != 4 || p[0] != "projects" || p[2] != "locations" || gcplocal.ValidateProjectID(p[1]) != nil || !locationID.MatchString(p[3]) {
		return "", status.Error(codes.InvalidArgument, "Expected projects/{project}/locations/{location}.")
	}
	return "projects/" + p[1] + "/locations/" + strings.ToLower(p[3]), nil
}

func (a *adminStore) db(name string) (*sql.DB, error) {
	p := strings.Split(name, "/")
	if len(p) < 2 || p[0] != "projects" || gcplocal.ValidateProjectID(p[1]) != nil {
		return nil, status.Error(codes.InvalidArgument, "Invalid project resource name.")
	}
	return a.s.projectDB(p[1])
}

func canonicalName(name string) string {
	p := strings.Split(name, "/")
	if len(p) > 3 && p[2] == "locations" {
		p[3] = strings.ToLower(p[3])
	}
	return strings.Join(p, "/")
}

func (a *adminStore) create(ctx context.Context, msg adminResource) error {
	db, err := a.db(msg.GetName())
	if err != nil {
		return err
	}
	raw, err := proto.Marshal(msg)
	if err != nil {
		return err
	}
	result, err := db.ExecContext(ctx, `INSERT OR IGNORE INTO bigquery_admin_resources VALUES (?,?)`, canonicalName(msg.GetName()), raw)
	if err != nil {
		return err
	}
	if n, _ := result.RowsAffected(); n == 0 {
		return status.Errorf(codes.AlreadyExists, "Resource already exists: %s", msg.GetName())
	}
	return nil
}

func (a *adminStore) get(ctx context.Context, name string, out proto.Message) error {
	db, err := a.db(name)
	if err != nil {
		return err
	}
	var raw []byte
	err = db.QueryRowContext(ctx, `SELECT payload FROM bigquery_admin_resources WHERE name=?`, canonicalName(name)).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return status.Errorf(codes.NotFound, "Resource not found: %s", name)
	}
	if err != nil {
		return err
	}
	return proto.Unmarshal(raw, out)
}

func (a *adminStore) save(ctx context.Context, msg adminResource) error {
	db, err := a.db(msg.GetName())
	if err != nil {
		return err
	}
	raw, err := proto.Marshal(msg)
	if err != nil {
		return err
	}
	res, err := db.ExecContext(ctx, `UPDATE bigquery_admin_resources SET payload=? WHERE name=?`, raw, canonicalName(msg.GetName()))
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return status.Errorf(codes.NotFound, "Resource not found: %s", msg.GetName())
	}
	return nil
}

func (a *adminStore) remove(ctx context.Context, name string, descendants bool) error {
	db, err := a.db(name)
	if err != nil {
		return err
	}
	name = canonicalName(name)
	var res sql.Result
	if descendants {
		prefix := name + "/"
		res, err = db.ExecContext(ctx, `DELETE FROM bigquery_admin_resources WHERE name=? OR substr(name,1,length(?))=?`, name, prefix, prefix)
	} else {
		res, err = db.ExecContext(ctx, `DELETE FROM bigquery_admin_resources WHERE name=?`, name)
	}
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return status.Errorf(codes.NotFound, "Resource not found: %s", name)
	}
	return nil
}

func listAdmin[T adminResource](ctx context.Context, a *adminStore, prefix string, direct bool, newMessage func() T) ([]T, error) {
	db, err := a.db(prefix)
	if err != nil {
		return nil, err
	}
	prefix = canonicalName(prefix)
	rows, err := db.QueryContext(ctx, `SELECT name,payload FROM bigquery_admin_resources WHERE substr(name,1,length(?))=? ORDER BY name`, prefix, prefix)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []T
	for rows.Next() {
		var key string
		var raw []byte
		if err := rows.Scan(&key, &raw); err != nil {
			return nil, err
		}
		if direct && strings.Contains(strings.TrimPrefix(key, prefix), "/") {
			continue
		}
		item := newMessage()
		if err := proto.Unmarshal(raw, item); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func adminPage[T any](items []T, size int32, token string) ([]T, string, error) {
	if size < 0 {
		return nil, "", status.Error(codes.InvalidArgument, "Invalid page size.")
	}
	start := 0
	if token != "" {
		n, err := strconv.Atoi(token)
		if err != nil || n < 0 || n > len(items) {
			return nil, "", status.Error(codes.InvalidArgument, "Invalid page token.")
		}
		start = n
	}
	if size == 0 {
		size = 100
	}
	end := start + min(int(size), len(items)-start)
	next := ""
	if end < len(items) {
		next = strconv.Itoa(end)
	}
	return items[start:end], next, nil
}

func (a *adminStore) resourceName(parent, collection, id string) (string, error) {
	if id == "" {
		id = a.s.opts.NewID()
	}
	if !resourceID.MatchString(id) {
		return "", status.Errorf(codes.InvalidArgument, "Invalid %s ID: %s", collection, id)
	}
	return parent + "/" + collection + "/" + id, nil
}

func updateFields(dst, src proto.Message, mask *fieldmaskpb.FieldMask, allowed ...string) error {
	if mask == nil || len(mask.Paths) == 0 {
		mask = &fieldmaskpb.FieldMask{Paths: allowed}
	}
	permit := map[string]bool{}
	for _, path := range allowed {
		permit[path] = true
	}
	from, to := proto.Clone(src).ProtoReflect(), dst.ProtoReflect()
	for _, path := range mask.Paths {
		pieces := strings.Split(path, ".")
		if !permit[pieces[0]] {
			return status.Errorf(codes.InvalidArgument, "Field cannot be updated: %s", path)
		}
		currentFrom, currentTo := from, to
		for i, piece := range pieces {
			fd := currentFrom.Descriptor().Fields().ByName(protoreflect.Name(piece))
			if fd == nil {
				return status.Errorf(codes.InvalidArgument, "Unknown field: %s", path)
			}
			if i == len(pieces)-1 {
				if currentFrom.Has(fd) {
					currentTo.Set(fd, currentFrom.Get(fd))
				} else {
					currentTo.Clear(fd)
				}
				break
			}
			if fd.Message() == nil || fd.IsMap() || fd.IsList() {
				return status.Errorf(codes.InvalidArgument, "Invalid field mask: %s", path)
			}
			currentFrom = currentFrom.Get(fd).Message()
			currentTo = currentTo.Mutable(fd).Message()
		}
	}
	return nil
}

// replace exchanges resources in a single project database.
func (a *adminStore) replace(ctx context.Context, removed []string, created ...adminResource) error {
	db, err := a.db(removed[0])
	if err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, name := range removed {
		result, err := tx.ExecContext(ctx, `DELETE FROM bigquery_admin_resources WHERE name=?`, canonicalName(name))
		if err != nil {
			return err
		}
		if n, _ := result.RowsAffected(); n == 0 {
			return status.Errorf(codes.NotFound, "Resource not found: %s", name)
		}
	}
	for _, msg := range created {
		raw, err := proto.Marshal(msg)
		if err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO bigquery_admin_resources VALUES (?,?)`, canonicalName(msg.GetName()), raw)
		if err != nil {
			return err
		}
		if n, _ := result.RowsAffected(); n == 0 {
			return status.Errorf(codes.AlreadyExists, "Resource already exists: %s", msg.GetName())
		}
	}
	return tx.Commit()
}
