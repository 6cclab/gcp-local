// Package iac renders the Terraform/OpenTofu override that points a config at
// gcp-local. The command that runs Terraform with it is `stackyard gcp terraform`.
package iac

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// OverrideFile is the override file name. Terraform and OpenTofu merge any
// *_override.tf file into the configuration.
const OverrideFile = "gcp_local_override.tf"

// StateFile is where local runs keep Terraform state, through the local backend
// the override forces. It never shares a file with the real state.
const StateFile = "gcp-local.tfstate"

// endpointSuffix ends every per-API endpoint setting of the Google provider.
const endpointSuffix = "_custom_endpoint"

// Provider is a Google provider found in a `providers schema -json` document.
type Provider struct {
	LocalName        string   // "google" or "google-beta"
	EndpointSettings []string // e.g. "storage_custom_endpoint", sorted
}

// emulated maps an endpoint setting to the gcp-local service that serves it
// and the path the provider expects under that service's URL.
var emulated = map[string]struct{ service, path string }{
	"storage_insights_custom_endpoint":        {"storage", "/v1/"},
	"storage_custom_endpoint":                 {"storage", "/storage/v1/"},
	"pubsub_custom_endpoint":                  {"pubsub", "/v1/"},
	"iam2_custom_endpoint":                    {"iam", "/v2/"},
	"iam_custom_endpoint":                     {"iam", "/v1/"},
	"iam_beta_custom_endpoint":                {"iam", "/v1/"}, // service accounts, despite the name
	"secret_manager_custom_endpoint":          {"secretmanager", "/v1/"},
	"secret_manager_regional_custom_endpoint": {"secretmanager", "/v1/"}, // regional secrets: the same service, on regional names
	"cloud_functions_custom_endpoint":         {"functions", "/v1/"},
	"cloudfunctions2_custom_endpoint":         {"functions", "/v2/"},
	"cloud_run_custom_endpoint":               {"run", "/"},
	"cloud_run_v2_custom_endpoint":            {"run", "/v2/"},
	"firestore_custom_endpoint":               {"firestore", "/v1/"},
	"iap_custom_endpoint":                     {"gateway", "/iap/v1/"},
	"compute_custom_endpoint":                 {"compute", "/compute/v1/"},
	"cloud_tasks_custom_endpoint":             {"tasks", "/v2/"},
	"cloud_scheduler_custom_endpoint":         {"scheduler", "/v1/"},
	"kms_custom_endpoint":                     {"kms", "/v1/"},
	"artifact_registry_custom_endpoint":       {"artifactregistry", "/v1/"},
	"eventarc_custom_endpoint":                {"eventarc", "/v1/"},
	"logging_custom_endpoint":                 {"logging", "/v2/"},
	"monitoring_custom_endpoint":              {"monitoring", "/"},
	"dns_custom_endpoint":                     {"dns", "/v1/dns/"}, // not /dns/v1/: see pkg/gcp/dns Handler
	"redis_custom_endpoint":                   {"redis", "/v1/"},
	"sql_custom_endpoint":                     {"sql", "/sql/v1beta4/"},
	"vertex_ai_custom_endpoint":               {"vertexai", "/v1/"},
	"container_custom_endpoint":               {"gke", "/v1/"}, // shared by google and google-beta
	"dataproc_custom_endpoint":                {"dataproc", "/v1/"},
	"alloydb_custom_endpoint":                 {"alloydb", "/v1/"},
	"spanner_custom_endpoint":                 {"spanner", "/v1/"},
	"bigquery_connection_custom_endpoint":     {"bigquery", "/v1/"},
	"bigquery_data_transfer_custom_endpoint":  {"bigquery", "/v1/"},
	"bigquery_reservation_custom_endpoint":    {"bigquery", "/v1/"},
	"big_query_custom_endpoint":               {"bigquery", "/bigquery/v2/"},
	"workflows_custom_endpoint":               {"workflows", "/v1/"},
	"bigtable_custom_endpoint":                {"bigtable", "/v2/"},              // app profiles over REST; instances and tables are gRPC, found through BIGTABLE_EMULATOR_HOST
	"service_usage_custom_endpoint":           {"gateway", "/service_usage/v1/"}, // mounted on the gateway
	"cloud_billing_custom_endpoint":           {"gateway", "/cloud_billing/v1/"},
	"billing_budgets_custom_endpoint":         {"gateway", "/billing_budgets/v1/"},
	"core_billing_custom_endpoint":            {"gateway", "/core_billing/v1/"},
	"certificate_manager_custom_endpoint":     {"gateway", "/certificate_manager/v1/"},
	"apikeys_custom_endpoint":                 {"gateway", "/apikeys/v2/"}, // DCL appends projects/… straight to it
	"memorystore_custom_endpoint":             {"gateway", "/memorystore/v1/"},
	"os_config_custom_endpoint":               {"gateway", "/os_config/v1/"},
	"datastream_custom_endpoint":              {"gateway", "/datastream/v1/"},
	"service_networking_custom_endpoint":      {"gateway", "/service_networking/v1/"},
	"vpc_access_custom_endpoint":              {"gateway", "/vpc_access/v1/"},
	"network_connectivity_custom_endpoint":    {"gateway", "/network_connectivity/v1/"},
	"network_connectivityv1_custom_endpoint":  {"gateway", "/network_connectivityv1/v1/"},
	"firebase_hosting_custom_endpoint":        {"gateway", "/firebasehosting/v1beta1/"},
	"runtime_config_custom_endpoint":          {"gateway", "/runtimeconfig/v1beta1/"},
	"firebaserules_custom_endpoint":           {"gateway", "/firebaserules/v1/"},
}

// SQLAdminAPIEndpoint is the base endpoint used by connectors and Auth Proxy.
// Their generated clients include sql/v1beta4 in the request path.
func SQLAdminAPIEndpoint(services map[string]string) string {
	base := services[emulated["sql_custom_endpoint"].service]
	if base == "" {
		return ""
	}
	return strings.TrimRight(base, "/") + "/"
}

// GoogleProviders reads the Google providers (hashicorp/google and
// hashicorp/google-beta, from any registry) out of a provider schema document.
func GoogleProviders(schemaJSON []byte) ([]Provider, error) {
	var doc struct {
		ProviderSchemas map[string]struct {
			Provider struct {
				Block struct {
					Attributes map[string]json.RawMessage `json:"attributes"`
				} `json:"block"`
			} `json:"provider"`
		} `json:"provider_schemas"`
	}
	if err := json.Unmarshal(schemaJSON, &doc); err != nil {
		return nil, fmt.Errorf("parse provider schema: %w", err)
	}
	var out []Provider
	for source, schema := range doc.ProviderSchemas {
		var local string
		switch {
		case strings.HasSuffix(source, "/hashicorp/google"):
			local = "google"
		case strings.HasSuffix(source, "/hashicorp/google-beta"):
			local = "google-beta"
		default:
			continue
		}
		p := Provider{LocalName: local}
		for attr := range schema.Provider.Block.Attributes {
			if strings.HasSuffix(attr, endpointSuffix) {
				p.EndpointSettings = append(p.EndpointSettings, attr)
			}
		}
		sort.Strings(p.EndpointSettings)
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].LocalName < out[j].LocalName })
	return out, nil
}

// Endpoint returns the URL for one endpoint setting: the emulating service if
// it is running, otherwise the gateway, which answers "not emulated".
// services maps running service names to base URLs ("http://localhost:9001").
//
// Gateway URLs end in a version segment, "/<api>/v1/": for some APIs the
// provider drops an endpoint's last path segment (taking it for the API
// version) and appends its own version, so the API name has to come before it.
func Endpoint(setting string, services map[string]string) string {
	if e, ok := emulated[setting]; ok {
		if base, running := services[e.service]; running {
			return base + e.path
		}
	}
	return services["gateway"] + "/" + strings.TrimSuffix(setting, endpointSuffix) + "/v1/"
}

// Override renders the override file. With no providers (before `init` has
// installed any), it only forces the local backend.
func Override(providers []Provider, services map[string]string) []byte {
	return OverrideToken(providers, services, "gcp-local")
}

// OverrideToken is Override with the access token the provider sends. With
// IAM enforcement on, it's the identity Terraform runs as.
func OverrideToken(providers []Provider, services map[string]string, token string) []byte {
	var b strings.Builder
	b.WriteString(`# Written by gcp-local for the length of one Terraform command, then removed.
# It keeps state in a local file and sends every Google API call to gcp-local.

terraform {
  backend "local" {
    path = "` + StateFile + `"
  }
}
`)
	for _, p := range providers {
		width := len("impersonate_service_account")
		for _, s := range p.EndpointSettings {
			width = max(width, len(s))
		}
		fmt.Fprintf(&b, "\nprovider %q {\n", p.LocalName)
		fmt.Fprintf(&b, "  %-*s = %q\n", width, "access_token", token)
		fmt.Fprintf(&b, "  %-*s = null\n", width, "credentials")
		fmt.Fprintf(&b, "  %-*s = null\n", width, "impersonate_service_account")
		for _, s := range p.EndpointSettings {
			fmt.Fprintf(&b, "  %-*s = %q\n", width, s, Endpoint(s, services))
		}
		// The provider holds project IAM and Service Usage calls for 3
		// seconds (batching.send_after) to send them together, a saving
		// against Google's quotas that only adds waiting here: 3 to 9 seconds
		// per apply or destroy that enables services or grants project roles.
		b.WriteString("\n  batching {\n    enable_batching = false\n  }\n")
		b.WriteString("}\n")
	}
	return []byte(b.String())
}

// EmulatedCount reports how many of a provider's endpoint settings are served
// by a running gcp-local service rather than the gateway.
func EmulatedCount(p Provider, services map[string]string) int {
	n := 0
	for _, s := range p.EndpointSettings {
		if e, ok := emulated[s]; ok {
			if _, running := services[e.service]; running {
				n++
			}
		}
	}
	return n
}
