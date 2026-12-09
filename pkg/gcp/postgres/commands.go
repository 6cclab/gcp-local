// Package postgres contains PostgreSQL tooling shared by the database services.
package postgres

import (
	"context"
	"errors"
	"io"
	"strings"

	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/containers/dbserver"
)

type StreamRuntime interface {
	ExecStream(context.Context, string, io.Reader, io.Writer, ...string) error
}

type ObjectStore interface {
	ReadObject(bucket, name string, generation int64) (io.ReadCloser, int64, error)
	WriteObject(bucket, name, contentType string, r io.Reader) error
}

func Exec(ctx context.Context, runtime containers.Runtime, container string, in io.Reader, out io.Writer, args ...string) error {
	rt, ok := runtime.(StreamRuntime)
	if !ok {
		return errors.New("the container runtime does not support database commands")
	}
	return rt.ExecStream(ctx, container, in, out, args...)
}

func Command(user, tool string, args ...string) []string {
	return append([]string{"gosu", "postgres", tool, "-U", user}, args...)
}

func Database(name string) string {
	return "dbname=" + dbserver.QuoteConnValue(name)
}

func ObjectPath(uri string) (bucket, object string, ok bool) {
	path, valid := strings.CutPrefix(uri, "gs://")
	bucket, object, ok = strings.Cut(path, "/")
	return bucket, object, valid && ok && bucket != "" && object != ""
}

// IntegerFlag is a supported PostgreSQL integer setting and its range.
type IntegerFlag struct {
	Name     string
	Min, Max int64
	Restart  bool
}

func IntegerFlags() []IntegerFlag {
	return []IntegerFlag{
		{"max_connections", 14, 262143, true},
		{"log_min_duration_statement", -1, 2147483647, false},
		{"work_mem", 64, 2147483647, false},
	}
}
