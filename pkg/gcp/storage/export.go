package storage

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
)

// Helpers for other gcp-local services (Cloud Functions reads source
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

// Website returns a bucket's website settings: the object served for a path
// ending in / (mainPageSuffix), and for a missing object (notFoundPage).
func (s *Service) Website(bucket string) (mainPage, notFound string, err error) {
	b, err := s.GetBucket(bucket, conditions{})
	if err != nil {
		if ae := asAPIError(err); ae.Code == http.StatusNotFound {
			return "", "", ErrNotFound
		}
		return "", "", err
	}
	var w struct {
		MainPageSuffix string `json:"mainPageSuffix"`
		NotFoundPage   string `json:"notFoundPage"`
	}
	if raw, ok := b.Extra["website"]; ok {
		json.Unmarshal(raw, &w)
	}
	return w.MainPageSuffix, w.NotFoundPage, nil
}

// WriteObject writes an object's data, replacing the live generation
// without keeping it (no soft-deleted or noncurrent copy).
func (s *Service) WriteObject(bucket, name, contentType string, r io.Reader) error {
	_, err := s.PutObject(objectWrite{Bucket: bucket, Name: name, Attrs: objectAttrs{ContentType: contentType}, InPlace: true}, r)
	if err != nil {
		if ae := asAPIError(err); ae.Code == http.StatusNotFound {
			return ErrNotFound
		}
	}
	return err
}

// BucketDirectory returns the directory holding a bucket's generation files.
func (s *Service) BucketDirectory(bucket string) (string, error) {
	b, err := s.GetBucket(bucket, conditions{})
	if err != nil {
		return "", err
	}
	return s.bucketDir(b.Project, bucket), nil
}
