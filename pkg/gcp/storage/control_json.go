package storage

import (
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	pb "cloud.google.com/go/storage/control/apiv2/controlpb"
	storageapi "google.golang.org/api/storage/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"
)

func controlJSONError(err error) error {
	switch status.Code(err) {
	case codes.InvalidArgument:
		return badRequest("invalid", status.Convert(err).Message())
	case codes.NotFound:
		return notFound(status.Convert(err).Message())
	case codes.AlreadyExists:
		return conflict(status.Convert(err).Message())
	case codes.FailedPrecondition:
		return &apiError{Code: 412, Reason: "conditionNotMet", Message: status.Convert(err).Message()}
	default:
		return err
	}
}

func (s *Service) serveFolders(w http.ResponseWriter, r *http.Request, bucket string, path []string) error {
	c := &control{store: s}
	parent := controlBucketName(bucket)
	ctx := r.Context()
	q := r.URL.Query()
	render := func(f *pb.Folder) *storageapi.Folder {
		_, id, _ := parseControlName(f.Name, "folders")
		return &storageapi.Folder{Bucket: bucket, Name: id, Id: bucket + "/" + id, Kind: "storage#folder", Metageneration: f.Metageneration,
			CreateTime: formatTime(f.CreateTime.AsTime()), UpdateTime: formatTime(f.UpdateTime.AsTime()),
			SelfLink: baseURL(r) + "/storage/v1/b/" + url.PathEscape(bucket) + "/folders/" + url.PathEscape(id)}
	}
	conds, err := parseConditions(q, "if")
	if err != nil {
		return err
	}
	switch {
	case len(path) == 0 && r.Method == http.MethodPost:
		var input storageapi.Folder
		if err := decodeJSON(r, &input); err != nil {
			return err
		}
		f, err := c.CreateFolder(ctx, &pb.CreateFolderRequest{Parent: parent, FolderId: input.Name, Recursive: q.Get("recursive") == "true"})
		if err != nil {
			return controlJSONError(err)
		}
		return writeJSON(w, http.StatusOK, render(f))
	case len(path) == 0 && r.Method == http.MethodGet:
		max, err := intParam(q, "maxResults")
		if err != nil {
			return err
		}
		out, err := c.ListFolders(ctx, &pb.ListFoldersRequest{Parent: parent, Prefix: q.Get("prefix"), Delimiter: q.Get("delimiter"),
			LexicographicStart: q.Get("startOffset"), LexicographicEnd: q.Get("endOffset"), PageSize: int32(max), PageToken: q.Get("pageToken")})
		if err != nil {
			return controlJSONError(err)
		}
		items := make([]*storageapi.Folder, 0, len(out.Folders))
		for _, f := range out.Folders {
			items = append(items, render(f))
		}
		return writeJSON(w, http.StatusOK, storageapi.Folders{Kind: "storage#folders", Items: items, NextPageToken: out.NextPageToken})
	case len(path) == 1 && r.Method == http.MethodGet:
		f, err := c.GetFolder(ctx, &pb.GetFolderRequest{Name: parent + "/folders/" + path[0],
			IfMetagenerationMatch: conds.IfMetagenerationMatch, IfMetagenerationNotMatch: conds.IfMetagenerationNotMatch})
		if err != nil {
			return controlJSONError(err)
		}
		return writeJSON(w, http.StatusOK, render(f))
	case len(path) == 1 && r.Method == http.MethodDelete:
		_, err := c.DeleteFolder(ctx, &pb.DeleteFolderRequest{Name: parent + "/folders/" + path[0],
			IfMetagenerationMatch: conds.IfMetagenerationMatch, IfMetagenerationNotMatch: conds.IfMetagenerationNotMatch})
		if err != nil {
			return controlJSONError(err)
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	case len(path) == 4 && path[1] == "renameTo" && path[2] == "folders" && r.Method == http.MethodPost:
		op, err := c.RenameFolder(ctx, &pb.RenameFolderRequest{Name: parent + "/folders/" + path[0], DestinationFolderId: path[3],
			IfMetagenerationMatch: conds.IfMetagenerationMatch, IfMetagenerationNotMatch: conds.IfMetagenerationNotMatch})
		if err != nil {
			return controlJSONError(err)
		}
		f := &pb.Folder{}
		if err := op.GetResponse().UnmarshalTo(f); err != nil {
			return err
		}
		return writeJSON(w, http.StatusOK, map[string]any{"kind": "storage#operation", "name": op.Name, "done": true, "response": render(f)})
	default:
		return methodNotAllowed()
	}
}

func (s *Service) serveCaches(w http.ResponseWriter, r *http.Request, bucket string, path []string) error {
	c := &control{store: s}
	parent := controlBucketName(bucket)
	ctx := r.Context()
	render := func(cache *pb.AnywhereCache) *storageapi.AnywhereCache {
		_, id, _ := parseControlName(cache.Name, "anywhereCaches")
		return &storageapi.AnywhereCache{Kind: "storage#anywhereCache", Id: cache.Name, AnywhereCacheId: id, Bucket: bucket,
			SelfLink: baseURL(r) + "/storage/v1/b/" + url.PathEscape(bucket) + "/anywhereCaches/" + url.PathEscape(id), Zone: cache.Zone,
			Ttl: strconv.FormatInt(cache.Ttl.GetSeconds(), 10) + "s", AdmissionPolicy: cache.AdmissionPolicy, State: cache.State,
			CreateTime: formatTime(cache.CreateTime.AsTime()), UpdateTime: formatTime(cache.UpdateTime.AsTime()),
			PendingUpdate: cache.PendingUpdate, IngestOnWrite: cache.GetIngestOnWrite()}
	}
	switch {
	case len(path) == 0 && r.Method == http.MethodGet:
		q := r.URL.Query()
		max, err := intParam(q, "maxResults")
		if err != nil {
			return err
		}
		list, err := c.ListAnywhereCaches(ctx, &pb.ListAnywhereCachesRequest{Parent: parent, PageSize: int32(max), PageToken: q.Get("pageToken")})
		if err != nil {
			return controlJSONError(err)
		}
		items := make([]*storageapi.AnywhereCache, 0, len(list.AnywhereCaches))
		for _, cache := range list.AnywhereCaches {
			items = append(items, render(cache))
		}
		return writeJSON(w, http.StatusOK, storageapi.AnywhereCaches{Kind: "storage#anywhereCaches", Items: items, NextPageToken: list.NextPageToken})
	case len(path) == 1 && r.Method == http.MethodGet:
		cache, err := c.GetAnywhereCache(ctx, &pb.GetAnywhereCacheRequest{Name: parent + "/anywhereCaches/" + path[0]})
		if err != nil {
			return controlJSONError(err)
		}
		return writeJSON(w, http.StatusOK, render(cache))
	case len(path) == 2 && r.Method == http.MethodPost:
		states := map[string]string{"disable": "disabled", "pause": "paused", "resume": "running"}
		state := states[path[1]]
		if state == "" {
			return notFound("Not found.")
		}
		cache, err := c.setCacheState(parent+"/anywhereCaches/"+path[0], state)
		if err != nil {
			return controlJSONError(err)
		}
		return writeJSON(w, http.StatusOK, render(cache))
	case len(path) == 0 && r.Method == http.MethodPost, len(path) == 1 && (r.Method == http.MethodPatch || r.Method == http.MethodPut):
		var input struct {
			Zone, Ttl, AdmissionPolicy string
			IngestOnWrite              *bool
		}
		if err := decodeJSON(r, &input); err != nil {
			return err
		}
		cache := &pb.AnywhereCache{Zone: input.Zone, AdmissionPolicy: input.AdmissionPolicy, IngestOnWrite: input.IngestOnWrite}
		if input.Ttl != "" {
			d, err := time.ParseDuration(input.Ttl)
			if err != nil {
				return badRequest("invalid", "Invalid Anywhere Cache TTL.")
			}
			cache.Ttl = durationpb.New(d)
		}
		var name string
		var result = cache
		if len(path) == 0 {
			op, err := c.CreateAnywhereCache(ctx, &pb.CreateAnywhereCacheRequest{Parent: parent, AnywhereCache: cache})
			if err != nil {
				return controlJSONError(err)
			}
			name = op.Name
			if err := op.GetResponse().UnmarshalTo(result); err != nil {
				return err
			}
		} else {
			cache.Name = parent + "/anywhereCaches/" + path[0]
			op, err := c.UpdateAnywhereCache(ctx, &pb.UpdateAnywhereCacheRequest{AnywhereCache: cache})
			if err != nil {
				return controlJSONError(err)
			}
			name = op.Name
			if err := op.GetResponse().UnmarshalTo(result); err != nil {
				return err
			}
		}
		_, id, _ := strings.Cut(name, "/operations/")
		return writeJSON(w, http.StatusOK, map[string]any{"kind": "storage#operation", "name": fmt.Sprintf("b/%s/operations/%s", bucket, id), "done": true, "response": render(result)})
	default:
		return methodNotAllowed()
	}
}
