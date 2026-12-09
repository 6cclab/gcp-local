package datastore

import (
	"context"
	"database/sql"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"cloud.google.com/go/datastore/admin/apiv1/adminpb"
	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/6cclab/stackyard/pkg/gcp/emulatorexport"
)

func (a *adminServer) ExportEntities(_ context.Context, r *adminpb.ExportEntitiesRequest) (*longrunningpb.Operation, error) {
	bucket, prefix, err := emulatorexport.ParseURI(r.GetOutputUrlPrefix())
	if err != nil {
		return nil, err
	}
	if prefix == "" {
		prefix = "export-" + newID()
	}
	return a.transferOp(r.GetProjectId(), &adminpb.ExportEntitiesMetadata{
		Common:          a.transferMetadata(adminpb.OperationType_EXPORT_ENTITIES, r.GetLabels()),
		EntityFilter:    r.GetEntityFilter(),
		OutputUrlPrefix: "gs://" + bucket + "/" + prefix,
	})
}

func (a *adminServer) ImportEntities(_ context.Context, r *adminpb.ImportEntitiesRequest) (*longrunningpb.Operation, error) {
	if _, _, err := emulatorexport.ParseURI(r.GetInputUrl()); err != nil {
		return nil, err
	}
	return a.transferOp(r.GetProjectId(), &adminpb.ImportEntitiesMetadata{
		Common:       a.transferMetadata(adminpb.OperationType_IMPORT_ENTITIES, r.GetLabels()),
		EntityFilter: r.GetEntityFilter(), InputUrl: r.GetInputUrl(),
	})
}

func (a *adminServer) transferOp(project string, md proto.Message) (*longrunningpb.Operation, error) {
	a.s.mu.Lock()
	defer a.s.mu.Unlock()
	db, err := a.s.db(project)
	if err != nil {
		return nil, err
	}
	return a.startOp(db, project, md)
}

func (a *adminServer) transferMetadata(typ adminpb.OperationType, labels map[string]string) *adminpb.CommonMetadata {
	return &adminpb.CommonMetadata{
		OperationType: typ, State: adminpb.CommonMetadata_PROCESSING, Labels: labels, StartTime: timestamppb.New(a.s.opts.Now()),
	}
}

func (s *Service) advanceTransfer(ctx context.Context, db *sql.DB, op *longrunningpb.Operation) error {
	md, err := op.Metadata.UnmarshalNew()
	if err != nil {
		return err
	}
	project := projectOf(op.Name)
	var result proto.Message
	var common *adminpb.CommonMetadata
	switch m := md.(type) {
	case *adminpb.ExportEntitiesMetadata:
		var output string
		output, err = s.exportEntities(ctx, project, m)
		result = &adminpb.ExportEntitiesResponse{OutputUrl: output}
		common = m.GetCommon()
	case *adminpb.ImportEntitiesMetadata:
		err = s.importEntities(ctx, project, m)
		result = &emptypb.Empty{}
		common = m.GetCommon()
	default:
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	common.EndTime = timestamppb.New(s.opts.Now())
	common.State = adminpb.CommonMetadata_SUCCESSFUL
	var failure *status.Status
	if err != nil {
		common.State = adminpb.CommonMetadata_FAILED
		failure = status.Convert(err)
		if failure.Code() == codes.Unknown {
			failure = status.New(codes.Internal, err.Error())
		}
	}
	if err := op.Metadata.MarshalFrom(md); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ops.FinishLocked(db, op, result, failure)
}

func entityFilter(f *adminpb.EntityFilter) func(string, string) bool {
	if len(f.GetKinds()) == 0 && len(f.GetNamespaceIds()) == 0 {
		return nil
	}
	return func(kind, namespace string) bool {
		return (len(f.GetKinds()) == 0 || slices.Contains(f.GetKinds(), kind)) &&
			(len(f.GetNamespaceIds()) == 0 || slices.Contains(f.GetNamespaceIds(), namespace))
	}
}

func (s *Service) exportEntities(ctx context.Context, project string, md *adminpb.ExportEntitiesMetadata) (string, error) {
	if s.opts.Storage == nil {
		return "", status.Error(codes.FailedPrecondition, "Cloud Storage is disabled.")
	}
	addr, err := s.wait(ctx)
	if err != nil {
		return "", err
	}
	bucket, prefix, err := emulatorexport.ParseURI(md.GetOutputUrlPrefix())
	if err != nil {
		return "", err
	}
	dir, err := os.MkdirTemp(s.stateDir, "datastore-transfer-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	name := path.Base(prefix)
	if err := s.emulatorCall(addr, emulatorDataPath(project, "export"), map[string]string{
		"database": database(project), "export_directory": s.containerPath(dir), "export_name": name,
	}); err != nil {
		return "", err
	}
	root := filepath.Join(dir, name)
	if keep := entityFilter(md.GetEntityFilter()); keep != nil {
		if err := emulatorexport.Rewrite(root, "", "", keep); err != nil {
			return "", err
		}
	}
	if err := emulatorexport.Upload(s.opts.Storage, root, bucket, prefix); err != nil {
		return "", err
	}
	return strings.TrimRight(md.GetOutputUrlPrefix(), "/") + "/" + name + emulatorexport.MetadataSuffix, nil
}

func (s *Service) importEntities(ctx context.Context, project string, md *adminpb.ImportEntitiesMetadata) error {
	if s.opts.Storage == nil {
		return status.Error(codes.FailedPrecondition, "Cloud Storage is disabled.")
	}
	dir, err := os.MkdirTemp(s.stateDir, "datastore-transfer-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	file, err := emulatorexport.Download(s.opts.Storage, md.GetInputUrl(), dir)
	if err != nil {
		return err
	}
	if err := emulatorexport.Rewrite(filepath.Dir(file), project, "", entityFilter(md.GetEntityFilter())); err != nil {
		return err
	}
	addr, err := s.wait(ctx)
	if err != nil {
		return err
	}
	s.touch(project)
	return s.emulatorCall(addr, emulatorDataPath(project, "import"), map[string]string{
		"database": database(project), "export_directory": s.containerPath(file),
	})
}

func (s *Service) containerPath(filename string) string {
	rel, _ := filepath.Rel(s.stateDir, filename)
	return path.Join(stateMount, filepath.ToSlash(rel))
}
