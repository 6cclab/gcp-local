package functions

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"cloud.google.com/go/functions/apiv2/functionspb"
	"cloud.google.com/go/iam/apiv1/iampb"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/iterator"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

// What firebase-tools needs from the Functions API to deploy.
func TestFirebaseDeploy(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	src := e.upload(map[string]string{"index.js": "exports.onOrder = () => {}"})

	// A camelCase ID, as Firebase names functions. Its Cloud Run service is
	// the name lowercased; the URL keeps the ID.
	f := e.deploy("onOrder", httpFunction(src))
	if f.ServiceConfig.Service != parent+"/services/onorder" || f.ServiceConfig.Revision != "onorder-00001-lcl" ||
		!strings.HasSuffix(f.ServiceConfig.Uri, "/my-project/europe-west1/onOrder") {
		t.Errorf("service: %v", f.ServiceConfig)
	}
	if code, got := e.call("GET", "/my-project/europe-west1/onOrder", ""); code != 200 || got.Env["K_SERVICE"] != "onorder" {
		t.Errorf("call: %d %v", code, got.Env)
	}
	// Another function can't run as the same service.
	if _, err := e.client.CreateFunction(ctx, &functionspb.CreateFunctionRequest{Parent: parent, FunctionId: "onorder", Function: httpFunction(src)}); httpCode(err) != 409 {
		t.Errorf("same service: %v", err)
	}

	// Every function is 2nd gen.
	count := func(filter string) (int, error) {
		it := e.client.ListFunctions(ctx, &functionspb.ListFunctionsRequest{Parent: "projects/my-project/locations/-", Filter: filter})
		n := 0
		for {
			_, err := it.Next()
			if err == iterator.Done {
				return n, nil
			}
			if err != nil {
				return n, err
			}
			n++
		}
	}
	if n, err := count(`environment="GEN_2"`); n != 1 || err != nil {
		t.Errorf("GEN_2: %d %v", n, err)
	}
	if n, err := count(`environment = "GEN_1"`); n != 0 || err != nil {
		t.Errorf("GEN_1: %d %v", n, err)
	}
	if _, err := count(`state="ACTIVE"`); httpCode(err) != 501 {
		t.Errorf("other filter: %v", err)
	}
	// The 1st-gen API lists none; anything else there isn't emulated.
	for path, want := range map[string]int{"/v1/projects/my-project/locations/-/functions": 200, "/v1/projects/my-project/locations/europe-west1/functions/x:call": 501} {
		method := "GET"
		if want == 501 {
			method = "POST"
		}
		req, _ := http.NewRequest(method, e.srv.URL+path, nil)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode != want || res.Header.Get("Content-Type") != "application/json; charset=UTF-8" || (want == 200 && strings.TrimSpace(string(body)) != "{}") {
			t.Errorf("%s %s: %d %s", method, path, res.StatusCode, body)
		}
	}

	// firebase-tools' update mask names the function, and Direct VPC
	// fields newer than gcp-local's protos.
	f.ServiceConfig.EnvironmentVariables = map[string]string{"GREETING": "hello"}
	op, err := e.client.UpdateFunction(ctx, &functionspb.UpdateFunctionRequest{Function: f, UpdateMask: &fieldmaskpb.FieldMask{
		Paths: []string{"name", "service_config.environment_variables", "service_config.direct_vpc_network_interface", "service_config.direct_vpc_egress"}}})
	if err != nil {
		t.Fatal(err)
	}
	e.wait(op.Name())
	if _, got := e.call("GET", "/my-project/europe-west1/onOrder", ""); got.Env["GREETING"] != "hello" {
		t.Errorf("after update: %v", got.Env)
	}
	if _, err := e.client.UpdateFunction(ctx, &functionspb.UpdateFunctionRequest{Function: f, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"service_config.no_such_field"}}}); httpCode(err) != 400 {
		t.Errorf("unknown field: %v", err)
	}

	// Cloud Run's IAM hands over the service's name; the policy is the
	// function's.
	policy := &iampb.Policy{Bindings: []*iampb.Binding{{Role: "roles/run.invoker", Members: []string{"allUsers"}}}}
	if _, err := e.svc.SetIamPolicy(ctx, &iampb.SetIamPolicyRequest{Resource: parent + "/services/onorder", Policy: policy}); err != nil {
		t.Fatal(err)
	}
	got, err := e.svc.GetIamPolicy(ctx, &iampb.GetIamPolicyRequest{Resource: parent + "/functions/onOrder"})
	if err != nil || len(got.Bindings) != 1 || got.Bindings[0].Members[0] != "allUsers" {
		t.Errorf("function's policy: %v %v", got, err)
	}
	if _, err := e.svc.GetIamPolicy(ctx, &iampb.GetIamPolicyRequest{Resource: parent + "/services/nobody"}); status.Code(err) != codes.NotFound {
		t.Errorf("no such service: %v", err)
	}
}

// httpCode is the HTTP status of an error from a REST client, or 0.
func httpCode(err error) int {
	var g *googleapi.Error
	if errors.As(err, &g) {
		return g.Code
	}
	return 0
}
