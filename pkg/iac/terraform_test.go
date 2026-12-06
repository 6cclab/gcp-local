package iac

import (
	"reflect"
	"strings"
	"testing"
)

const schemaDoc = `{
  "format_version": "1.0",
  "provider_schemas": {
    "registry.terraform.io/hashicorp/google": {"provider": {"block": {"attributes": {
      "project": {"type": "string"},
      "storage_custom_endpoint": {"type": "string"},
      "compute_custom_endpoint": {"type": "string"}
    }}}},
    "registry.opentofu.org/hashicorp/google-beta": {"provider": {"block": {"attributes": {
      "storage_custom_endpoint": {"type": "string"}
    }}}},
    "registry.terraform.io/hashicorp/random": {"provider": {"block": {}}}
  }
}`

var services = map[string]string{
	"gateway":       "http://localhost:9000",
	"storage":       "http://localhost:9001",
	"pubsub":        "http://localhost:9002",
	"iam":           "http://localhost:9004",
	"secretmanager": "http://localhost:9005",
}

func TestGoogleProviders(t *testing.T) {
	got, err := GoogleProviders([]byte(schemaDoc))
	if err != nil {
		t.Fatal(err)
	}
	want := []Provider{
		{LocalName: "google", EndpointSettings: []string{"compute_custom_endpoint", "storage_custom_endpoint"}},
		{LocalName: "google-beta", EndpointSettings: []string{"storage_custom_endpoint"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v", got)
	}
	if _, err := GoogleProviders([]byte("{")); err == nil {
		t.Error("bad JSON: want error")
	}
}

func TestEndpoint(t *testing.T) {
	if got := Endpoint("storage_custom_endpoint", services); got != "http://localhost:9001/storage/v1/" {
		t.Errorf("storage: %s", got)
	}
	if got := Endpoint("pubsub_custom_endpoint", services); got != "http://localhost:9002/v1/" {
		t.Errorf("pubsub: %s", got)
	}
	if got := Endpoint("secret_manager_custom_endpoint", services); got != "http://localhost:9005/v1/" {
		t.Errorf("secret manager: %s", got)
	}
	if got := Endpoint("iam_custom_endpoint", services); got != "http://localhost:9004/v1/" {
		t.Errorf("iam: %s", got)
	}
	if got := Endpoint("compute_custom_endpoint", services); got != "http://localhost:9000/compute/v1/" {
		t.Errorf("compute: %s", got)
	}
	if got := Endpoint("cloud_billing_custom_endpoint", services); got != "http://localhost:9000/cloud_billing/v1/" {
		t.Errorf("cloud billing: %s", got)
	}
	if got := Endpoint("billing_budgets_custom_endpoint", services); got != "http://localhost:9000/billing_budgets/v1/" {
		t.Errorf("billing budgets: %s", got)
	}
	// An emulated API whose service isn't running goes to the gateway too.
	gatewayOnly := map[string]string{"gateway": "http://localhost:9000"}
	if got := Endpoint("storage_custom_endpoint", gatewayOnly); got != "http://localhost:9000/storage/v1/" {
		t.Errorf("storage not running: %s", got)
	}
}

func TestOverride(t *testing.T) {
	providers, _ := GoogleProviders([]byte(schemaDoc))
	got := strings.Join(strings.Fields(string(Override(providers, services))), " ")
	for _, want := range []string{
		`backend "local"`,
		`path = "gcp-local.tfstate"`,
		`provider "google" {`,
		`provider "google-beta" {`,
		`access_token = "gcp-local"`,
		`credentials = null`,
		`storage_custom_endpoint = "http://localhost:9001/storage/v1/"`,
		`compute_custom_endpoint = "http://localhost:9000/compute/v1/"`,
		`batching { enable_batching = false }`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}

	backendOnly := string(Override(nil, services))
	if strings.Contains(backendOnly, "provider") || !strings.Contains(backendOnly, `backend "local"`) {
		t.Errorf("backend-only override:\n%s", backendOnly)
	}
	if n := EmulatedCount(providers[0], services); n != 1 {
		t.Errorf("emulated count %d", n)
	}
}
