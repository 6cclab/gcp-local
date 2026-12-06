package gateway

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"reflect"
	"testing"
)

func TestFirebaseDatabaseRulesReachTheEmulator(t *testing.T) {
	g := New(t.TempDir())
	defer g.Close()
	g.Mount("firebasedatabase", g.FirebaseDatabaseHandler())
	g.Mount("database_rules", g.FirebaseDatabaseRulesHandler())
	var applied []string
	var refuse error
	g.SetDatabaseRules(func(instance string, rules json.RawMessage) error {
		applied = append(applied, instance+" "+string(rules))
		return refuse
	})
	request := func(method, path, body string, want int) {
		t.Helper()
		res := httptest.NewRecorder()
		g.ServeHTTP(res, httptest.NewRequest(method, path, bytes.NewBufferString(body)))
		if res.Code != want {
			t.Fatalf("%s %s: %d %s", method, path, res.Code, res.Body.String())
		}
	}
	request("GET", "/firebasedatabase/v1beta/projects/my-project/locations/-/instances/custom-db", "", 200)
	const put = "/database_rules/?ns=custom-db/.settings/rules.json"

	request("PUT", put+"?dryRun=true", `"{\"rules\":{\".write\":true}}"`, 200)
	if len(applied) != 0 {
		t.Fatalf("a dry run applied rules: %v", applied)
	}
	request("PUT", put, `"{\"rules\":{\".write\":false}}"`, 200)
	if want := []string{`custom-db {"rules":{".write":false}}`}; !reflect.DeepEqual(applied, want) {
		t.Fatalf("applied %v, want %v", applied, want)
	}

	// Rules the emulator refuses aren't kept.
	refuse = errors.New("rules don't parse")
	request("PUT", put, `"{\"rules\":{\".write\":true}}"`, 400)
	res := httptest.NewRecorder()
	g.ServeHTTP(res, httptest.NewRequest("GET", "/database_rules/.settings/rules.json?ns=custom-db", nil))
	if got := res.Body.String(); !bytes.Contains(res.Body.Bytes(), []byte(`".write":false`)) {
		t.Errorf("stored rules after a refused deploy: %s", got)
	}

	instances := g.DatabaseInstances()
	if len(instances) != 2 || instances[0].Name != "custom-db" || instances[1].Name != "my-project" {
		t.Fatalf("instances: %+v", instances)
	}
	if got := string(instances[0].Rules); got != `{"rules":{".write":false}}` {
		t.Errorf("custom-db rules: %s", got)
	}
	if len(instances[1].Rules) != 0 {
		t.Errorf("the default instance has rules: %s", instances[1].Rules)
	}
}
