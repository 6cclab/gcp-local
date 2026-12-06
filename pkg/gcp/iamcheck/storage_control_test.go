package iamcheck_test

import (
	"context"
	"net/http"
	"testing"

	gcs "cloud.google.com/go/storage"
	controlclient "cloud.google.com/go/storage/control/apiv2"
	"cloud.google.com/go/storage/control/apiv2/controlpb"
	"google.golang.org/api/option"
	"google.golang.org/grpc/codes"
)

// Folder calls through the Storage Control API, over gRPC and REST, are
// checked against the bucket's policy, as the JSON API's are.
func TestStorageControlFolders(t *testing.T) {
	ctx := context.Background()
	s := newStack(t)
	s.grant(t, devProject, "projects/"+devProject, "roles/storage.admin", "user:admin@example.com")
	admin, err := gcs.NewClient(ctx, option.WithEndpoint("http://"+s.addr["storage"]+"/storage/v1/"), option.WithoutAuthentication(),
		option.WithHTTPClient(bearerClient("gcp-local:user:admin@example.com")))
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	if err := admin.Bucket("tree").Create(ctx, devProject, &gcs.BucketAttrs{
		UniformBucketLevelAccess: gcs.UniformBucketLevelAccess{Enabled: true},
		HierarchicalNamespace:    &gcs.HierarchicalNamespace{Enabled: true},
	}); err != nil {
		t.Fatal(err)
	}
	s.grant(t, devProject, "projects/_/buckets/tree", "roles/storage.folderAdmin", "user:allowed@example.com")

	grpcClient := func(token string) *controlclient.StorageControlClient {
		c, err := controlclient.NewStorageControlClient(ctx, s.opts("storage", token)...)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		return c
	}
	create := func(c *controlclient.StorageControlClient, id string) error {
		_, err := c.CreateFolder(ctx, &controlpb.CreateFolderRequest{Parent: "projects/_/buckets/tree", FolderId: id})
		return err
	}
	wantCode(t, create(grpcClient(denied), "a/"), codes.PermissionDenied, "storage.folders.create")
	if err := create(grpcClient(allowed), "a/"); err != nil {
		t.Fatalf("folder admin over gRPC: %v", err)
	}

	restClient := func(token string) *controlclient.StorageControlClient {
		c, err := controlclient.NewStorageControlRESTClient(ctx, option.WithEndpoint("http://"+s.addr["storage"]), option.WithoutAuthentication(),
			option.WithHTTPClient(bearerClient(token)))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		return c
	}
	list := func(c *controlclient.StorageControlClient) error {
		_, err := c.ListFolders(ctx, &controlpb.ListFoldersRequest{Parent: "projects/_/buckets/tree"}).Next()
		return err
	}
	if err := list(restClient(denied)); err == nil {
		t.Fatal("denied identity listed folders over REST")
	}
	if err := list(restClient(allowed)); err != nil {
		t.Fatalf("folder admin over REST: %v", err)
	}
}

// bearerClient sends token as the bearer token of every request ("" sends none).
func bearerClient(token string) *http.Client {
	return &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		return http.DefaultTransport.RoundTrip(r)
	})}
}
