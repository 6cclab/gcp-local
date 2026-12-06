package logging

import (
	"context"
	"database/sql"
	"strings"
	"time"

	"cloud.google.com/go/logging/apiv2/loggingpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const bucketUndeletePeriod = 7 * 24 * time.Hour

type KeyChecker interface {
	CheckKey(name, member string) (string, error)
}

func (s *Service) checkKey(key string) error {
	if key == "" {
		return nil
	}
	if s.opts.Keys == nil {
		return status.Error(codes.FailedPrecondition, "Cloud KMS is unavailable.")
	}
	if _, err := s.opts.Keys.CheckKey(key, ""); err != nil {
		return status.Errorf(codes.FailedPrecondition, "Cloud KMS key %s is not usable: %s", key, err)
	}
	return nil
}

func (s *Service) bucketLocked(key, name string) (*loggingpb.LogBucket, error) {
	b := &loggingpb.LogBucket{}
	ok, err := s.getLocked(key, kindBucket, name, b)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, status.Errorf(codes.NotFound, "Bucket %s not found.", name)
	}
	return b, nil
}

func (s *Service) activeBucketLocked(key, name string) (*loggingpb.LogBucket, error) {
	b, err := s.bucketLocked(key, name)
	if err != nil {
		return nil, err
	}
	if b.LifecycleState == loggingpb.LifecycleState_DELETE_REQUESTED {
		return nil, status.Errorf(codes.FailedPrecondition, "Bucket %s is pending deletion.", name)
	}
	return b, nil
}

func (s *Service) DeleteBucket(_ context.Context, r *loggingpb.DeleteBucketRequest) (*emptypb.Empty, error) {
	key, _, id, err := parseBucketName(r.Name)
	if err != nil {
		return nil, err
	}
	if strings.HasPrefix(id, "_") {
		return nil, status.Errorf(codes.FailedPrecondition, "The %s bucket can't be deleted.", id)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	b, err := s.activeBucketLocked(key, r.Name)
	if err != nil {
		return nil, err
	}
	if b.Locked {
		return nil, status.Errorf(codes.FailedPrecondition, "Bucket %s is locked and can't be deleted.", id)
	}
	links, err := listLocked(s, key, kindLink, r.Name+"/links/", func() *loggingpb.Link { return &loggingpb.Link{} })
	if err != nil {
		return nil, err
	}
	if len(links) > 0 {
		return nil, status.Error(codes.FailedPrecondition, "This bucket is used for advanced analytics and has an active link. The link must be deleted first before deleting the bucket")
	}
	now := s.opts.Now()
	b.LifecycleState = loggingpb.LifecycleState_DELETE_REQUESTED
	b.UpdateTime = timestamppb.New(now)
	return &emptypb.Empty{}, s.changeBucketStateLocked(key, b, now.Add(bucketUndeletePeriod))
}

func (s *Service) UndeleteBucket(_ context.Context, r *loggingpb.UndeleteBucketRequest) (*emptypb.Empty, error) {
	key, _, _, err := parseBucketName(r.Name)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	b := &loggingpb.LogBucket{}
	ok, err := s.getLocked(key, kindBucket, r.Name, b)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, status.Errorf(codes.NotFound, "Bucket %s not found.", r.Name)
	}
	if b.LifecycleState != loggingpb.LifecycleState_DELETE_REQUESTED {
		return nil, status.Errorf(codes.FailedPrecondition, "Bucket %s is not pending deletion.", r.Name)
	}
	b.LifecycleState = loggingpb.LifecycleState_ACTIVE
	b.UpdateTime = timestamppb.New(s.opts.Now())
	return &emptypb.Empty{}, s.changeBucketStateLocked(key, b, time.Time{})
}

func (s *Service) changeBucketStateLocked(key string, b *loggingpb.LogBucket, purgeAt time.Time) error {
	db, err := s.db(key)
	if err != nil {
		return err
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := putConfig(tx, kindBucket, b.Name, b); err != nil {
		return err
	}
	if purgeAt.IsZero() {
		_, err = tx.Exec(`DELETE FROM logging_bucket_deletions WHERE name = ?`, b.Name)
	} else {
		_, err = tx.Exec(`INSERT INTO logging_bucket_deletions (name, purge_at) VALUES (?, ?)`, b.Name, purgeAt.UnixNano())
	}
	if err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Service) purgeBucketsLocked(db *sql.DB) error {
	cutoff := s.opts.Now().UnixNano()
	var pending bool
	if err := db.QueryRow(`SELECT EXISTS(SELECT 1 FROM logging_bucket_deletions WHERE purge_at <= ?)`, cutoff).Scan(&pending); err != nil || !pending {
		return err
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, query := range []string{
		`DELETE FROM logging_entries WHERE bucket IN (SELECT name FROM logging_bucket_deletions WHERE purge_at <= ?)`,
		`DELETE FROM logging_config WHERE EXISTS (SELECT 1 FROM logging_bucket_deletions d WHERE d.purge_at <= ?
    AND ((kind = 'bucket' AND logging_config.name = d.name) OR
    (kind IN ('view', 'link') AND substr(logging_config.name, 1, length(d.name)+1) = d.name || '/')))`,
		`DELETE FROM logging_bucket_deletions WHERE purge_at <= ?`,
	} {
		if _, err := tx.Exec(query, cutoff); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Tick applies expired bucket deletions and retention to open scopes.
func (s *Service) Tick() {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.opts.Now()
	for key, db := range s.dbs {
		if err := s.purgeBucketsLocked(db); err == nil {
			s.purgeLocked(key, now)
		}
	}
}
