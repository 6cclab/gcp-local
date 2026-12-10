package run

import (
	"net/http"
	"testing"

	"cloud.google.com/go/run/apiv2/runpb"
	runv1 "google.golang.org/api/run/v1"
)

// google_cloud_run_service sends secret env vars as valueFrom.secretKeyRef
// (name, key); the v2 service keeps them as valueSource.secretKeyRef (secret,
// version). Both directions must carry them, or every plan re-adds them.
func TestV1SecretEnv(t *testing.T) {
	in := &runv1.Service{
		Metadata: &runv1.ObjectMeta{Name: "api"},
		Spec: &runv1.ServiceSpec{Template: &runv1.RevisionTemplate{Spec: &runv1.RevisionSpec{Containers: []*runv1.Container{{
			Image: "us-docker.pkg.dev/p/r/api:1",
			Env: []*runv1.EnvVar{
				{Name: "PLAIN", Value: "1"},
				{Name: "STRIPE_SECRET_KEY", ValueFrom: &runv1.EnvVarSource{SecretKeyRef: &runv1.SecretKeySelector{Name: "stripe-main-api-key", Key: "latest"}}},
			},
		}}}}},
	}
	svc, err := fromV1(in)
	if err != nil {
		t.Fatal(err)
	}
	env := svc.Template.Containers[0].Env
	if len(env) != 2 || env[0].GetValue() != "1" || env[1].GetValueSource().GetSecretKeyRef().GetSecret() != "stripe-main-api-key" ||
		env[1].GetValueSource().GetSecretKeyRef().GetVersion() != "latest" {
		t.Fatalf("v2 env: %v", env)
	}
	svc.Name = "projects/p/locations/us-central1/services/api"
	back := toV1(svc, "p").Spec.Template.Spec.Containers[0].Env
	if len(back) != 2 || back[0].Value != "1" || back[1].ValueFrom == nil || back[1].ValueFrom.SecretKeyRef.Name != "stripe-main-api-key" ||
		back[1].ValueFrom.SecretKeyRef.Key != "latest" || back[1].Value != "" {
		t.Fatalf("v1 env: %+v %+v", back[0], back[1])
	}
}

// google_cloud_run_service deletes through the v1 API (on destroy and
// -replace), and reads a 404 afterwards as gone.
func TestV1Delete(t *testing.T) {
	e := newEnv(t)
	e.create("web", webService("example.com/web:1"))
	do := func(method string) int {
		req, _ := http.NewRequest(method, e.srv.URL+servicesV1+"my-project/services/web", nil)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}
	if code := do(http.MethodDelete); code != 200 {
		t.Fatalf("delete: %d", code)
	}
	if code := do(http.MethodGet); code != 404 {
		t.Fatalf("get after delete: %d", code)
	}
	if code := do(http.MethodDelete); code != 404 {
		t.Fatalf("second delete: %d", code)
	}
}

// A failed deploy reads as Knative reports one: Ready False, with a reason.
func TestV1FailedReadyHasAReason(t *testing.T) {
	svc := &runpb.Service{
		Name:     "projects/p/locations/us-central1/services/api",
		Template: &runpb.RevisionTemplate{},
		TerminalCondition: &runpb.Condition{Type: "Ready", State: runpb.Condition_CONDITION_FAILED,
			Message: "Image us-docker.pkg.dev/p/r/api:1 couldn't be pulled"},
	}
	got := toV1(svc, "p").Status.Conditions
	if len(got) != 1 || got[0].Status != "False" || got[0].Reason != "RevisionFailed" || got[0].Message == "" {
		t.Fatalf("conditions: %+v", got[0])
	}
	svc.TerminalCondition.State = runpb.Condition_CONDITION_SUCCEEDED
	if got := toV1(svc, "p").Status.Conditions[0]; got.Status != "True" || got.Reason != "" {
		t.Fatalf("a ready service has a reason: %+v", got)
	}
}
