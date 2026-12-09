package gcp

import (
	"errors"
	"io"

	"github.com/6cclab/stackyard/pkg/gcp/pubsub"
	"github.com/6cclab/stackyard/pkg/gcp/storage"
)

// exportStore gives Pub/Sub's Cloud Storage subscriptions the missing-bucket
// error they look for.
type exportStore struct{ *storage.Service }

func (e exportStore) WriteObject(bucket, name, contentType string, r io.Reader) error {
	err := e.Service.WriteObject(bucket, name, contentType, r)
	if errors.Is(err, storage.ErrNotFound) {
		return pubsub.ErrNotFound
	}
	return err
}
