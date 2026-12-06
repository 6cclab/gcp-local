package storage

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	pb "cloud.google.com/go/storage/control/apiv2/controlpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func readCache(db *sql.DB, bucket, id string) (*pb.AnywhereCache, error) {
	var raw []byte
	err := db.QueryRow(`SELECT spec FROM anywhere_caches WHERE bucket=? AND id=?`, bucket, id).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, status.Error(codes.NotFound, "Anywhere Cache not found.")
	}
	if err != nil {
		return nil, err
	}
	cache := &pb.AnywhereCache{}
	return cache, proto.Unmarshal(raw, cache)
}

func validateCache(cache *pb.AnywhereCache) error {
	ttl := cache.GetTtl()
	if ttl.CheckValid() != nil || ttl.GetNanos() != 0 || ttl.AsDuration() < time.Hour || ttl.AsDuration() > 7*24*time.Hour {
		return status.Error(codes.InvalidArgument, "Anywhere Cache TTL must be between 1 hour and 7 days in whole seconds.")
	}
	if cache.AdmissionPolicy != "admit-on-first-miss" && cache.AdmissionPolicy != "admit-on-second-miss" {
		return status.Error(codes.InvalidArgument, "Invalid Anywhere Cache admission policy.")
	}
	return nil
}

func (c *control) CreateAnywhereCache(_ context.Context, r *pb.CreateAnywhereCacheRequest) (*longrunningpb.Operation, error) {
	bucket, _, err := parseControlName(r.GetParent(), "")
	if err != nil {
		return nil, err
	}
	if r.GetAnywhereCache().GetZone() == "" {
		return nil, status.Error(codes.InvalidArgument, "A cache zone is required.")
	}
	cache := proto.Clone(r.GetAnywhereCache()).(*pb.AnywhereCache)
	s := c.store
	s.mu.Lock()
	defer s.mu.Unlock()
	_, db, err := s.bucketDB(bucket)
	if err != nil {
		return nil, controlError(err)
	}
	id := cache.Zone
	if old, err := readCache(db, bucket, id); err == nil && old.State != "disabled" {
		return nil, status.Error(codes.AlreadyExists, "An Anywhere Cache already exists in this zone.")
	} else if err != nil && status.Code(err) != codes.NotFound {
		return nil, err
	}
	cache.Name = controlBucketName(bucket) + "/anywhereCaches/" + id
	cache.State = "running"
	cache.PendingUpdate = false
	cache.CreateTime = timestamppb.New(s.now())
	cache.UpdateTime = cache.CreateTime
	if cache.Ttl == nil {
		cache.Ttl = durationpb.New(24 * time.Hour)
	}
	if cache.AdmissionPolicy == "" {
		cache.AdmissionPolicy = "admit-on-first-miss"
	}
	if err := validateCache(cache); err != nil {
		return nil, err
	}
	raw, err := proto.Marshal(cache)
	if err != nil {
		return nil, err
	}
	if _, err := db.Exec(`INSERT OR REPLACE INTO anywhere_caches(bucket,id,spec) VALUES(?,?,?)`, bucket, id, raw); err != nil {
		return nil, err
	}
	return completeControlOperation(controlBucketName(bucket), cache)
}

func (c *control) GetAnywhereCache(_ context.Context, r *pb.GetAnywhereCacheRequest) (*pb.AnywhereCache, error) {
	return c.changeCache(r.GetName(), nil)
}

func (c *control) changeCache(name string, change func(*pb.AnywhereCache) error) (*pb.AnywhereCache, error) {
	bucket, id, err := parseControlName(name, "anywhereCaches")
	if err != nil {
		return nil, err
	}
	s := c.store
	s.mu.Lock()
	defer s.mu.Unlock()
	_, db, err := s.bucketDB(bucket)
	if err != nil {
		return nil, controlError(err)
	}
	cache, err := readCache(db, bucket, id)
	if err != nil || change == nil {
		return cache, err
	}
	if err := change(cache); err != nil {
		return nil, err
	}
	cache.UpdateTime = timestamppb.New(s.now())
	raw, err := proto.Marshal(cache)
	if err != nil {
		return nil, err
	}
	_, err = db.Exec(`UPDATE anywhere_caches SET spec=? WHERE bucket=? AND id=?`, raw, bucket, id)
	return cache, err
}

func (c *control) UpdateAnywhereCache(_ context.Context, r *pb.UpdateAnywhereCacheRequest) (*longrunningpb.Operation, error) {
	input := r.GetAnywhereCache()
	cache, err := c.changeCache(input.GetName(), func(cache *pb.AnywhereCache) error {
		if cache.State == "disabled" {
			return status.Error(codes.FailedPrecondition, "The cache is disabled.")
		}
		paths := r.GetUpdateMask().GetPaths()
		if len(paths) == 0 {
			paths = []string{"ttl", "admission_policy", "ingest_on_write"}
		}
		for _, field := range paths {
			switch field {
			case "ttl":
				if input.Ttl != nil {
					cache.Ttl = input.Ttl
				}
			case "admission_policy", "admissionPolicy":
				if input.AdmissionPolicy != "" {
					cache.AdmissionPolicy = input.AdmissionPolicy
				}
			case "ingest_on_write", "ingestOnWrite":
				if input.IngestOnWrite != nil {
					cache.IngestOnWrite = input.IngestOnWrite
				}
			default:
				return status.Error(codes.InvalidArgument, "Invalid Anywhere Cache update field.")
			}
		}
		return validateCache(cache)
	})
	if err != nil {
		return nil, err
	}
	bucket, _, _ := parseControlName(cache.Name, "anywhereCaches")
	return completeControlOperation(controlBucketName(bucket), cache)
}

func (c *control) setCacheState(name, state string) (*pb.AnywhereCache, error) {
	return c.changeCache(name, func(cache *pb.AnywhereCache) error {
		if cache.State == "disabled" && state != "disabled" {
			return status.Error(codes.FailedPrecondition, "The cache is disabled.")
		}
		cache.State = state
		return nil
	})
}

func (c *control) PauseAnywhereCache(_ context.Context, r *pb.PauseAnywhereCacheRequest) (*pb.AnywhereCache, error) {
	return c.setCacheState(r.GetName(), "paused")
}

func (c *control) ResumeAnywhereCache(_ context.Context, r *pb.ResumeAnywhereCacheRequest) (*pb.AnywhereCache, error) {
	return c.setCacheState(r.GetName(), "running")
}

func (c *control) DisableAnywhereCache(_ context.Context, r *pb.DisableAnywhereCacheRequest) (*pb.AnywhereCache, error) {
	return c.setCacheState(r.GetName(), "disabled")
}

func (c *control) ListAnywhereCaches(_ context.Context, r *pb.ListAnywhereCachesRequest) (*pb.ListAnywhereCachesResponse, error) {
	bucket, _, err := parseControlName(r.GetParent(), "")
	if err != nil {
		return nil, err
	}
	s := c.store
	s.mu.Lock()
	defer s.mu.Unlock()
	_, db, err := s.bucketDB(bucket)
	if err != nil {
		return nil, controlError(err)
	}
	max := int(r.GetPageSize())
	if max <= 0 || max > 1000 {
		max = 1000
	}
	rows, err := db.Query(`SELECT id,spec FROM anywhere_caches WHERE bucket=? AND id>? ORDER BY id LIMIT ?`, bucket, r.GetPageToken(), max+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := &pb.ListAnywhereCachesResponse{}
	var last string
	for rows.Next() {
		var id string
		var raw []byte
		if err := rows.Scan(&id, &raw); err != nil {
			return nil, err
		}
		if len(out.AnywhereCaches) == max {
			out.NextPageToken = last
			break
		}
		cache := &pb.AnywhereCache{}
		if err := proto.Unmarshal(raw, cache); err != nil {
			return nil, err
		}
		out.AnywhereCaches = append(out.AnywhereCaches, cache)
		last = id
	}
	return out, rows.Err()
}
