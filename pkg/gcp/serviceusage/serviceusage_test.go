package serviceusage

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	serviceusage "cloud.google.com/go/serviceusage/apiv1"
	"cloud.google.com/go/serviceusage/apiv1/serviceusagepb"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

func TestServiceStates(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	open := func() (*Service, *serviceusage.Client, func()) {
		s := Open(dir)
		h, err := s.Handler()
		if err != nil {
			t.Fatal(err)
		}
		srv := httptest.NewServer(h)
		c, err := serviceusage.NewRESTClient(ctx, option.WithEndpoint(srv.URL), option.WithoutAuthentication())
		if err != nil {
			t.Fatal(err)
		}
		return s, c, func() { c.Close(); srv.Close(); s.Close() }
	}
	_, c, closeAll := open()
	number := gcplocal.ProjectNumber("my-project")

	// A service is disabled until enabled.
	svc, err := c.GetService(ctx, &serviceusagepb.GetServiceRequest{Name: "projects/my-project/services/run.googleapis.com"})
	if err != nil || svc.State != serviceusagepb.State_DISABLED || svc.Name != "projects/"+number+"/services/run.googleapis.com" {
		t.Fatalf("before enabling: %v %v", svc, err)
	}

	op, err := c.BatchEnableServices(ctx, &serviceusagepb.BatchEnableServicesRequest{Parent: "projects/my-project", ServiceIds: []string{"run.googleapis.com", "pubsub.googleapis.com"}})
	if err != nil {
		t.Fatal(err)
	}
	res, err := op.Wait(ctx)
	if err != nil || len(res.Services) != 2 {
		t.Fatalf("batch enable: %v %v", res, err)
	}
	dop, err := c.DisableService(ctx, &serviceusagepb.DisableServiceRequest{Name: "projects/my-project/services/pubsub.googleapis.com"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dop.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	closeAll()

	// States last across a restart, and the project number works as well
	// as the ID.
	_, c, closeAll = open()
	defer closeAll()
	enabled := func(parent string) []string {
		var names []string
		it := c.ListServices(ctx, &serviceusagepb.ListServicesRequest{Parent: parent, Filter: "state:ENABLED"})
		for {
			s, err := it.Next()
			if err == iterator.Done {
				return names
			}
			if err != nil {
				t.Fatal(err)
			}
			names = append(names, s.Config.Name)
		}
	}
	for _, parent := range []string{"projects/my-project", "projects/" + number} {
		if got := enabled(parent); len(got) != len(strings.Fields(defaultServices))+3 || !slices.Contains(got, "run.googleapis.com") || !slices.Contains(got, "artifactregistry.googleapis.com") {
			t.Errorf("enabled in %s: %v", parent, got)
		}
	}
	bg, err := c.BatchGetServices(ctx, &serviceusagepb.BatchGetServicesRequest{Parent: "projects/my-project", Names: []string{
		"projects/my-project/services/run.googleapis.com", "projects/my-project/services/pubsub.googleapis.com"}})
	if err != nil || bg.Services[0].State != serviceusagepb.State_ENABLED || bg.Services[1].State != serviceusagepb.State_DISABLED {
		t.Errorf("batch get: %v %v", bg, err)
	}

	// A name that isn't a service is refused, as Google refuses unknown ones.
	_, err = c.GetService(ctx, &serviceusagepb.GetServiceRequest{Name: "projects/my-project/services/not a service"})
	var ae *googleapi.Error
	if !errors.As(err, &ae) || ae.Code != 403 {
		t.Errorf("bad service name: %v", err)
	}
	if _, err := c.GetService(ctx, &serviceusagepb.GetServiceRequest{Name: "folders/my-project/services/run.googleapis.com"}); !errors.As(err, &ae) || ae.Code != 400 {
		t.Errorf("a folder: %v", err)
	}
	if _, err := c.GetService(ctx, &serviceusagepb.GetServiceRequest{Name: "projects/999/services/run.googleapis.com"}); !errors.As(err, &ae) || ae.Code != 403 {
		t.Errorf("unknown project number: %v", err)
	}
}

// firebase-tools names an API by its endpoint's host, so pointed at
// gcp-local it asks about localhost: always enabled.
func TestLocalHostIsEnabled(t *testing.T) {
	ctx := context.Background()
	s := Open(t.TempDir())
	t.Cleanup(func() { s.Close() })
	for _, host := range []string{"localhost", "127.0.0.1"} {
		svc, err := s.GetService(ctx, &serviceusagepb.GetServiceRequest{Name: "projects/my-project/services/" + host})
		if err != nil || svc.State != serviceusagepb.State_ENABLED {
			t.Errorf("%s: %v %v", host, svc, err)
		}
	}
	if _, err := s.GetService(ctx, &serviceusagepb.GetServiceRequest{Name: "projects/my-project/services/not a host"}); err == nil {
		t.Error("a name that isn't a service is refused")
	}
}

// v1beta1's generateServiceIdentity, which firebase-tools calls for the
// Pub/Sub and Eventarc agents, names the agent as Google does.
func TestGenerateServiceIdentity(t *testing.T) {
	dir := t.TempDir()
	db, err := gcplocal.OpenProjectDB(dir, "my-project") // a project number resolves once the project has state
	if err != nil {
		t.Fatal(err)
	}
	db.Close()
	s := Open(dir)
	t.Cleanup(func() { s.Close() })
	h, err := s.Handler()
	if err != nil {
		t.Fatal(err)
	}
	number := gcplocal.ProjectNumber("my-project")
	post := func(path string) (int, map[string]any) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("POST", path, nil))
		var body map[string]any
		json.Unmarshal(rec.Body.Bytes(), &body)
		return rec.Code, body
	}
	code, op := post("/v1beta1/projects/" + number + "/services/pubsub.googleapis.com:generateServiceIdentity")
	res, _ := op["response"].(map[string]any)
	if code != 200 || op["done"] != true || res["email"] != "service-"+number+"@gcp-sa-pubsub.iam.gserviceaccount.com" {
		t.Errorf("%d %v", code, op)
	}
	if code, _ := post("/v1beta1/projects/123456789012/services/pubsub.googleapis.com:generateServiceIdentity"); code != 403 {
		t.Errorf("unknown project: %d", code)
	}
}
