package firestore

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	client "cloud.google.com/go/firestore"
	admin "cloud.google.com/go/firestore/apiv1/admin"
	"cloud.google.com/go/firestore/apiv1/admin/adminpb"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/gcp/iamcheck"
	"github.com/6cclab/stackyard/pkg/gcp/storage"
)

// The fixture in testdata/production-export is a genuine Google-made
// export (see testdata/README.txt). Its keys carry the project
// "swast-firestore", so importing into another project proves the rewrite.
func TestDockerImportProductionExport(t *testing.T) {
	if os.Getenv("STACKYARD_DOCKER_TESTS") != "1" {
		t.Skip("needs Docker: set STACKYARD_DOCKER_TESTS=1")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	store, err := storage.Open(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	const project = "my-project"
	if err := store.EnsureBucket(project, "prod-exports", "US"); err != nil {
		t.Fatal(err)
	}
	const prefix = "us-states/2021-07-02T16:04:48_70344"
	root := filepath.Join("testdata", "production-export")
	err = filepath.WalkDir(root, func(name string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(root, name)
		// The metadata file is named after the export, colon and all, in
		// the bucket; on disk it's export.overall_export_metadata, because
		// Go module zips refuse a colon in a file name.
		if rel == "export.overall_export_metadata" {
			rel = path.Base(prefix) + ".overall_export_metadata"
		}
		f, err := os.Open(name)
		if err != nil {
			return err
		}
		defer f.Close()
		return store.WriteObject("prod-exports", prefix+"/"+filepath.ToSlash(rel), "application/octet-stream", f)
	})
	if err != nil {
		t.Fatal(err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s, err := Open(t.TempDir(), Options{Runtime: &containers.Docker{}, Storage: store, ExportDelay: time.Hour,
		Tokens: iamcheck.NewTokens(nil, nil)})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	h, err := s.Handler()
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(h)
	_ = srv.Listener.Close()
	srv.Listener = ln
	srv.Config.Protocols = new(http.Protocols)
	srv.Config.Protocols.SetHTTP1(true)
	srv.Config.Protocols.SetUnencryptedHTTP2(true)
	srv.Start()
	defer srv.Close()
	t.Setenv("FIRESTORE_EMULATOR_HOST", strings.TrimPrefix(srv.URL, "http://"))

	a, err := admin.NewFirestoreAdminClient(ctx, option.WithEndpoint(srv.Listener.Addr().String()),
		option.WithoutAuthentication(), option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())))
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	const parent = "projects/" + project
	op, err := a.CreateDatabase(ctx, &adminpb.CreateDatabaseRequest{
		Parent: parent, DatabaseId: "states-db", Database: &adminpb.Database{LocationId: "nam5"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := op.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	imp, err := a.ImportDocuments(ctx, &adminpb.ImportDocumentsRequest{
		Name: parent + "/databases/states-db", InputUriPrefix: "gs://prod-exports/" + prefix,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	if err := imp.Wait(ctx); err != nil {
		t.Fatal(err)
	}

	c, err := client.NewClientWithDatabase(ctx, project, "states-db")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	docs, err := c.Collection("us-states").Documents(ctx).GetAll()
	if err != nil {
		t.Fatal(err)
	}
	if len(docs) != 50 {
		t.Fatalf("imported %d documents, want 50", len(docs))
	}
	wa, err := c.Collection("us-states").Doc("1BJuAASIM3WWpveSarLM").Get(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"name": "Washington", "post_abbr": "WA", "year": int64(1889)}
	if got := wa.Data(); !reflect.DeepEqual(got, want) {
		t.Fatalf("Washington document: got %#v, want %#v", got, want)
	}
}
