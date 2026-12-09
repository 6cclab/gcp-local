package bigquery

import (
	"context"
	"crypto/sha256"
	"fmt"
	"path/filepath"
	"strings"

	pb "cloud.google.com/go/bigquery/connection/apiv1/connectionpb"
	"cloud.google.com/go/iam/apiv1/iampb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/iampolicy"
	"github.com/6cclab/stackyard/pkg/seal"
)

type connections struct {
	pb.UnimplementedConnectionServiceServer
	*adminStore
}

func (s *connections) CreateConnection(ctx context.Context, req *pb.CreateConnectionRequest) (*pb.Connection, error) {
	parent, err := locationParent(req.Parent)
	if err != nil {
		return nil, err
	}
	if req.Connection == nil {
		return nil, status.Error(codes.InvalidArgument, "Connection is required.")
	}
	connection := proto.CloneOf(req.Connection)
	connection.Name, err = s.resourceName(parent, "connections", req.ConnectionId)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.s.opts.Now().UnixMilli()
	connection.CreationTime, connection.LastModifiedTime = now, now
	if err := prepareConnection(connection); err != nil {
		return nil, err
	}
	return connection, s.saveConnection(ctx, connection, true)
}

func prepareConnection(connection *pb.Connection) error {
	project := strings.Split(connection.Name, "/")[1]
	digest := sha256.Sum256([]byte(connection.Name))
	account := fmt.Sprintf("bqcx-%s-%x@gcp-sa-bigquery-condel.iam.gserviceaccount.com", gcplocal.ProjectNumber(project), digest[:4])
	switch props := connection.Properties.(type) {
	case *pb.Connection_CloudSql:
		sql := props.CloudSql
		instance := strings.Split(sql.GetInstanceId(), ":")
		if sql == nil || len(instance) != 3 || instance[0] == "" || instance[1] == "" || instance[2] == "" || sql.Database == "" || sql.Type == pb.CloudSqlProperties_DATABASE_TYPE_UNSPECIFIED {
			return status.Error(codes.InvalidArgument, "Cloud SQL requires an instance ID (project:region:instance), database, and database type.")
		}
		if _, ok := pb.CloudSqlProperties_DatabaseType_name[int32(sql.Type)]; !ok {
			return status.Error(codes.InvalidArgument, "Invalid Cloud SQL database type.")
		}
		if creds := sql.Credential; creds != nil {
			if creds.Username == "" || creds.Password == "" {
				return status.Error(codes.InvalidArgument, "Cloud SQL credentials require a username and password.")
			}
			connection.HasCredential = true
		}
		sql.ServiceAccountId = account
	case *pb.Connection_CloudResource:
		if props.CloudResource == nil {
			return status.Error(codes.InvalidArgument, "Cloud Resource properties are required.")
		}
		props.CloudResource.ServiceAccountId = account
	case *pb.Connection_Spark:
		if props.Spark == nil {
			return status.Error(codes.InvalidArgument, "Spark properties are required.")
		}
		props.Spark.ServiceAccountId = account
	default:
		return status.Error(codes.InvalidArgument, "Cloud SQL, Cloud Resource, or Spark properties are required.")
	}
	return nil
}

func adminMember(name, collection string) (string, error) {
	parent, id, ok := strings.Cut(name, "/"+collection+"/")
	if !ok || !resourceID.MatchString(id) {
		return "", status.Errorf(codes.InvalidArgument, "Invalid %s resource name.", collection)
	}
	parent, err := locationParent(parent)
	if err != nil {
		return "", err
	}
	return parent + "/" + collection + "/" + id, nil
}

func (s *connections) GetConnection(ctx context.Context, req *pb.GetConnectionRequest) (*pb.Connection, error) {
	name, err := adminMember(req.Name, "connections")
	if err != nil {
		return nil, err
	}
	out := &pb.Connection{}
	return out, s.get(ctx, name, out)
}

func (s *connections) ListConnections(ctx context.Context, req *pb.ListConnectionsRequest) (*pb.ListConnectionsResponse, error) {
	parent, err := locationParent(req.Parent)
	if err != nil {
		return nil, err
	}
	items, err := listAdmin(ctx, s.adminStore, parent+"/connections/", true, func() *pb.Connection { return &pb.Connection{} })
	if err != nil {
		return nil, err
	}
	page, next, err := adminPage(items, req.PageSize, req.PageToken)
	return &pb.ListConnectionsResponse{Connections: page, NextPageToken: next}, err
}

func (s *connections) UpdateConnection(ctx context.Context, req *pb.UpdateConnectionRequest) (*pb.Connection, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out, err := s.GetConnection(ctx, &pb.GetConnectionRequest{Name: req.GetConnection().GetName()})
	if err != nil {
		return nil, err
	}
	fields := []string{"friendly_name", "description"}
	switch out.Properties.(type) {
	case *pb.Connection_CloudSql:
		if req.Connection.GetCloudSql() != nil {
			fields = append(fields, "cloud_sql")
		}
	case *pb.Connection_CloudResource:
		if req.Connection.GetCloudResource() != nil {
			fields = append(fields, "cloud_resource")
		}
	case *pb.Connection_Spark:
		if req.Connection.GetSpark() != nil {
			fields = append(fields, "spark")
		}
	}
	if err := updateFields(out, req.Connection, req.UpdateMask, fields...); err != nil {
		return nil, err
	}
	if err := prepareConnection(out); err != nil {
		return nil, err
	}
	out.LastModifiedTime = s.s.opts.Now().UnixMilli()
	return out, s.saveConnection(ctx, out, false)
}

func (s *connections) DeleteConnection(ctx context.Context, req *pb.DeleteConnectionRequest) (*emptypb.Empty, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	name, err := adminMember(req.Name, "connections")
	if err != nil {
		return nil, err
	}
	db, err := s.db(name)
	if err != nil {
		return nil, err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `DELETE FROM bigquery_admin_resources WHERE name=?`, name)
	if err != nil {
		return nil, err
	}
	if n, _ := result.RowsAffected(); n == 0 {
		return nil, status.Errorf(codes.NotFound, "Resource not found: %s", name)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM bigquery_connection_credentials WHERE name=?`, name); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}

	return &emptypb.Empty{}, iampolicy.Delete(db, name)
}

func (s *connections) GetIamPolicy(ctx context.Context, req *iampb.GetIamPolicyRequest) (*iampb.Policy, error) {
	return s.adminStore.getPolicy(ctx, req.Resource, "connections")
}

func (s *connections) SetIamPolicy(ctx context.Context, req *iampb.SetIamPolicyRequest) (*iampb.Policy, error) {
	return s.adminStore.setPolicy(ctx, req, "connections")
}

func (s *connections) TestIamPermissions(ctx context.Context, req *iampb.TestIamPermissionsRequest) (*iampb.TestIamPermissionsResponse, error) {
	return s.adminStore.testPolicy(ctx, req, "connections")
}

func (s *adminStore) policyName(ctx context.Context, name, collection string) (string, error) {
	name, err := adminMember(name, collection)
	if err != nil {
		return "", err
	}
	var value proto.Message = &pb.Connection{}
	if collection == "reservations" {
		value = newReservation()
	}
	return name, s.get(ctx, name, value)
}

func (s *adminStore) getPolicy(ctx context.Context, resource, collection string) (*iampb.Policy, error) {
	name, err := s.policyName(ctx, resource, collection)
	if err != nil {
		return nil, err
	}
	db, err := s.db(name)
	if err != nil {
		return nil, err
	}
	return iampolicy.Get(db, name, nil)
}

func (s *adminStore) setPolicy(ctx context.Context, req *iampb.SetIamPolicyRequest, collection string) (*iampb.Policy, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	name, err := s.policyName(ctx, req.Resource, collection)
	if err != nil {
		return nil, err
	}
	db, err := s.db(name)
	if err != nil {
		return nil, err
	}
	return iampolicy.SetChecked(ctx, db, name, req.Policy, req.UpdateMask, nil)
}

func (s *adminStore) testPolicy(ctx context.Context, req *iampb.TestIamPermissionsRequest, collection string) (*iampb.TestIamPermissionsResponse, error) {
	name, err := s.policyName(ctx, req.Resource, collection)
	if err != nil {
		return nil, err
	}
	return iampolicy.Test(ctx, name, req.Permissions), nil
}

func (s *connections) saveConnection(ctx context.Context, connection *pb.Connection, create bool) error {
	creds := connection.GetCloudSql().GetCredential()
	if creds == nil {
		if create {
			return s.create(ctx, connection)
		}
		return s.save(ctx, connection)
	}
	raw, err := proto.Marshal(creds)
	if err != nil {
		return err
	}
	key, err := seal.FromFile(filepath.Join(s.s.stateDir, "bigquery-connections.key"))
	if err != nil {
		return err
	}
	connection.GetCloudSql().Credential = nil
	name := canonicalName(connection.Name)
	ciphertext := key.Seal(raw, name)
	db, err := s.db(name)
	if err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	data, err := proto.Marshal(connection)
	if err != nil {
		return err
	}
	stmt := `UPDATE bigquery_admin_resources SET payload=? WHERE name=?`
	if create {
		stmt = `INSERT OR IGNORE INTO bigquery_admin_resources(payload,name) VALUES(?,?)`
	}
	result, err := tx.ExecContext(ctx, stmt, data, name)
	if err != nil {
		return err
	}
	if n, _ := result.RowsAffected(); n == 0 {
		if create {
			return status.Errorf(codes.AlreadyExists, "Resource already exists: %s", name)
		}
		return status.Errorf(codes.NotFound, "Resource not found: %s", name)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO bigquery_connection_credentials VALUES (?,?) ON CONFLICT(name) DO UPDATE SET ciphertext=excluded.ciphertext`, name, ciphertext); err != nil {
		return err
	}
	return tx.Commit()
}
