package iam

import (
	"context"
	"database/sql"
	"regexp"
	"slices"
	"strings"
	"time"

	"cloud.google.com/go/iam/admin/apiv1/adminpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/iamcheck"
	"github.com/6cclab/stackyard/pkg/gcp/rest"
)

const roleSchema = `
CREATE TABLE iam_roles (
	name TEXT PRIMARY KEY,
	spec TEXT NOT NULL,
 purge_at INTEGER
);
`

var roleID = regexp.MustCompile(`^[A-Za-z0-9_.]{3,64}$`)

func (s *Service) roleProject(parent string) (string, error) {
	project, ok := strings.CutPrefix(parent, "projects/")
	if ok {
		project, ok = gcplocal.ResolveProject(s.stateDir, project)
	}
	if !ok {
		return "", status.Errorf(codes.NotFound, "Project %s does not exist.", parent)
	}
	return project, nil
}

func (s *Service) roleDB(name string) (*sql.DB, string, error) {
	parent, id, ok := strings.Cut(name, "/roles/")
	if !ok || !roleID.MatchString(id) {
		return nil, "", status.Errorf(codes.InvalidArgument, "Invalid role name: %s.", name)
	}
	project, err := s.roleProject(parent)
	if err != nil {
		return nil, "", err
	}
	db, err := s.db(project)
	return db, "projects/" + project + "/roles/" + id, err
}

func validateRole(role *adminpb.Role) error {
	if len(role.Title) > 100 || len(role.Description) > 256 {
		return status.Error(codes.InvalidArgument, "The role title or description is too long.")
	}
	if _, ok := adminpb.Role_RoleLaunchStage_name[int32(role.Stage)]; !ok {
		return status.Error(codes.InvalidArgument, "Invalid role launch stage.")
	}
	for _, p := range role.IncludedPermissions {
		if !iamcheck.Known(p) || strings.ContainsRune(p, '*') {
			return status.Errorf(codes.InvalidArgument, "Permission %s is not valid.", p)
		}
	}
	slices.Sort(role.IncludedPermissions)
	role.IncludedPermissions = slices.Compact(role.IncludedPermissions)
	return nil
}

func (s *Service) CreateRole(_ context.Context, r *adminpb.CreateRoleRequest) (*adminpb.Role, error) {
	if !roleID.MatchString(r.GetRoleId()) || r.GetRole() == nil {
		return nil, status.Error(codes.InvalidArgument, "A role and a valid role ID are required.")
	}
	role := r.GetRole()
	if role.Name != "" || role.Deleted {
		return nil, status.Error(codes.InvalidArgument, "The role name and deleted fields are output only.")
	}
	if err := validateRole(role); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, name, err := s.roleDB(r.GetParent() + "/roles/" + r.GetRoleId())
	if err != nil {
		return nil, err
	}
	role.Name = name
	if _, err = db.Exec(`DELETE FROM iam_roles WHERE name = ? AND purge_at <= ?`, name, s.now().UnixNano()); err != nil {
		return nil, err
	}
	data, err := encodeRole(role)
	if err != nil {
		return nil, err
	}
	res, err := db.Exec(`INSERT INTO iam_roles (name, spec) VALUES (?, ?) ON CONFLICT DO NOTHING`, name, data)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, status.Errorf(codes.AlreadyExists, "Role %s already exists.", name)
	}
	return role, nil
}

func encodeRole(role *adminpb.Role) ([]byte, error) {
	role.Etag = nil
	role.Etag = etag(role)
	return protojson.Marshal(role)
}

func (s *Service) readRole(db *sql.DB, name string) (*adminpb.Role, error) {
	var data []byte
	err := db.QueryRow(`SELECT spec FROM iam_roles WHERE name = ? AND (purge_at IS NULL OR purge_at > ?)`, name, s.now().UnixNano()).Scan(&data)
	if err == sql.ErrNoRows {
		if _, err := db.Exec(`DELETE FROM iam_roles WHERE name = ? AND purge_at <= ?`, name, s.now().UnixNano()); err != nil {
			return nil, err
		}
		return nil, status.Errorf(codes.NotFound, "Role %s not found.", name)
	}
	if err != nil {
		return nil, err
	}
	role := new(adminpb.Role)
	return role, protojson.Unmarshal(data, role)
}

func (s *Service) GetRole(_ context.Context, r *adminpb.GetRoleRequest) (*adminpb.Role, error) {
	if strings.HasPrefix(r.GetName(), "roles/") {
		if role := iamcheck.PredefinedRole(r.GetName()); role != nil {
			return role, nil
		}
		return nil, status.Errorf(codes.NotFound, "Role %s not found.", r.GetName())
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, name, err := s.roleDB(r.GetName())
	if err != nil {
		return nil, err
	}
	return s.readRole(db, name)
}

func (s *Service) CustomRoleHas(name, permission string) bool {
	role, err := s.GetRole(context.Background(), &adminpb.GetRoleRequest{Name: name})
	return err == nil && !role.Deleted && role.Stage != adminpb.Role_DISABLED && slices.Contains(role.IncludedPermissions, permission)
}

func (s *Service) changeRole(name string, tag []byte, change func(*adminpb.Role) error) (*adminpb.Role, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, name, err := s.roleDB(name)
	if err != nil {
		return nil, err
	}
	role, err := s.readRole(db, name)
	if err != nil {
		return nil, err
	}
	if len(tag) > 0 && !slices.Equal(tag, role.Etag) {
		return nil, status.Error(codes.Aborted, "The role etag does not match.")
	}
	wasDeleted := role.Deleted
	if err := change(role); err != nil {
		return nil, err
	}
	if wasDeleted && role.Deleted {
		return role, nil
	}
	var purgeAt any
	if role.Deleted {
		purgeAt = s.now().Add(7 * 24 * time.Hour).UnixNano()
	}
	data, err := encodeRole(role)
	if err != nil {
		return nil, err
	}
	_, err = db.Exec(`UPDATE iam_roles SET spec = ?, purge_at = ? WHERE name = ?`, data, purgeAt, name)
	return role, err
}

func (s *Service) UpdateRole(_ context.Context, r *adminpb.UpdateRoleRequest) (*adminpb.Role, error) {
	name := r.GetName()
	if name == "" {
		name = r.GetRole().GetName()
	}
	if r.GetRole() == nil {
		return nil, status.Error(codes.InvalidArgument, "A role is required.")
	}
	return s.changeRole(name, r.GetRole().GetEtag(), func(role *adminpb.Role) error {
		if role.Deleted {
			return status.Error(codes.FailedPrecondition, "Cannot update a deleted role.")
		}
		paths := r.GetUpdateMask().GetPaths()
		if len(paths) == 0 {
			paths = []string{"title", "description", "included_permissions", "stage"}
		}
		if err := rest.ApplyMask(role, r.GetRole(), paths, "name", "etag", "deleted"); err != nil {
			return err
		}
		return validateRole(role)
	})
}

func (s *Service) DeleteRole(_ context.Context, r *adminpb.DeleteRoleRequest) (*adminpb.Role, error) {
	return s.changeRole(r.GetName(), r.GetEtag(), func(role *adminpb.Role) error {
		role.Deleted = true
		return nil
	})
}

func (s *Service) UndeleteRole(_ context.Context, r *adminpb.UndeleteRoleRequest) (*adminpb.Role, error) {
	return s.changeRole(r.GetName(), r.GetEtag(), func(role *adminpb.Role) error {
		if !role.Deleted {
			return status.Error(codes.FailedPrecondition, "The role is not deleted.")
		}
		role.Deleted = false
		return nil
	})
}

func (s *Service) listCustomRoles(parent string, showDeleted bool) ([]*adminpb.Role, error) {
	project, err := s.roleProject(parent)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	rows, err := db.Query(`SELECT spec FROM iam_roles WHERE purge_at IS NULL OR (? AND purge_at > ?) ORDER BY name`, showDeleted, s.now().UnixNano())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var roles []*adminpb.Role
	for rows.Next() {
		var data []byte
		if err := rows.Scan(&data); err != nil {
			return nil, err
		}
		role := new(adminpb.Role)
		if err := protojson.Unmarshal(data, role); err != nil {
			return nil, err
		}
		roles = append(roles, role)
	}
	return roles, rows.Err()
}

func page[T any](all []T, name func(T) string, size int32, limit int, token string) ([]T, string, error) {
	if size < 0 {
		return nil, "", status.Error(codes.InvalidArgument, "Page size must be nonnegative.")
	}
	for len(all) > 0 && name(all[0]) <= token {
		all = all[1:]
	}
	if size == 0 || size > 1000 {
		size = int32(limit)
	}
	if len(all) > int(size) {
		return all[:size], name(all[size-1]), nil
	}
	return all, "", nil
}

func rolePage(roles []*adminpb.Role, view adminpb.RoleView, size int32, token string) ([]*adminpb.Role, string, error) {
	roles, next, err := page(roles, (*adminpb.Role).GetName, size, 300, token)
	if view == adminpb.RoleView_BASIC {
		for _, role := range roles {
			role.IncludedPermissions = nil
		}
	}
	return roles, next, err
}

func (s *Service) ListRoles(_ context.Context, r *adminpb.ListRolesRequest) (*adminpb.ListRolesResponse, error) {
	var roles []*adminpb.Role
	if r.GetParent() == "" {
		roles = iamcheck.PredefinedRoles("")
	} else {
		var err error
		roles, err = s.listCustomRoles(r.GetParent(), r.GetShowDeleted())
		if err != nil {
			return nil, err
		}
	}
	roles, next, err := rolePage(roles, r.GetView(), r.GetPageSize(), r.GetPageToken())
	return &adminpb.ListRolesResponse{Roles: roles, NextPageToken: next}, err
}

func (s *Service) QueryGrantableRoles(_ context.Context, r *adminpb.QueryGrantableRolesRequest) (*adminpb.QueryGrantableRolesResponse, error) {
	service, project, err := discoveryResource(r.GetFullResourceName())
	if err != nil {
		return nil, err
	}
	roles := iamcheck.PredefinedRoles(service)
	if project != "" {
		custom, err := s.listCustomRoles("projects/"+project, false)
		if err != nil {
			return nil, err
		}
		for _, role := range custom {
			if service == "" || slices.ContainsFunc(role.IncludedPermissions, func(p string) bool {
				return strings.HasPrefix(p, service+".")
			}) {
				roles = append(roles, role)
			}
		}
	}
	slices.SortFunc(roles, func(a, b *adminpb.Role) int { return strings.Compare(a.Name, b.Name) })
	roles, next, err := rolePage(roles, r.GetView(), r.GetPageSize(), r.GetPageToken())
	return &adminpb.QueryGrantableRolesResponse{Roles: roles, NextPageToken: next}, err
}

func (s *Service) QueryTestablePermissions(_ context.Context, r *adminpb.QueryTestablePermissionsRequest) (*adminpb.QueryTestablePermissionsResponse, error) {
	service, _, err := discoveryResource(r.GetFullResourceName())
	if err != nil {
		return nil, err
	}
	names, next, err := page(iamcheck.Permissions(service), func(p string) string { return p }, r.GetPageSize(), 100, r.GetPageToken())
	out := &adminpb.QueryTestablePermissionsResponse{NextPageToken: next}
	for _, p := range names {
		out.Permissions = append(out.Permissions, &adminpb.Permission{Name: p, Stage: adminpb.Permission_GA})
	}
	return out, err
}

func discoveryResource(name string) (service, project string, err error) {
	service, resource, ok := strings.Cut(strings.TrimPrefix(name, "//"), "/")
	if !ok || !strings.HasPrefix(name, "//") {
		return "", "", status.Error(codes.InvalidArgument, "A full resource name is required.")
	}
	service = strings.TrimSuffix(service, ".googleapis.com")
	if service == "cloudresourcemanager" {
		service = ""
	}
	if prefix, rest, _ := strings.Cut(resource, "/"); prefix == "projects" {
		project, _, _ = strings.Cut(rest, "/")
		if project == "_" {
			project = ""
		}
	}
	return service, project, nil
}
