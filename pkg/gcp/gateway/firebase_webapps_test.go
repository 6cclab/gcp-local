package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

func send(t *testing.T, h http.Handler, method, path, body string) (int, map[string]any) {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("%s %s: %v: %s", method, path, err, rec.Body)
	}
	return rec.Code, out
}

// The calls google_firebase_web_app makes, with the default deletion policy.
func TestFirebaseWebApps(t *testing.T) {
	g := New(t.TempDir())
	t.Cleanup(func() { g.Close() })
	g.Mount("firebase", g.FirebaseHandler())
	const base = "/firebase/v1beta1/projects/my-project/webApps"

	code, op := send(t, g, "POST", base, `{"displayName":"dev Web App"}`)
	created, _ := op["response"].(map[string]any)
	appID, _ := created["appId"].(string)
	if code != 200 || op["done"] != true || created["displayName"] != "dev Web App" || created["apiKeyId"] == "" ||
		!strings.HasPrefix(appID, "1:"+gcplocal.ProjectNumber("my-project")+":web:") || created["name"] != "projects/my-project/webApps/"+appID {
		t.Fatalf("create: %d %v", code, op)
	}

	code, app := get(t, g, "GET", base+"/"+appID)
	if code != 200 || app["appId"] != appID || app["state"] != "ACTIVE" || app["projectId"] != "my-project" {
		t.Fatalf("get: %d %v", code, app)
	}
	code, list := get(t, g, "GET", base)
	if apps, _ := list["apps"].([]any); code != 200 || len(apps) != 1 {
		t.Fatalf("list: %d %v", code, list)
	}
	code, config := get(t, g, "GET", base+"/"+appID+"/config")
	_, again := get(t, g, "GET", base+"/"+appID+"/config")
	key, _ := config["apiKey"].(string)
	if code != 200 || config["appId"] != appID || len(key) != 39 || again["apiKey"] != key {
		t.Fatalf("config: %d %v", code, config)
	}

	code, patched := send(t, g, "PATCH", base+"/"+appID+"?updateMask=displayName", `{"displayName":"renamed"}`)
	if code != 200 || patched["displayName"] != "renamed" || patched["apiKeyId"] != created["apiKeyId"] {
		t.Fatalf("patch: %d %v", code, patched)
	}
	if code, _ := send(t, g, "PATCH", base+"/"+appID+"?updateMask=appId", `{}`); code != 400 {
		t.Fatalf("patch of appId: %d", code)
	}

	// Without immediate, a removed app waits 30 days and can come back.
	if code, op := send(t, g, "POST", base+"/"+appID+":remove", `{}`); code != 200 || op["done"] != true {
		t.Fatalf("remove: %d %v", code, op)
	}
	if code, _ := get(t, g, "GET", base+"/"+appID); code != 404 {
		t.Fatalf("get after remove: %d", code)
	}
	if code, list := get(t, g, "GET", base+"?showDeleted=true"); code != 200 || list["apps"] == nil {
		t.Fatalf("list with deleted: %d %v", code, list)
	}
	if code, _ := send(t, g, "POST", base+"/"+appID+":undelete", `{}`); code != 200 {
		t.Fatalf("undelete: %d", code)
	}
	if code, _ := send(t, g, "POST", base+"/"+appID+":remove", `{"immediate":true}`); code != 200 {
		t.Fatalf("remove immediately: %d", code)
	}
	if code, list := get(t, g, "GET", base+"?showDeleted=true"); code != 200 || list["apps"] != nil {
		t.Fatalf("list after immediate removal: %d %v", code, list)
	}
	if code, _ := send(t, g, "POST", base+"/"+appID+":remove", `{}`); code != 404 {
		t.Fatalf("remove of a missing app: %d", code)
	}
	if code, _ := send(t, g, "POST", base+"/"+appID+":remove", `{"allowMissing":true}`); code != 200 {
		t.Fatalf("remove of a missing app, allowed: %d", code)
	}
}
