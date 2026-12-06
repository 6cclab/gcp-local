package database

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestEnsureJar(t *testing.T) {
	body := []byte("not really a jar")
	sum := sha256.Sum256(body)
	sha := hex.EncodeToString(sum[:])
	var served atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		served.Add(1)
		if r.URL.Path == "/missing.jar" {
			http.NotFound(w, r)
			return
		}
		w.Write(body)
	}))
	defer srv.Close()
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "cache")

	name, err := ensureJar(ctx, srv.Client(), dir, srv.URL+"/a.jar", sha)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, name)); string(got) != string(body) {
		t.Errorf("jar holds %q", got)
	}
	// A jar that's there and matches isn't downloaded again.
	if _, err := ensureJar(ctx, srv.Client(), dir, srv.URL+"/a.jar", sha); err != nil || served.Load() != 1 {
		t.Errorf("second call: err %v, %d downloads", err, served.Load())
	}
	// One that doesn't match is replaced.
	os.WriteFile(filepath.Join(dir, name), []byte("damaged"), 0o644)
	if _, err := ensureJar(ctx, srv.Client(), dir, srv.URL+"/a.jar", sha); err != nil || served.Load() != 2 {
		t.Errorf("after damage: err %v, %d downloads", err, served.Load())
	}
	if got, _ := os.ReadFile(filepath.Join(dir, name)); string(got) != string(body) {
		t.Errorf("damaged jar wasn't replaced: %q", got)
	}
}

func TestEnsureJarRefusesAWrongFile(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/missing.jar" {
			http.NotFound(w, r)
			return
		}
		w.Write([]byte("something else"))
	}))
	defer srv.Close()
	for path, want := range map[string]string{"/a.jar": "checksum", "/missing.jar": "404"} {
		dir := t.TempDir()
		_, err := ensureJar(context.Background(), srv.Client(), dir, srv.URL+path, strings.Repeat("0", 64))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want one mentioning %q", path, err, want)
		}
		if entries, _ := os.ReadDir(dir); len(entries) != 0 {
			t.Errorf("%s left %d files behind", path, len(entries))
		}
	}
}
