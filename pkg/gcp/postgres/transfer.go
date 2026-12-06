package postgres

import (
	"compress/gzip"
	"errors"
	"io"
	"os"
	"strings"
)

func ImportObject(store ObjectStore, bucket, object string, load func(io.Reader) error) error {
	file, _, err := store.ReadObject(bucket, object, 0)
	if err != nil {
		return err
	}
	defer file.Close()
	if !strings.HasSuffix(object, ".gz") {
		return load(file)
	}
	zipped, err := gzip.NewReader(file)
	if err != nil {
		return err
	}
	defer zipped.Close()
	return load(zipped)
}

func ExportObject(store ObjectStore, dir, bucket, object, contentType string, dump func(io.Writer) error) error {
	file, err := os.CreateTemp(dir, "sql-export-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	defer file.Close()
	if strings.HasSuffix(object, ".gz") {
		contentType = "application/gzip"
		zipped := gzip.NewWriter(file)
		err = errors.Join(dump(zipped), zipped.Close())
	} else {
		err = dump(file)
	}
	if err != nil {
		return err
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return err
	}
	return store.WriteObject(bucket, object, contentType, file)
}
