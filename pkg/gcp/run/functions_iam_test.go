package run

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"

	"cloud.google.com/go/iam/apiv1/iampb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// functionsIAM stands in for Cloud Functions' IAM: it holds the policy of
// the service one function runs as.
type functionsIAM struct {
	iampb.UnimplementedIAMPolicyServer
	mu     sync.Mutex
	policy *iampb.Policy
}

const functionService = "projects/my-project/locations/europe-west1/services/onorder"

func (f *functionsIAM) SetIamPolicy(_ context.Context, r *iampb.SetIamPolicyRequest) (*iampb.Policy, error) {
	if r.Resource != functionService {
		return nil, status.Error(codes.NotFound, "no function")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.policy = r.Policy
	return r.Policy, nil
}

func (f *functionsIAM) GetIamPolicy(_ context.Context, r *iampb.GetIamPolicyRequest) (*iampb.Policy, error) {
	if r.Resource != functionService {
		return nil, status.Error(codes.NotFound, "no function")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.policy, nil
}

// firebase-tools sets a function's invoker on its Cloud Run service through
// the v1 API's paths. gcp-local's functions don't create Run services, so
// Run hands their policy to Cloud Functions; its own services keep theirs.
func TestV1IAMAndFunctionServices(t *testing.T) {
	fns := &functionsIAM{}
	e := newEnvWith(t, func(o *Options) { o.Functions = fns })
	s := e.create("web", webService("example.com/web:1"))
	post := func(path, body string) (int, map[string]any) {
		res, err := http.Post(e.srv.URL+path, "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var out map[string]any
		json.NewDecoder(res.Body).Decode(&out)
		return res.StatusCode, out
	}
	invoker := `{"policy":{"bindings":[{"role":"roles/run.invoker","members":["allUsers"]}],"etag":"","version":3},"updateMask":"bindings,etag,version"}`

	if code, body := post("/v1/"+functionService+":setIamPolicy", invoker); code != 200 || fns.policy == nil || fns.policy.Bindings[0].Members[0] != "allUsers" {
		t.Errorf("function's service: %d %v %v", code, body, fns.policy)
	}
	if code, body := post("/v1/"+s.Name+":setIamPolicy", invoker); code != 200 {
		t.Errorf("Run's own service: %d %v", code, body)
	}
	if got, err := e.services.GetIamPolicy(context.Background(), &iampb.GetIamPolicyRequest{Resource: s.Name}); err != nil || len(got.Bindings) != 1 {
		t.Errorf("kept by Run: %v %v", got, err)
	}
	if code, _ := post("/v1/projects/my-project/locations/europe-west1/services/nobody:setIamPolicy", invoker); code != 404 {
		t.Errorf("neither: %d", code)
	}
	if code, body := post("/v1/"+functionService+":testIamPermissions", `{"permissions":["run.routes.invoke"]}`); code != 200 || body["permissions"] == nil {
		t.Errorf("test permissions: %d %v", code, body)
	}
}
