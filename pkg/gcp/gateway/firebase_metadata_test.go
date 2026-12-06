package gateway

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"testing"
)

func TestFirebaseDatabaseRules(t *testing.T) {
	g := New(t.TempDir())
	defer g.Close()
	g.Mount("firebasedatabase", g.FirebaseDatabaseHandler())
	g.Mount("database_rules", g.FirebaseDatabaseRulesHandler())
	request := func(method, path, body string, want int) []byte {
		t.Helper()
		res := httptest.NewRecorder()
		g.ServeHTTP(res, httptest.NewRequest(method, path, bytes.NewBufferString(body)))
		if res.Code != want {
			t.Fatalf("%s %s: %d %s", method, path, res.Code, res.Body.String())
		}
		return res.Body.Bytes()
	}
	request("GET", "/firebasedatabase/v1beta/projects/my-project/locations/-/instances/custom-db", "", 200)
	const settings = "/database_rules/.settings/rules.json?ns=custom-db"
	request("PUT", "/database_rules/?ns=custom-db/.settings/rules.json?dryRun=true", `"{\"rules\":{\".write\":true}}"`, 200)
	request("GET", settings, "", 404)
	request("PUT", "/database_rules/?ns=custom-db/.settings/rules.json", `"{\"rules\":{\".write\":false}}"`, 200)
	var rules struct{ Rules map[string]bool }
	if err := json.Unmarshal(request("GET", settings, "", 200), &rules); err != nil || len(rules.Rules) != 1 || rules.Rules[".write"] {
		t.Fatalf("stored rules: %v %v", rules, err)
	}
}

func TestFirebaseExtensionsInstances(t *testing.T) {
	g := New(t.TempDir())
	defer g.Close()
	g.Mount("extensions", g.FirebaseExtensionsHandler())
	post := func(path, body string, want int) {
		t.Helper()
		res := httptest.NewRecorder()
		g.ServeHTTP(res, httptest.NewRequest("POST", path, bytes.NewBufferString(body)))
		if res.Code != want {
			t.Fatalf("%s: %d %s", path, res.Code, res.Body.String())
		}
	}
	const root = "/extensions/v1beta/projects/my-project"
	const body = `{"name":"projects/my-project/instances/example","config":{"extensionRef":"publisher/example","extensionVersion":"1.2.3","params":{"key":"value"}}}`
	post(root+"/instances?validateOnly=true", body, 200)
	if _, got := get(t, g, "GET", root+"/instances"); len(got) != 0 {
		t.Fatalf("validateOnly created an instance: %v", got)
	}
	post(root+"/instances", body, 200)
	post(root+"/instances", body, 409)
	if code, got := get(t, g, "GET", root+"/operations/install-example"); code != 200 || got["done"] != true {
		t.Fatalf("operation: %d %v", code, got)
	}
	if code, got := get(t, g, "GET", root+"/instances"); code != 200 || len(got["instances"].([]any)) != 1 {
		t.Fatalf("instances: %d %v", code, got)
	}
}
