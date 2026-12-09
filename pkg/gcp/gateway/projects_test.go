package gateway

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

func TestManagedProjectLifecycle(t *testing.T) {
	stateDir := t.TempDir()
	g := New(stateDir)
	const collection = "/resource_manager/v1/projects"
	const id = "billing-project"
	const body = `{"projectId":"billing-project","name":"Billing project","labels":{"team":"finance"}}`
	req := httptest.NewRequest(http.MethodPost, collection, strings.NewReader(body))
	rec := httptest.NewRecorder()
	g.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"done":true`) {
		t.Fatalf("create project: %d %s", rec.Code, rec.Body)
	}
	rec = httptest.NewRecorder()
	g.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, collection, strings.NewReader(body)))
	if rec.Code != http.StatusConflict {
		t.Fatalf("duplicate project: %d %s", rec.Code, rec.Body)
	}
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
	g = New(stateDir)
	defer g.Close()
	if code, p := get(t, g, http.MethodGet, collection+"/"+gcplocal.ProjectNumber(id)); code != 200 || p["name"] != "Billing project" || p["lifecycleState"] != "ACTIVE" {
		t.Fatalf("read project by number after reopen: %d %v", code, p)
	}
	if code, p := get(t, g, http.MethodDelete, collection+"/"+id); code != 200 {
		t.Fatalf("delete project: %d %v", code, p)
	}
	if code, p := get(t, g, http.MethodGet, collection+"/"+id); code != 200 || p["lifecycleState"] != "DELETE_REQUESTED" {
		t.Fatalf("read deleted project: %d %v", code, p)
	}
}
