package storage

import (
	"errors"
	"io"
	"net/http"
)

// Helpers for other local-stack services (Cloud Functions reads source
// archives from buckets) that don't go through HTTP.

// ErrNotFound is returned by ReadObject when the bucket or object doesn't exist.
var ErrNotFound = errors.New("not found")

// ReadObject opens an object's data. generation 0 means the live one. It
// returns the generation it opened.
func (s *Service) ReadObject(bucket, name string, generation int64) (io.ReadCloser, int64, error) {
	o, f, err := s.OpenObject(bucket, name, generation, conditions{})
	if err != nil {
		if ae := asAPIError(err); ae.Code == http.StatusNotFound {
			return nil, 0, ErrNotFound
		}
		return nil, 0, err
	}
	return f, o.Generation, nil
}

// EnsureBucket creates a bucket in project unless it exists already.
func (s *Service) EnsureBucket(project, bucket, location string) error {
	s.mu.Lock()
	_, exists := s.buckets[bucket]
	s.mu.Unlock()
	if exists {
		return nil
	}
	_, err := s.InsertBucket(project, bucketInsert{Name: bucket, Location: location})
	if err != nil && asAPIError(err).Code == http.StatusConflict {
		return nil // created meanwhile
	}
	return err
}
