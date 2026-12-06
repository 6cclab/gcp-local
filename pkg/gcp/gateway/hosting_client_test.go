package gateway

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"google.golang.org/api/firebasehosting/v1beta1"
	"google.golang.org/api/option"
)

func TestFirebaseHostingClient(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	g := New(dir)
	defer g.Close()
	g.MountFirebaseHosting(func() time.Time { return now }, nil)
	srv := httptest.NewServer(g)
	defer srv.Close()
	ctx := context.Background()
	api, err := firebasehosting.NewService(ctx, option.WithEndpoint(srv.URL+"/firebasehosting/"), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	const project = "projects/my-project"
	sites := api.Projects.Sites
	site, err := sites.Create(project, &firebasehosting.Site{}).SiteId("custom-site").Do()
	if err != nil {
		t.Fatal(err)
	}
	v, err := sites.Versions.Create(site.Name, &firebasehosting.Version{Status: "CREATED"}).Do()
	if err != nil {
		t.Fatal(err)
	}
	var zipped bytes.Buffer
	z := gzip.NewWriter(&zipped)
	fmt.Fprint(z, "hosting content")
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	hash := fmt.Sprintf("%x", sha256.Sum256(zipped.Bytes()))
	pop, err := api.Sites.Versions.PopulateFiles(v.Name, &firebasehosting.PopulateVersionFilesRequest{Files: map[string]string{"/index.html": hash}}).Do()
	if err != nil || len(pop.UploadRequiredHashes) != 1 || pop.UploadRequiredHashes[0] != hash {
		t.Fatalf("populate: %v %v", pop, err)
	}
	if _, err := api.Sites.Versions.Patch(v.Name, &firebasehosting.Version{Status: "FINALIZED"}).Do(); err == nil {
		t.Fatal("finalized before upload")
	}
	res, err := http.Post(pop.UploadUrl+"/"+hash, "application/octet-stream", &zipped)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("upload: %s", res.Status)
	}
	v, err = api.Sites.Versions.Patch(v.Name, &firebasehosting.Version{Status: "FINALIZED", Config: &firebasehosting.ServingConfig{
		Headers: []*firebasehosting.Header{{Glob: "**", Headers: map[string]string{"X-Hosting": "configured"}}},
	}}).UpdateMask("status,config").Do()
	if err != nil {
		t.Fatal(err)
	}
	const live = "/channels/live"
	release, err := sites.Channels.Releases.Create(site.Name+live, &firebasehosting.Release{Message: "first"}).VersionName(v.Name).Do()
	if err != nil || release.Version.Name != v.Name || release.ReleaseTime != now.Format(time.RFC3339) {
		t.Fatalf("release: %v %v", release, err)
	}
	if _, err := sites.Channels.Create(site.Name, &firebasehosting.Channel{Ttl: "3600s"}).ChannelId("preview").Do(); err != nil {
		t.Fatal(err)
	}
	if _, err := sites.Channels.Releases.Create(site.Name+"/channels/preview", &firebasehosting.Release{}).VersionName(v.Name).Do(); err != nil {
		t.Fatal(err)
	}
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
	reopened := New(dir)
	defer reopened.Close()
	reopened.MountFirebaseHosting(func() time.Time { return now }, nil)
	for _, host := range []string{"custom-site.web.app.localhost", "custom-site--preview.web.app.localhost"} {
		req := httptest.NewRequest("GET", "/", nil)
		req.Host = host
		w := httptest.NewRecorder()
		reopened.WithHosting(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "console is on the gateway's own host", http.StatusTeapot)
		})).ServeHTTP(w, req)
		got, err := io.ReadAll(w.Result().Body)
		if err != nil || w.Code != 200 || !strings.Contains(string(got), "hosting content") || w.Header().Get("X-Hosting") != "configured" {
			t.Errorf("%s: %d %q %v", host, w.Code, got, err)
		}
	}
}
