package artifactregistry

import (
	"context"
	"database/sql"
	"io"
	"path"
	"regexp"
	"strings"

	"cloud.google.com/go/artifactregistry/apiv1/artifactregistrypb"
	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

func (s *Service) ImportAptArtifacts(ctx context.Context, r *artifactregistrypb.ImportAptArtifactsRequest) (*longrunningpb.Operation, error) {
	out := &artifactregistrypb.ImportAptArtifactsResponse{}
	return s.importOS(ctx, r.GetParent(), r.GetGcsSource().GetUris(), artifactregistrypb.Repository_APT, out,
		func(db *sql.DB, repo *artifactregistrypb.Repository, n repoName, data []byte, file, uri string, err error) {
			if err == nil {
				var res proto.Message
				res, err = s.uploadApt(db, repo, n, data, file)
				if err == nil {
					out.AptArtifacts = append(out.AptArtifacts, res.(*artifactregistrypb.ImportAptArtifactsResponse).GetAptArtifacts()...)
				}
			}
			if err != nil && status.Code(err) != codes.AlreadyExists {
				out.Errors = append(out.Errors, &artifactregistrypb.ImportAptArtifactsErrorInfo{
					Source: &artifactregistrypb.ImportAptArtifactsErrorInfo_GcsSource{GcsSource: &artifactregistrypb.ImportAptArtifactsGcsSource{Uris: []string{uri}}},
					Error:  status.Convert(err).Proto(),
				})
			}
		})
}

func (s *Service) ImportYumArtifacts(ctx context.Context, r *artifactregistrypb.ImportYumArtifactsRequest) (*longrunningpb.Operation, error) {
	out := &artifactregistrypb.ImportYumArtifactsResponse{}
	return s.importOS(ctx, r.GetParent(), r.GetGcsSource().GetUris(), artifactregistrypb.Repository_YUM, out,
		func(db *sql.DB, repo *artifactregistrypb.Repository, n repoName, data []byte, file, uri string, err error) {
			if err == nil {
				var res proto.Message
				res, err = s.uploadYum(db, repo, n, data, file)
				if err == nil {
					out.YumArtifacts = append(out.YumArtifacts, res.(*artifactregistrypb.ImportYumArtifactsResponse).GetYumArtifacts()...)
				}
			}
			if err != nil && status.Code(err) != codes.AlreadyExists {
				out.Errors = append(out.Errors, &artifactregistrypb.ImportYumArtifactsErrorInfo{
					Source: &artifactregistrypb.ImportYumArtifactsErrorInfo_GcsSource{GcsSource: &artifactregistrypb.ImportYumArtifactsGcsSource{Uris: []string{uri}}},
					Error:  status.Convert(err).Proto(),
				})
			}
		})
}

func (s *Service) importOS(ctx context.Context, parent string, uris []string, format artifactregistrypb.Repository_Format, out proto.Message,
	record func(*sql.DB, *artifactregistrypb.Repository, repoName, []byte, string, string, error)) (*longrunningpb.Operation, error) {
	n, err := parseRepo(parent)
	if err != nil {
		return nil, err
	}
	if len(uris) == 0 {
		return nil, status.Error(codes.InvalidArgument, "At least one Cloud Storage URI is required.")
	}
	if s.connections.Storage == nil {
		return nil, status.Error(codes.FailedPrecondition, "Cloud Storage is unavailable.")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, repo, err := s.repoLocked(n.String())
	if err != nil {
		return nil, err
	}
	if repo.Format != format || repo.Mode != artifactregistrypb.Repository_STANDARD_REPOSITORY {
		return nil, status.Errorf(codes.InvalidArgument, "Import requires a standard %s repository.", format)
	}
	seen := map[string]bool{}
	for _, uri := range uris {
		if err := ctx.Err(); err != nil {
			return nil, status.FromContextError(err).Err()
		}
		bucket, objects, err := s.importObjects(ctx, uri)
		if err != nil {
			record(db, repo, n, nil, "", uri, err)
			continue
		}
		for _, object := range objects {
			uri := "gs://" + bucket + "/" + object
			if seen[uri] {
				continue
			}
			seen[uri] = true
			var data []byte
			var err error
			if check := s.connections.StorageAccess; check != nil {
				err = check(ctx, "storage.objects.get", bucket, object)
			}
			if err == nil {
				data, err = readImportObject(s.connections.Storage, bucket, object)
			}
			record(db, repo, n, data, path.Base(object), uri, err)
		}
	}
	return s.operationLocked(db, n.Project, n.Location, out)
}

func (s *Service) importObjects(ctx context.Context, uri string) (string, []string, error) {
	name, ok := strings.CutPrefix(uri, "gs://")
	bucket, object, hasObject := strings.Cut(name, "/")
	if !ok || !hasObject || bucket == "" || object == "" || strings.ContainsAny(bucket, "*?") {
		return "", nil, status.Errorf(codes.InvalidArgument, "Invalid Cloud Storage URI %q.", uri)
	}
	wildcard := strings.IndexAny(object, "*?")
	if wildcard < 0 {
		return bucket, []string{object}, nil
	}
	if check := s.connections.StorageAccess; check != nil {
		if err := check(ctx, "storage.objects.list", bucket, ""); err != nil {
			return "", nil, err
		}
	}
	names, err := s.connections.Storage.ObjectNames(bucket, object[:wildcard])
	if err != nil {
		return "", nil, status.Errorf(codes.NotFound, "Listing %s: %v", uri, err)
	}
	pattern := regexp.QuoteMeta(object)
	pattern = strings.NewReplacer(`\*\*/`, `(?:.*/)?`, `\*\*`, `.*`, `\*`, `[^/]*`, `\?`, `[^/]`).Replace(pattern)
	match, err := regexp.Compile("(?s)^" + pattern + "$")
	if err != nil {
		return "", nil, status.Errorf(codes.InvalidArgument, "Invalid Cloud Storage wildcard %q.", uri)
	}
	var objects []string
	for _, name := range names {
		if match.MatchString(name) {
			objects = append(objects, name)
		}
	}
	if len(objects) == 0 {
		return "", nil, status.Errorf(codes.NotFound, "No objects match %s.", uri)
	}
	return bucket, objects, nil
}

func readImportObject(store ObjectSource, bucket, object string) ([]byte, error) {
	reader, _, err := store.ReadObject(bucket, object, 0)
	if err != nil {
		return nil, status.Errorf(codes.NotFound, "Reading gs://%s/%s: %v", bucket, object, err)
	}
	defer reader.Close()
	data, err := io.ReadAll(io.LimitReader(reader, maxUpload+1))
	if err != nil {
		return nil, status.Errorf(codes.Internal, "Reading gs://%s/%s: %v", bucket, object, err)
	}
	if len(data) > maxUpload {
		return nil, status.Error(codes.ResourceExhausted, "The artifact is larger than 512 MiB.")
	}
	return data, nil
}
