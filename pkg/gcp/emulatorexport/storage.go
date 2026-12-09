package emulatorexport

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/6cclab/stackyard/pkg/gcp/storage"
)

const MetadataSuffix = ".overall_export_metadata"

// Storage is the local Cloud Storage service used by managed transfers.
type Storage interface {
	ObjectNames(bucket, prefix string) ([]string, error)
	ReadObject(bucket, name string, generation int64) (io.ReadCloser, int64, error)
	WriteObject(bucket, name, contentType string, r io.Reader) error
}

// ParseURI splits a local gs:// URI into a bucket and object prefix.
func ParseURI(uri string) (bucket, prefix string, err error) {
	rest, ok := strings.CutPrefix(uri, "gs://")
	bucket, prefix, _ = strings.Cut(strings.TrimRight(rest, "/"), "/")
	if !ok || bucket == "" || strings.ContainsAny(bucket, "?#\\") ||
		prefix != "" && (!fs.ValidPath(prefix) || strings.ContainsAny(prefix, "?#\\")) {
		return "", "", status.Errorf(codes.InvalidArgument, "Invalid Cloud Storage URI %q.", uri)
	}
	return bucket, prefix, nil
}

// Upload copies the export directory to its gs:// prefix.
func Upload(store Storage, root, bucket, prefix string) error {
	metadata := path.Base(prefix) + MetadataSuffix
	upload := func(filename, relative string) error {
		f, err := os.Open(filename)
		if err != nil {
			return err
		}
		defer f.Close()
		return store.WriteObject(bucket, path.Join(prefix, relative), "application/octet-stream", f)
	}
	// Publish metadata last so clients can detect an incomplete export.
	err := filepath.WalkDir(root, func(filename string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(root, filename)
		if err != nil || rel == metadata {
			return err
		}
		return upload(filename, filepath.ToSlash(rel))
	})
	if err == nil {
		err = upload(filepath.Join(root, metadata), metadata)
	}
	if errors.Is(err, storage.ErrNotFound) {
		return status.Errorf(codes.NotFound, "Bucket %s does not exist.", bucket)
	}
	return err
}

// Download retrieves the export and returns the local metadata filename.
func Download(store Storage, uri, dir string) (string, error) {
	bucket, prefix, err := ParseURI(uri)
	if err != nil {
		return "", err
	}
	if prefix == "" {
		return "", status.Error(codes.InvalidArgument, "An import URI needs an export prefix or metadata object.")
	}
	metadata := path.Base(prefix) + MetadataSuffix
	if strings.HasSuffix(prefix, MetadataSuffix) {
		metadata, prefix = path.Base(prefix), path.Dir(prefix)
		if prefix == "." {
			prefix = ""
		}
	}
	if prefix != "" {
		prefix += "/"
	}
	names, err := store.ObjectNames(bucket, prefix)
	if err != nil {
		return "", err
	}
	if !slices.Contains(names, prefix+metadata) {
		return "", status.Errorf(codes.NotFound, "No export metadata at %s.", uri)
	}
	// The emulator resolves shard paths relative to the export directory.
	root := filepath.Join(dir, strings.TrimSuffix(metadata, MetadataSuffix))
	for _, name := range names {
		rel := strings.TrimPrefix(name, prefix)
		if !fs.ValidPath(rel) || rel == "." || strings.Contains(rel, "\\") ||
			rel != metadata && strings.HasSuffix(rel, MetadataSuffix) {
			continue
		}
		if err := downloadObject(store, bucket, name, filepath.Join(root, filepath.FromSlash(rel))); err != nil {
			return "", err
		}
	}
	return filepath.Join(root, metadata), nil
}

func downloadObject(store Storage, bucket, name, filename string) error {
	r, _, err := store.ReadObject(bucket, name, 0)
	if err != nil {
		return err
	}
	defer r.Close()
	if err := os.MkdirAll(filepath.Dir(filename), 0o755); err != nil {
		return err
	}
	f, err := os.Create(filename)
	if err != nil {
		return err
	}
	_, err = io.Copy(f, r)
	return errors.Join(err, f.Close())
}
