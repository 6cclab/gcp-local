package firestore

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"cloud.google.com/go/firestore/apiv1/admin/adminpb"
	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/6cclab/stackyard/pkg/gcp/emulatorexport"
)

func (a *adminServer) ExportDocuments(_ context.Context, r *adminpb.ExportDocumentsRequest) (*longrunningpb.Operation, error) {
	bucket, prefix, err := emulatorexport.ParseURI(r.GetOutputUriPrefix())
	if err != nil {
		return nil, err
	}
	if r.GetSnapshotTime() != nil {
		return nil, status.Error(codes.Unimplemented, "Exporting from a snapshot time is not supported.")
	}
	if prefix == "" {
		prefix = "export-" + randomHex(12)
	}
	a.s.mu.Lock()
	defer a.s.mu.Unlock()
	db, d, err := a.loadDatabase(r.GetName())
	if err != nil {
		return nil, err
	}
	if len(r.GetNamespaceIds()) != 0 && d.GetType() != adminpb.Database_DATASTORE_MODE {
		return nil, status.Error(codes.InvalidArgument, "Namespaces are only supported in Datastore mode.")
	}
	return a.startOp(db, r.GetName(), &adminpb.ExportDocumentsMetadata{
		StartTime: timestamppb.New(a.s.opts.Now()), OperationState: adminpb.OperationState_PROCESSING,
		CollectionIds: r.GetCollectionIds(), NamespaceIds: r.GetNamespaceIds(), OutputUriPrefix: "gs://" + bucket + "/" + prefix,
	})
}

func (a *adminServer) ImportDocuments(_ context.Context, r *adminpb.ImportDocumentsRequest) (*longrunningpb.Operation, error) {
	if _, _, err := emulatorexport.ParseURI(r.GetInputUriPrefix()); err != nil {
		return nil, err
	}
	a.s.mu.Lock()
	defer a.s.mu.Unlock()
	db, d, err := a.loadDatabase(r.GetName())
	if err != nil {
		return nil, err
	}
	if len(r.GetNamespaceIds()) != 0 && d.GetType() != adminpb.Database_DATASTORE_MODE {
		return nil, status.Error(codes.InvalidArgument, "Namespaces are only supported in Datastore mode.")
	}
	return a.startOp(db, r.GetName(), &adminpb.ImportDocumentsMetadata{
		StartTime: timestamppb.New(a.s.opts.Now()), OperationState: adminpb.OperationState_PROCESSING,
		CollectionIds: r.GetCollectionIds(), NamespaceIds: r.GetNamespaceIds(), InputUriPrefix: r.GetInputUriPrefix(),
	})
}

func (s *Service) containerPath(filename string) string {
	rel, _ := filepath.Rel(s.stateDir, filename)
	return path.Join(stateMount, filepath.ToSlash(rel))
}

func (s *Service) exportTo(ctx context.Context, addr, database, parent, name string) error {
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return err
	}
	return s.emulatorDo(ctx, http.MethodPost, addr, "/emulator/v1/"+database+":export", map[string]string{
		"database": database, "export_directory": s.containerPath(parent), "export_name": name,
	}, nil)
}

func (s *Service) importFrom(ctx context.Context, addr, database, metadata string) error {
	return s.emulatorDo(ctx, http.MethodPost, addr, "/emulator/v1/"+database+":import", map[string]string{
		"database": database, "export_directory": s.containerPath(metadata),
	}, nil)
}

func (s *Service) exportDocuments(ctx context.Context, database string, md *adminpb.ExportDocumentsMetadata) (*adminpb.ExportDocumentsResponse, error) {
	if s.opts.Storage == nil {
		return nil, status.Error(codes.FailedPrecondition, "Cloud Storage is disabled.")
	}
	bucket, prefix, err := emulatorexport.ParseURI(md.GetOutputUriPrefix())
	if err != nil {
		return nil, err
	}
	d, err := s.transferDatabase(database)
	if err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp(s.stateDir, "firestore-transfer-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	if d.GetType() == adminpb.Database_FIRESTORE_NATIVE && len(md.GetCollectionIds()) != 0 {
		addr, err := s.wait(ctx)
		if err != nil {
			return nil, err
		}
		scratch, clear := s.scratchDB(ctx, addr, database)
		defer clear()
		if err := s.copyCollections(ctx, addr, database, scratch, md.GetCollectionIds()); err != nil {
			return nil, err
		}
		d.Name = scratch
	}
	name := path.Base(prefix)
	if err := s.exportSnapshot(ctx, d, dir, name); err != nil {
		return nil, err
	}
	root := filepath.Join(dir, name)
	if d.GetType() == adminpb.Database_DATASTORE_MODE {
		if keep := transferFilter(md.GetCollectionIds(), md.GetNamespaceIds()); keep != nil {
			if err := emulatorexport.Rewrite(root, "", "", keep); err != nil {
				return nil, err
			}
		}
	}
	if err := emulatorexport.Upload(s.opts.Storage, root, bucket, prefix); err != nil {
		return nil, err
	}
	return &adminpb.ExportDocumentsResponse{OutputUriPrefix: md.GetOutputUriPrefix()}, nil
}

func (s *Service) importDocuments(ctx context.Context, database string, md *adminpb.ImportDocumentsMetadata) (*emptypb.Empty, error) {
	if s.opts.Storage == nil {
		return nil, status.Error(codes.FailedPrecondition, "Cloud Storage is disabled.")
	}
	dir, err := os.MkdirTemp(s.stateDir, "firestore-transfer-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	filename, err := emulatorexport.Download(s.opts.Storage, md.GetInputUriPrefix(), dir)
	if err != nil {
		return nil, err
	}
	d, err := s.transferDatabase(database)
	if err != nil {
		return nil, err
	}
	project, _ := parseDatabase(database)
	filter := transferFilter(md.GetCollectionIds(), md.GetNamespaceIds())
	if err := emulatorexport.Rewrite(filepath.Dir(filename), project, databaseID(database), filter); err != nil {
		return nil, err
	}
	if err := s.importSnapshot(ctx, d, filename); err != nil {
		return nil, err
	}
	if d.GetType() != adminpb.Database_DATASTORE_MODE {
		s.touch(database, true)
	}
	return &emptypb.Empty{}, nil
}

func (s *Service) scratchDB(ctx context.Context, addr, database string) (string, func()) {
	scratch := strings.TrimSuffix(database, databaseID(database)) + "transfer-" + randomHex(12)
	return scratch, func() {
		_ = s.emulatorDo(context.WithoutCancel(ctx), http.MethodDelete, addr, "/emulator/v1/"+scratch+"/documents", nil, nil)
	}
}

func (s *Service) copyCollections(ctx context.Context, addr, from, to string, collections []string) error {
	for _, collection := range collections {
		if collection == "" || strings.Contains(collection, "/") {
			return status.Errorf(codes.InvalidArgument, "Invalid collection ID %q.", collection)
		}
		query := map[string]any{
			"from":  []any{map[string]any{"collectionId": collection, "allDescendants": true}},
			"limit": 200,
		}
		for {
			var rows []struct{ Document map[string]any }
			err := s.emulatorDo(ctx, http.MethodPost, addr, "/v1/"+from+"/documents:runQuery",
				map[string]any{"structuredQuery": query}, &rows)
			if err != nil {
				return err
			}
			writes := make([]any, 0, len(rows))
			var last string
			for _, row := range rows {
				name, _ := row.Document["name"].(string)
				if name == "" {
					continue
				}
				suffix, ok := strings.CutPrefix(name, from+"/documents/")
				if !ok {
					return fmt.Errorf("unexpected document name %q", name)
				}
				last = name
				row.Document["name"] = to + "/documents/" + suffix
				writes = append(writes, map[string]any{"update": row.Document})
			}
			if len(writes) == 0 {
				break
			}
			if err := s.emulatorDo(ctx, http.MethodPost, addr, "/v1/"+to+"/documents:commit", map[string]any{"writes": writes}, nil); err != nil {
				return err
			}
			if len(writes) < 200 {
				break
			}
			query["startAt"] = map[string]any{"values": []any{map[string]any{"referenceValue": last}}, "before": false}
		}
	}
	return nil
}

func (s *Service) transferDatabase(name string) (*adminpb.Database, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, d, err := s.loadDatabase(name)
	return d, err
}

func transferFilter(collections, namespaces []string) func(string, string) bool {
	if len(collections) == 0 && len(namespaces) == 0 {
		return nil
	}
	return func(kind, namespace string) bool {
		return (len(collections) == 0 || slices.Contains(collections, kind)) &&
			(len(namespaces) == 0 || slices.Contains(namespaces, namespace))
	}
}
