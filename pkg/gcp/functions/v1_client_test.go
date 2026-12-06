package functions

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	client "cloud.google.com/go/functions/apiv1"
	fnv1 "cloud.google.com/go/functions/apiv1/functionspb"
	"cloud.google.com/go/iam/apiv1/iampb"
	"google.golang.org/api/option"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

func TestFirebaseFunctionsV1Client(t *testing.T) {
	e := newEnvWith(t, func(_ string, opts *Options) {
		opts.RuntimeConfig = func(project string) (map[string]any, error) {
			return map[string]any{"example": map[string]string{"greeting": "hello"}}, nil
		}
	})
	ctx := context.Background()
	v1, err := client.NewCloudFunctionsRESTClient(ctx, option.WithEndpoint(e.srv.URL), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	defer v1.Close()
	source := e.upload(map[string]string{"index.js": "exports.legacy = () => {}"})
	const name = parent + "/functions/legacy"
	op, err := v1.CreateFunction(ctx, &fnv1.CreateFunctionRequest{Location: parent, Function: &fnv1.CloudFunction{
		Name: name, Runtime: "nodejs22", EntryPoint: "legacy",
		SourceCode: &fnv1.CloudFunction_SourceArchiveUrl{SourceArchiveUrl: "gs://" + source.Bucket + "/" + source.Object},
		Trigger:    &fnv1.CloudFunction_HttpsTrigger{HttpsTrigger: &fnv1.HttpsTrigger{}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	e.wait(op.Name())
	f, err := v1.GetFunction(ctx, &fnv1.GetFunctionRequest{Name: name})
	if err != nil || f.Status != fnv1.CloudFunctionStatus_ACTIVE {
		t.Fatalf("get: %v %v", f, err)
	}
	list, err := v1.ListFunctions(ctx, &fnv1.ListFunctionsRequest{Parent: "projects/my-project/locations/-"}).Next()
	if err != nil || list.Name != name {
		t.Fatalf("list: %v %v", list, err)
	}
	res, err := http.Get(e.srv.URL + "/v1/" + op.Name())
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	if res.StatusCode != 200 || !strings.Contains(string(body), "google.cloud.functions.v1.CloudFunction") {
		t.Fatalf("operation: %d %s", res.StatusCode, body)
	}
	if _, err := v1.SetIamPolicy(ctx, &iampb.SetIamPolicyRequest{Resource: name, Policy: &iampb.Policy{
		Bindings: []*iampb.Binding{{Role: "roles/cloudfunctions.invoker", Members: []string{"allUsers"}}},
	}}); err != nil {
		t.Fatal(err)
	}
	policy, err := v1.GetIamPolicy(ctx, &iampb.GetIamPolicyRequest{Resource: name})
	if err != nil || len(policy.Bindings) != 1 {
		t.Fatalf("IAM policy: %v %v", policy, err)
	}
	updated, err := v1.UpdateFunction(ctx, &fnv1.UpdateFunctionRequest{Function: &fnv1.CloudFunction{Name: name, Description: "updated"}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"description"}}})
	if err != nil {
		t.Fatal(err)
	}
	e.wait(updated.Name())
	f, err = v1.GetFunction(ctx, &fnv1.GetFunctionRequest{Name: name})
	if err != nil || f.Description != "updated" {
		t.Fatalf("updated: %v %v", f, err)
	}
	if code, invocation := e.call("GET", "/my-project/europe-west1/legacy", ""); code != 200 ||
		invocation.Env["CLOUD_RUNTIME_CONFIG"] != `{"example":{"greeting":"hello"}}` ||
		invocation.Env["K_CONFIGURATION"] != "" {
		t.Errorf("invoke: %d %v", code, invocation.Env)
	}
}
