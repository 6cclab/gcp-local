package main

// The IaC acceptance bar from BRIEF.md, run against each config under
// examples/gcp/terraform with every IaC tool installed (Terraform, OpenTofu): apply creates the
// resources, a second plan reports no changes, import works, destroy removes
// everything, and the user's directory is left as it was.
//
// The first run downloads the Google provider (needs the network); later runs
// reuse it from a plugin cache in the user cache dir.

import (
	"context"
	"crypto/ecdsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"cloud.google.com/go/bigtable"
	"cloud.google.com/go/firestore"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	mdns "github.com/miekg/dns"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"gcp-local/pkg/containers"
	"gcp-local/pkg/gcp/gcplocal"
	"gcp-local/pkg/gcp/redis"
	"gcp-local/pkg/iac"
	"gcp-local/pkg/iac/iactest"
)

// iacTestsEnv turns on the IaC acceptance test: real Terraform and OpenTofu
// providers against every example, which takes minutes. The Acceptance
// workflow (.github/workflows/acceptance.yml) runs it nightly and on pull
// requests that change the examples or the Terraform glue.
const iacTestsEnv = "GCP_LOCAL_IAC_TESTS"

func TestIaCAcceptance(t *testing.T) {
	if os.Getenv(iacTestsEnv) != "1" {
		t.Skip("Set " + iacTestsEnv + "=1 to run every Terraform and OpenTofu example (about 6 minutes). CI runs them nightly.")
	}
	var tools []string
	for _, tool := range []string{"terraform", "tofu"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Run(tool, func(t *testing.T) { t.Skipf("%s isn't installed", tool) })
			continue
		}
		tools = append(tools, tool)
	}
	// The examples run in lanes, side by side: each lane is a stack that
	// runs its share of the examples one after another (some restart the
	// stack, or check that destroy left the project empty). Most of an
	// example's time is the provider waiting out Google's eventual
	// consistency, not work: iam's apply spends 21 of 22.5 seconds in the
	// provider's own waits after gcp-local has answered. Slots 1 to
	// iacLaneSlots are free while this test runs, shared out between the
	// installed tools.
	lanes := iacLaneSlots / max(len(tools), 1)
	for i, tool := range tools {
		t.Run(tool, func(t *testing.T) {
			t.Parallel()
			active := activeExamples(t, tool)
			cache := pluginCacheDir(t, tool)
			for lane := range lanes {
				var share []example
				for j := lane; j < len(active); j += lanes {
					share = append(share, active[j])
				}
				if len(share) == 0 {
					continue
				}
				slot := 1 + i*lanes + lane
				t.Run(fmt.Sprintf("lane-%d", lane+1), func(t *testing.T) {
					t.Parallel()
					iacAcceptance(t, tool, slot, cache, share)
				})
			}
		})
	}
}

// example is one config under examples/gcp/terraform and what its acceptance
// run checks.
type example struct {
	dir       string
	files     []string
	resources int
	imports   []importCheck
	// importEach imports with `terraform import`, one resource at a time,
	// instead of import blocks in an apply. That apply also writes back
	// terraform_labels, and for a Pub/Sub subscription the provider sends
	// that as an update with an empty update mask, which gcp-local refuses.
	importEach bool
	// leftURL lists what's left after destroy; listKey is its JSON array.
	leftURL func(base int) string
	listKey string
	// docker marks examples that build containers: they run only when
	// GCP_LOCAL_DOCKER_TESTS=1 (they need Docker and take minutes), and
	// only with Terraform (OpenTofu adds nothing to what they test).
	docker bool
	// disableVMContainers runs Compute VM resources without starting Docker workloads.
	disableVMContainers bool
	// config is written to the stack's config.json before it starts (merged
	// with the other examples' config, by top-level key).
	config map[string]any
	// afterApply checks what the example built, once apply has finished.
	afterApply func(t *testing.T, base int, output func(name string) string)
	// afterRestart, when set, runs after the stack is stopped and started
	// again following afterApply: it checks what has to survive a restart.
	afterRestart func(t *testing.T, base int, output func(name string) string)
	// afterImports checks in-place changes before destroy.
	afterImports func(t *testing.T, base int, run func(...string) string)
	// beforeDestroy undoes what afterApply or the config made that destroy
	// can't remove, such as holds on objects.
	beforeDestroy func(t *testing.T, base int)
}

// importCheck removes addr from state and imports it again by id; shows must
// then appear in `state show`.
// importCheck imports addr by id and checks the imported state shows each
// string. An id or shown string of the form output.NAME is that output's value.
type importCheck struct {
	addr, id string
	shows    []string
}

var examples = []example{
	{
		dir: "storage", files: []string{"main.tf", "README.txt"}, resources: 10,
		imports: []importCheck{
			{"google_storage_bucket.logs", "my-project/my-project-logs", []string{"location", `"EUROPE-WEST1"`}},
			{"google_storage_notification.asset_uploads", "my-project-assets/notificationConfigs/1", []string{`"uploads/"`, `"OBJECT_FINALIZE"`}},
		},
		leftURL: func(base int) string {
			return fmt.Sprintf("http://localhost:%d/storage/v1/b?project=my-project", base+1)
		},
		listKey: "items",
	},
	{
		dir: "storage-protect", files: []string{"main.tf"}, resources: 7,
		imports: []importCheck{
			{"google_storage_bucket.vault", "my-project/my-project-vault", []string{"retention_period", "3600", "default_event_based_hold", "default_kms_key_name"}},
		},
		leftURL: func(base int) string {
			return fmt.Sprintf("http://localhost:%d/storage/v1/b?project=my-project", base+portIndex("storage"))
		},
		listKey:       "items",
		afterApply:    checkStorageProtect,
		beforeDestroy: releaseStorageProtect,
	},
	{
		dir: "pubsub-export", files: []string{"main.tf"}, resources: 6, docker: true,
		leftURL: func(base int) string {
			return fmt.Sprintf("http://localhost:%d/v1/projects/my-project/topics", base+portIndex("pubsub"))
		},
		listKey:    "topics",
		afterApply: checkPubSubExport,
	},
	{
		dir: "pubsub-schema", files: []string{"main.tf"}, resources: 5,
		imports: []importCheck{{"google_pubsub_schema.order", "projects/my-project/schemas/order", []string{`"AVRO"`, "Order"}}},
		leftURL: func(base int) string {
			return fmt.Sprintf("http://localhost:%d/v1/projects/my-project/schemas", base+2)
		},
		listKey:    "schemas",
		afterApply: checkPubSubSchema,
	},
	{
		dir: "pubsub-cross-project", files: []string{"main.tf"}, resources: 7,
		imports: []importCheck{{"google_pubsub_subscription.orders", "projects/shop-prod/subscriptions/orders-from-dev",
			[]string{`topic                        = "projects/shop-dev/topics/orders"`, "max_delivery_attempts = 5"}}},
		leftURL: func(base int) string {
			return fmt.Sprintf("http://localhost:%d/v1/projects/shop-dev/topics", base+portIndex("pubsub"))
		},
		listKey:    "topics",
		afterApply: checkPubSubCrossProject,
		importEach: true,
	},
	{
		dir: "iam", files: []string{"main.tf"}, resources: 15,
		imports: []importCheck{
			{"google_project_service.secretmanager", "my-project/secretmanager.googleapis.com", []string{`"secretmanager.googleapis.com"`}},
			{"google_service_account.app", "projects/my-project/serviceAccounts/app-runner@my-project.iam.gserviceaccount.com",
				[]string{`"App runner"`, `"Runs the web app"`}},
			{"google_secret_manager_secret.db_password", "projects/my-project/secrets/db-password",
				[]string{`"db-password"`, "auto {"}},
			{"google_service_usage_consumer_quota_override.requests", "output.consumer_quota_override_id", []string{`"95"`}},
		},
		leftURL: func(base int) string {
			return fmt.Sprintf("http://localhost:%d/v1/projects/my-project/serviceAccounts", base+4)
		},
		listKey: "accounts",
	},
	{
		dir: "functions", files: []string{"main.tf", "function/index.js", "function/package.json"}, resources: 12, docker: true,
		imports: []importCheck{{"google_cloudfunctions2_function.hello", "projects/my-project/locations/europe-west1/functions/hello",
			[]string{`"nodejs22"`, `"Says hello"`}}},
		leftURL: func(base int) string {
			return fmt.Sprintf("http://localhost:%d/v2/projects/my-project/locations/-/functions", base+3)
		},
		listKey:    "functions",
		afterApply: checkFunctions,
	},
	{
		dir: "firestore", files: []string{"main.tf", "function/index.js", "function/package.json"}, resources: 12, docker: true,
		imports: []importCheck{{"google_firestore_document.settings", "projects/my-project/databases/(default)/documents/config/settings",
			[]string{`"EUR"`, `"config"`}}},
		leftURL: func(base int) string {
			return fmt.Sprintf("http://localhost:%d/v1/projects/my-project/databases", base+7)
		},
		listKey:    "databases",
		afterApply: checkFirestore,
	},
	{
		dir: "firebase", files: []string{"main.tf"}, resources: 8,
		imports: []importCheck{
			{"google_firebase_hosting_site.example", "projects/my-project/sites/my-project-preview", []string{"my-project-preview"}},
			{"google_firebase_hosting_version.example", "output.version_name", []string{"/index.html"}},
			{"google_firebase_hosting_release.example", "output.release_name", []string{"Example release"}},
			{"google_runtimeconfig_config.example", "projects/my-project/configs/example", []string{"Example first-generation function configuration"}},
			{"google_runtimeconfig_variable.greeting", "projects/my-project/configs/example/variables/greeting", []string{"(sensitive value)"}},
		},
		leftURL: func(base int) string {
			return fmt.Sprintf("http://localhost:%d/runtimeconfig/v1beta1/projects/my-project/configs", base)
		},
		listKey: "configs",
	},
	{
		dir: "run", files: []string{"main.tf"}, resources: 6, docker: true,
		imports: []importCheck{{"google_cloud_run_v2_service.web", "projects/my-project/locations/europe-west1/services/web",
			[]string{`"us-docker.pkg.dev/cloudrun/container/hello"`, `"APP_ENV"`, `"api-key"`}}},
		leftURL: func(base int) string {
			return fmt.Sprintf("http://localhost:%d/v2/projects/my-project/locations/-/services", base+6)
		},
		listKey:    "services",
		afterApply: checkRun,
	},
	{
		dir: "network", files: []string{"main.tf"}, resources: 26,
		imports: []importCheck{
			{"google_compute_subnetwork.workloads", "projects/my-project/regions/europe-west1/subnetworks/workloads", []string{`"10.10.0.0/20"`, `"pods"`}},
			{"google_compute_router_nat.main", "my-project/europe-west1/main/main", []string{`"AUTO_ONLY"`, `"ERRORS_ONLY"`}},
			{"google_compute_network.auto", "projects/my-project/global/networks/auto", []string{`"projects/my-project/global/networks/auto"`}},
			{"google_compute_network_firewall_policy.workloads", "projects/my-project/global/firewallPolicies/workload-policy", []string{`"workload-policy"`}},
			{"google_compute_ha_vpn_gateway.main", "projects/my-project/regions/europe-west1/vpnGateways/main-vpn", []string{`"main-vpn"`}},
			{"google_compute_service_attachment.psc", "projects/my-project/regions/europe-west1/serviceAttachments/psc-service", []string{`"ACCEPT_AUTOMATIC"`}},
		},
		leftURL: func(base int) string {
			return fmt.Sprintf("http://localhost:%d/compute/v1/projects/my-project/global/networks", base+8)
		},
		listKey:    "items",
		afterApply: checkNetwork,
	},
	{
		// The regional chain of an internal Application Load Balancer, with
		// health checks and SSL policies (examples/gcp/terraform/internal-lb).
		dir: "internal-lb", files: []string{"main.tf"}, resources: 16,
		imports: []importCheck{
			{"google_compute_region_backend_service.api", "projects/my-project/regions/europe-west1/backendServices/internal-api", []string{`"INTERNAL_MANAGED"`}},
			{"google_compute_region_ssl_policy.modern", "projects/my-project/regions/europe-west1/sslPolicies/internal-modern", []string{`"MODERN"`, `"TLS_1_2"`}},
			{"google_compute_health_check.http", "projects/my-project/global/healthChecks/http-basic", []string{`"/healthz"`}},
		},
		leftURL: func(base int) string {
			return fmt.Sprintf("http://localhost:%d/compute/v1/projects/my-project/regions/europe-west1/forwardingRules", base+8)
		},
		listKey: "items",
		afterApply: func(t *testing.T, base int, output func(string) string) {
			if ip := output("internal_ip"); !strings.HasPrefix(ip, "10.20.0.") {
				t.Errorf("internal_ip: %s, want one in the apps subnet", ip)
			}
		},
	},
	{
		// Certificate Manager, Serverless VPC Access and Network Connectivity,
		// served by the gateway (examples/gcp/terraform/network-apis).
		dir: "network-apis", files: []string{"main.tf"}, resources: 8,
		imports: []importCheck{
			{"google_certificate_manager_certificate.wildcard", "projects/my-project/locations/global/certificates/shop-wildcard", []string{`"*.shop.example.com"`}},
			{"google_vpc_access_connector.apps", "projects/my-project/locations/europe-west1/connectors/apps", []string{`"10.8.0.0/28"`}},
			{"google_network_connectivity_service_connection_policy.redis", "projects/my-project/locations/europe-west1/serviceConnectionPolicies/redis", []string{`"gcp-memorystore-redis"`}},
		},
		leftURL: func(base int) string {
			return fmt.Sprintf("http://localhost:%d/certificate_manager/v1/projects/my-project/locations/global/certificates", base)
		},
		listKey: "certificates",
		afterApply: func(t *testing.T, base int, output func(string) string) {
			if got := output("acme_record"); got != "_acme-challenge.shop.example.com." {
				t.Errorf("acme_record: %s", got)
			}
			if got := output("connector_state"); got != "READY" {
				t.Errorf("connector_state: %s", got)
			}
		},
	},
	{
		dir: "tasks", files: []string{"main.tf"}, resources: 4,
		imports: []importCheck{{"google_cloud_tasks_queue.emails", "projects/my-project/locations/europe-west1/queues/emails",
			[]string{"max_dispatches_per_second = 5", `max_backoff        = "60s"`}}},
		leftURL: func(base int) string {
			return fmt.Sprintf("http://localhost:%d/v2/projects/my-project/locations/europe-west1/queues", base+9)
		},
		listKey:    "queues",
		afterApply: checkTasks,
	},
	{
		dir: "runjob", files: []string{"main.tf"}, resources: 5, docker: true,
		imports: []importCheck{{"google_cloud_run_v2_job.nightly_report", "projects/my-project/locations/europe-west1/jobs/nightly-report",
			[]string{`"alpine:3.20"`, `"300s"`, `"REGION"`}}},
		leftURL: func(base int) string {
			return fmt.Sprintf("http://localhost:%d/v2/projects/my-project/locations/europe-west1/jobs", base+6)
		},
		listKey:    "jobs",
		afterApply: checkRunJob,
	},
	{
		dir: "artifactregistry", files: []string{"main.tf"}, resources: 9,
		imports: []importCheck{{"google_artifact_registry_repository.releases", "projects/my-project/locations/europe-west1/repositories/releases",
			[]string{"immutable_tags = true", `"europe-west1-docker.pkg.dev/my-project/releases"`}}},
		leftURL: func(base int) string {
			return fmt.Sprintf("http://localhost:%d/v1/projects/my-project/locations/europe-west1/repositories", base+12)
		},
		listKey:    "repositories",
		afterApply: checkArtifactRegistry,
	},
	{
		dir: "kms", files: []string{"main.tf"}, resources: 6,
		imports: []importCheck{{"google_kms_crypto_key.data", "projects/my-project/locations/europe-west1/keyRings/app/cryptoKeys/data",
			[]string{`"7776000s"`, `"payments"`}}},
		// Keys stay, as in Google Cloud; destroy leaves no usable version.
		leftURL: func(base int) string {
			return fmt.Sprintf("http://localhost:%d/v1/projects/my-project/locations/europe-west1/keyRings/app/cryptoKeys/data/cryptoKeyVersions?filter=state%%3AENABLED%%20OR%%20state%%3ADISABLED", base+11)
		},
		listKey:    "cryptoKeyVersions",
		afterApply: checkKMS,
	},
	{
		dir: "scheduler", files: []string{"main.tf"}, resources: 7,
		imports: []importCheck{{"google_cloud_scheduler_job.hourly_report", "projects/my-project/locations/europe-west1/jobs/hourly-report",
			[]string{`"0 * * * *"`, "retry_count          = 3", `"320s"`}}},
		leftURL: func(base int) string {
			return fmt.Sprintf("http://localhost:%d/v1/projects/my-project/locations/europe-west1/jobs", base+10)
		},
		listKey:    "jobs",
		afterApply: checkScheduler,
	},
	{
		dir: "monitoring", files: []string{"main.tf"}, resources: 11,
		imports: []importCheck{
			{"google_monitoring_slo.checkout_availability", "projects/my-project/services/checkout/serviceLevelObjectives/availability", []string{`"99% of checkouts succeed"`, `rolling_period_days = 28`}},
			{"google_monitoring_metric_descriptor.queue_depth", "projects/my-project/metricDescriptors/custom.googleapis.com/orders/queue_depth", []string{`"GAUGE"`, `"queue"`}},
		},
		leftURL: func(base int) string {
			return fmt.Sprintf("http://localhost:%d/v3/projects/my-project/alertPolicies", base+15)
		},
		listKey:    "alertPolicies",
		afterApply: checkMonitoring,
	},
	{
		dir: "monitoring-alerts", files: []string{"main.tf"}, resources: 8,
		leftURL: func(base int) string {
			return fmt.Sprintf("http://localhost:%d/v3/projects/my-project/alertPolicies", base+portIndex("monitoring"))
		},
		listKey:    "alertPolicies",
		afterApply: checkMonitoringAlerts,
	},
	{
		// The provider pinned to 6.x: paths with the version twice, and the
		// DNS record set that crashed it (examples/gcp/terraform/provider-6).
		dir: "provider-6", files: []string{"main.tf", "README.md"}, resources: 9,
		imports: []importCheck{{"google_service_account.legacy", "projects/my-project/serviceAccounts/legacy-worker@my-project.iam.gserviceaccount.com",
			[]string{`"legacy-worker"`}}},
		leftURL: func(base int) string {
			return fmt.Sprintf("http://localhost:%d/dns/v1/projects/my-project/managedZones", dnsPort(base))
		},
		listKey: "managedZones",
		afterApply: func(t *testing.T, base int, output func(string) string) {
			if got := output("project_number"); got != gcplocal.ProjectNumber("my-project") {
				t.Errorf("project_number: %s", got)
			}
		},
	},
	{
		dir: "dns", files: []string{"main.tf"}, resources: 17,
		imports: []importCheck{
			{"google_dns_managed_zone.public", "projects/my-project/managedZones/example-com", []string{`"example.com."`, `"platform"`}},
			{"google_dns_record_set.mail", "projects/my-project/managedZones/example-com/rrsets/example.com./MX", []string{`"10 mail.example.com."`, "3600"}},
			{"google_dns_response_policy_rule.ads", "projects/my-project/responsePolicies/blocklist/rules/block-ads", []string{`"0.0.0.0"`, `"ads.example.net."`}},
		},
		leftURL: func(base int) string {
			return fmt.Sprintf("http://localhost:%d/dns/v1/projects/my-project/managedZones", dnsPort(base))
		},
		listKey:    "managedZones",
		afterApply: checkDNS,
	},
	{
		dir: "redis", files: []string{"main.tf"}, resources: 6, docker: true,
		imports: []importCheck{
			{"google_redis_instance.sessions", "projects/my-project/locations/europe-west1/instances/sessions", []string{`"allkeys-lru"`, `"REDIS_7_0"`, "auth_enabled"}},
			{"google_redis_instance.queue", "projects/my-project/locations/europe-west1/instances/queue", []string{`"TWELVE_HOURS"`, `"READ_REPLICAS_ENABLED"`, `"europe-west1-c"`, `"SERVER_AUTHENTICATION"`, "maintenance_policy", "customer_managed_key"}},
		},
		leftURL: func(base int) string {
			return fmt.Sprintf("http://localhost:%d/v1/projects/my-project/locations/europe-west1/instances", base+slices.Index(gcplocal.ServiceNames, "redis"))
		},
		listKey:    "instances",
		afterApply: checkRedis,
	},
	{
		dir: "loadbalancer", files: []string{"main.tf"}, resources: 19, docker: true,
		imports: []importCheck{
			{"google_compute_url_map.web", "projects/my-project/global/urlMaps/web", []string{`"shop.example.com"`, `"/api/*"`}},
			{"google_compute_region_network_endpoint_group.api", "projects/my-project/regions/europe-west1/networkEndpointGroups/api", []string{`"SERVERLESS"`, `"api"`}},
		},
		leftURL: func(base int) string {
			return fmt.Sprintf("http://localhost:%d/compute/v1/projects/my-project/global/urlMaps", base+8)
		},
		listKey:    "items",
		afterApply: checkLoadBalancer,
	},
	{
		dir: "spanner", files: []string{"main.tf"}, resources: 6, docker: true,
		// Importing the database would cause the provider to replay its DDL.
		// Applying after the instance import exercises UpdateInstance when
		// the provider restores labels.
		imports: []importCheck{
			{"google_spanner_backup_schedule.daily", "projects/my-project/instances/main/databases/shop/backupSchedules/daily", []string{`"604800s"`}},
			{"google_spanner_instance_config.custom", "projects/my-project/instanceConfigs/custom-nam3", []string{`"nam3"`}},
			{"google_spanner_instance.main", "my-project/main", []string{`"Main"`, `"projects/my-project/instanceConfigs/regional-europe-west1"`}},
		},
		leftURL: func(base int) string {
			return fmt.Sprintf("http://localhost:%d/v1/projects/my-project/instances", spannerPort(base))
		},
		listKey:      "instances",
		afterApply:   checkSpanner,
		afterRestart: checkSpannerRows,
	},
	{
		dir: "bigtable", files: []string{"main.tf"}, resources: 8, docker: true,
		imports: []importCheck{
			{"google_bigtable_app_profile.serving", "projects/my-project/instances/orders-bt/appProfiles/serving", []string{`"orders-bt-a"`, "allow_transactional_writes = true"}},
			{"google_bigtable_authorized_view.users", "projects/my-project/instances/orders-bt/tables/events/authorizedViews/users", []string{`"cf1"`}},
			{"google_bigtable_table.events", "projects/my-project/instances/orders-bt/tables/events", []string{`"cf1"`, `"cf2"`}},
		},
		leftURL: func(base int) string {
			return fmt.Sprintf("http://localhost:%d/v2/projects/my-project/instances", base+portIndex("bigtable"))
		},
		listKey:      "instances",
		afterApply:   checkBigtable,
		afterRestart: checkBigtableRows,
	},
	{
		dir: "bigquery", files: []string{"main.tf"}, resources: 12, docker: true,
		// The apply after the imports writes back what an import can't read:
		// delete_contents_on_destroy and deletion_protection.
		imports: []importCheck{
			{"google_bigquery_dataset.analytics", "projects/my-project/datasets/analytics", []string{"default_table_expiration_ms", "7776000000", `"Analytics"`}},
			{"google_bigquery_table.orders", "projects/my-project/datasets/analytics/tables/orders", []string{`"ordered_at"`, `"DAY"`}},
			{"google_bigquery_routine.double_order_id", "projects/my-project/datasets/analytics/routines/double_order_id", []string{`"order_id * 2"`}},
			{"google_bigquery_reservation.reporting", "projects/my-project/locations/eu/reservations/reporting", []string{`"ENTERPRISE"`}},
			{"google_bigquery_connection.cloud_resource", "projects/my-project/locations/eu/connections/reports", []string{`"Reports"`}},
			{"google_bigquery_row_access_policy.nonnegative_orders", "projects/my-project/datasets/analytics/tables/orders/rowAccessPolicies/nonnegative_orders", []string{`"id >= 0"`}},
			{"google_bigquery_data_transfer_config.daily_orders", "output.transfer_config", []string{`"scheduled_query"`}},
		},
		leftURL: func(base int) string {
			return fmt.Sprintf("http://localhost:%d/bigquery/v2/projects/my-project/datasets", base+portIndex("bigquery"))
		},
		listKey:    "datasets",
		afterApply: checkBigQuery,
	},
	{
		dir: "workflows", files: []string{"main.tf"}, resources: 6,
		// The provider's workflow resource has no importer.
		leftURL: func(base int) string {
			return fmt.Sprintf("http://localhost:%d/v1/projects/my-project/locations/europe-west1/workflows", base+portIndex("workflows"))
		},
		listKey:    "workflows",
		afterApply: checkWorkflows,
	},
	{
		dir: "alloydb", files: []string{"main.tf"}, resources: 8, docker: true,
		imports: []importCheck{
			{"google_alloydb_cluster.orders", "projects/my-project/locations/europe-west1/clusters/orders", []string{`"POSTGRES_15"`, `"STANDARD"`, "recovery_window_days = 7"}},
			{"google_alloydb_instance.primary", "projects/my-project/locations/europe-west1/clusters/orders/instances/orders-primary", []string{`"PRIMARY"`, "cpu_count"}},
			{"google_alloydb_user.orders_app", "projects/my-project/locations/europe-west1/clusters/orders/users/orders-app", []string{`"ALLOYDB_BUILT_IN"`, `"alloydbsuperuser"`}},
			{"google_alloydb_instance.readers", "projects/my-project/locations/europe-west1/clusters/orders/instances/orders-readers", []string{`"READ_POOL"`, "node_count"}},
			{"google_alloydb_cluster.standby", "projects/my-project/locations/europe-west4/clusters/orders-standby", []string{`"SECONDARY"`, "primary_cluster_name"}},
			{"google_alloydb_instance.standby", "projects/my-project/locations/europe-west4/clusters/orders-standby/instances/orders-secondary", []string{`"SECONDARY"`}},
			{"google_alloydb_user.iam_app", "projects/my-project/locations/europe-west1/clusters/orders/users/orders-iam@example.com", []string{`"ALLOYDB_IAM_USER"`}},
			{"google_alloydb_backup.release", "projects/my-project/locations/europe-west1/backups/before-release", []string{`"Taken before the release"`}},
		},
		// The apply after the imports writes back what an import can't read:
		// the cluster's deletion policy and the passwords.
		leftURL: func(base int) string {
			return fmt.Sprintf("http://localhost:%d/v1/projects/my-project/locations/europe-west1/clusters", base+portIndex("alloydb"))
		},
		listKey:    "clusters",
		afterApply: checkAlloyDB,
	},
}

// portIndex is a service's offset from the port base: its place in
// gcplocal.ServiceNames.
func portIndex(service string) int { return slices.Index(gcplocal.ServiceNames, service) }

// checkBigtable writes and reads a row through Google's Bigtable client, in
// the table Terraform made, and checks the tables and profiles Terraform
// made are the ones the client sees.
func checkBigtable(t *testing.T, base int, _ func(string) string) {
	ctx := context.Background()
	conn, err := grpc.NewClient(fmt.Sprintf("localhost:%d", base+portIndex("bigtable")), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	// BIGTABLE_EMULATOR_HOST, which the wrapper sets for Terraform, is how a
	// client finds the emulator; this test hands the connection over instead,
	// as it can't set the variable in a parallel test.
	opt := option.WithGRPCConn(conn)

	admin, err := bigtable.NewAdminClient(ctx, "my-project", "orders-bt", opt)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	info, err := admin.TableInfo(ctx, "events")
	if err != nil || len(info.FamilyInfos) != 2 {
		t.Fatalf("table: %+v %v", info, err)
	}
	for _, f := range info.FamilyInfos {
		if f.Name == "cf1" && f.GCPolicy != "age() > 7d" {
			t.Errorf("cf1 GC policy %q", f.GCPolicy)
		}
	}

	ia, err := bigtable.NewInstanceAdminClient(ctx, "my-project", opt)
	if err != nil {
		t.Fatal(err)
	}
	defer ia.Close()
	clusters, err := ia.Clusters(ctx, "orders-bt")
	if err != nil || len(clusters) != 2 {
		t.Errorf("clusters: %v %v", clusters, err)
	}
	profile, err := ia.GetAppProfile(ctx, "orders-bt", "batch")
	if err != nil || profile.Description != "Nightly jobs" {
		t.Errorf("app profile: %+v %v", profile, err)
	}

	client, err := bigtable.NewClientWithConfig(ctx, "my-project", "orders-bt", bigtable.ClientConfig{AppProfile: "serving", MetricsProvider: bigtable.NoopMetricsProvider{}}, opt)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	tbl := client.Open("events")
	mut := bigtable.NewMutation()
	mut.Set("cf1", "kind", bigtable.Now(), []byte("signup"))
	if err := tbl.Apply(ctx, "user#1", mut); err != nil {
		t.Fatal(err)
	}
	row, err := tbl.ReadRow(ctx, "user#1")
	if err != nil || len(row["cf1"]) != 1 || string(row["cf1"][0].Value) != "signup" {
		t.Errorf("row: %v %v", row, err)
	}
}

// checkBigtableRows reads the row checkBigtable wrote, after the stack
// stopped and started again: Bigtable's rows are saved when it stops.
func checkBigtableRows(t *testing.T, base int, _ func(string) string) {
	ctx := context.Background()
	conn, err := grpc.NewClient(fmt.Sprintf("localhost:%d", base+portIndex("bigtable")), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	client, err := bigtable.NewClientWithConfig(ctx, "my-project", "orders-bt", bigtable.ClientConfig{MetricsProvider: bigtable.NoopMetricsProvider{}}, option.WithGRPCConn(conn))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	row, err := client.Open("events").ReadRow(ctx, "user#1")
	if err != nil || len(row["cf1"]) != 1 || string(row["cf1"][0].Value) != "signup" {
		t.Errorf("row after a restart: %v %v", row, err)
	}
}

// dnsPort is where Cloud DNS listens, for its API (TCP) and for queries (UDP).
func dnsPort(base int) int { return base + slices.Index(gcplocal.ServiceNames, "dns") }

// checkDNS asks the DNS server, over UDP, for the records Terraform made:
// every type, a CNAME followed to its target, a name in the private zone, a
// name that isn't there, and the name servers the zone was given.
func checkDNS(t *testing.T, base int, output func(string) string) {
	addr := fmt.Sprintf("127.0.0.1:%d", dnsPort(base))
	ask := func(name string, qtype uint16) *mdns.Msg {
		t.Helper()
		m := new(mdns.Msg)
		m.SetQuestion(name, qtype)
		r, _, err := (&mdns.Client{Net: "udp", Timeout: time.Minute}).Exchange(m, addr) // a backstop
		if err != nil {
			t.Fatalf("query %s: %v", name, err)
		}
		return r
	}
	answers := func(name string, qtype uint16) []string {
		t.Helper()
		r := ask(name, qtype)
		if r.Rcode != mdns.RcodeSuccess || !r.Authoritative {
			t.Errorf("%s: rcode %s, authoritative %v", name, mdns.RcodeToString[r.Rcode], r.Authoritative)
		}
		var out []string
		for _, rr := range r.Answer {
			out = append(out, strings.Join(strings.Fields(rr.String())[1:], " "))
		}
		slices.Sort(out)
		return out
	}
	for _, c := range []struct {
		name  string
		qtype uint16
		want  []string
	}{
		{"www.example.com.", mdns.TypeA, []string{"300 IN A 192.0.2.10", "300 IN A 192.0.2.11"}},
		{"www.example.com.", mdns.TypeAAAA, []string{"300 IN AAAA 2001:db8::10"}},
		{"app.example.com.", mdns.TypeA, []string{"300 IN A 192.0.2.10", "300 IN A 192.0.2.11", "60 IN CNAME www.example.com."}},
		{"example.com.", mdns.TypeMX, []string{"3600 IN MX 10 mail.example.com.", "3600 IN MX 20 mail2.example.com."}},
		{"example.com.", mdns.TypeTXT, []string{`300 IN TXT "v=spf1 include:_spf.example.com ~all"`}},
		{"_sip._tcp.example.com.", mdns.TypeSRV, []string{"300 IN SRV 10 60 5060 sip.example.com."}},
		{"example.com.", mdns.TypeCAA, []string{`3600 IN CAA 0 issue "letsencrypt.org"`}},
		{"db.corp.internal.", mdns.TypeA, []string{"60 IN A 10.10.0.5"}},
	} {
		if got := answers(c.name, c.qtype); !slices.Equal(got, c.want) {
			t.Errorf("%s %s: got %v, want %v", c.name, mdns.TypeToString[c.qtype], got, c.want)
		}
	}
	if got := answers("weighted.example.com.", mdns.TypeA); !slices.Equal(got, []string{"60 IN A 192.0.2.20"}) && !slices.Equal(got, []string{"60 IN A 192.0.2.21"}) {
		t.Errorf("weighted answer: %v", got)
	}
	if got := ask("ads.example.net.", mdns.TypeA); got.Rcode != mdns.RcodeSuccess || len(got.Answer) != 1 || got.Answer[0].String() != "ads.example.net.\t300\tIN\tA\t0.0.0.0" {
		t.Errorf("response policy rule: %v", got)
	}
	tcp := new(mdns.Msg).SetQuestion("www.example.com.", mdns.TypeA)
	tcp.SetEdns0(1232, true)
	if r, _, err := (&mdns.Client{Net: "tcp", Timeout: time.Second}).Exchange(tcp, addr); err != nil || len(r.Answer) != 3 {
		t.Errorf("signed answer over TCP: %v, %v", r, err)
	}
	// localhost is IPv6 too, and a resolver asks whichever address comes first.
	m := new(mdns.Msg)
	m.SetQuestion("www.example.com.", mdns.TypeA)
	if r, _, err := (&mdns.Client{Net: "udp", Timeout: time.Minute}).Exchange(m, fmt.Sprintf("[::1]:%d", dnsPort(base))); err != nil || len(r.Answer) != 2 {
		t.Errorf("over IPv6: %v, %v", r, err)
	}
	if r := ask("nothing.example.com.", mdns.TypeA); r.Rcode != mdns.RcodeNameError || !r.Authoritative {
		t.Errorf("a name that isn't there: rcode %s", mdns.RcodeToString[r.Rcode])
	}
	// The zone's name servers, as the API reports them, are the NS records served.
	var want []string
	for _, ns := range strings.Split(output("public_name_servers"), ",") {
		want = append(want, "21600 IN NS "+ns)
	}
	slices.Sort(want)
	if got := answers("example.com.", mdns.TypeNS); !slices.Equal(got, want) {
		t.Errorf("NS example.com.: got %v, want %v", got, want)
	}
}

// checkRunJob runs the job and waits for its execution: both tasks run in
// Docker and read the secret.
func checkRunJob(t *testing.T, base int, _ func(string) string) {
	if succeeded := runJob(t, base, "nightly-report"); succeeded != 2 {
		t.Errorf("%d of 2 tasks succeeded", succeeded)
	}
	// What each task printed is in Cloud Logging, labelled with its task.
	waitForEntry(t, base, `log_id("run.googleapis.com/stdout") resource.type="cloud_run_job" resource.labels.job_name="nightly-report" `+
		`labels."run.googleapis.com/task_index"="1" textPayload:"task 1 of 2"`)
}

// runJob runs a Cloud Run job in europe-west1, waits for the execution, and
// returns how many of its tasks succeeded.
func runJob(t *testing.T, base int, job string) int {
	t.Helper()
	api := fmt.Sprintf("http://localhost:%d/v2/", base+6)
	res, err := http.Post(api+"projects/my-project/locations/europe-west1/jobs/"+job+":run", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	var op struct{ Name string }
	json.NewDecoder(res.Body).Decode(&op)
	res.Body.Close()
	// WaitOperation holds the request until the execution finishes.
	res, err = http.Post(api+op.Name+":wait", "application/json", strings.NewReader(`{"timeout":"300s"}`))
	if err != nil {
		t.Fatal(err)
	}
	var done struct {
		Done     bool
		Error    *struct{ Message string }
		Response struct{ SucceededCount int }
	}
	json.NewDecoder(res.Body).Decode(&done)
	res.Body.Close()
	if !done.Done || done.Error != nil {
		t.Errorf("execution of %s: %+v", job, done)
	}
	return done.Response.SucceededCount
}

// checkArtifactRegistry pushes an image to the Docker repository Terraform
// made, as docker push would, and finds it through the API under its
// Google Cloud URI.
func checkArtifactRegistry(t *testing.T, base int, output func(string) string) {
	if got := output("containers_registry"); got != "europe-west1-docker.pkg.dev/my-project/containers" {
		t.Errorf("registry_uri: %s", got)
	}
	img, err := random.Image(1024, 2)
	if err != nil {
		t.Fatal(err)
	}
	ref, err := name.ParseReference(fmt.Sprintf("localhost:%d/my-project/containers/app:v1", base+12), name.Insecure)
	if err != nil {
		t.Fatal(err)
	}
	if err := remote.Write(ref, img); err != nil {
		t.Fatal(err)
	}
	res, err := http.Get(fmt.Sprintf("http://localhost:%d/v1/projects/my-project/locations/europe-west1/repositories/containers/dockerImages", base+12))
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		DockerImages []struct {
			URI  string
			Tags []string
		}
	}
	json.NewDecoder(res.Body).Decode(&got)
	res.Body.Close()
	d, _ := img.Digest()
	if len(got.DockerImages) != 1 || got.DockerImages[0].URI != "europe-west1-docker.pkg.dev/my-project/containers/app@"+d.String() ||
		len(got.DockerImages[0].Tags) != 1 || got.DockerImages[0].Tags[0] != "v1" {
		t.Errorf("docker images: %+v", got)
	}
}

// checkKMS decrypts the ciphertext Terraform stored, and reads the signing
// key's public key (over REST: the output helper keeps one line).
func checkKMS(t *testing.T, base int, output func(string) string) {
	url := fmt.Sprintf("http://localhost:%d/v1/projects/my-project/locations/europe-west1/keyRings/app/cryptoKeys/data:decrypt", base+11)
	res, err := http.Post(url, "application/json", strings.NewReader(`{"ciphertext":"`+output("db_password_ciphertext")+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	var got struct{ Plaintext []byte }
	json.NewDecoder(res.Body).Decode(&got)
	res.Body.Close()
	if string(got.Plaintext) != "correct horse battery staple" {
		t.Errorf("decrypt: %d %q", res.StatusCode, got.Plaintext)
	}
	res, err = http.Get(fmt.Sprintf("http://localhost:%d/v1/projects/my-project/locations/europe-west1/keyRings/app/cryptoKeys/release-signing/cryptoKeyVersions/1/publicKey", base+11))
	if err != nil {
		t.Fatal(err)
	}
	var key struct{ Pem string }
	json.NewDecoder(res.Body).Decode(&key)
	res.Body.Close()
	block, _ := pem.Decode([]byte(key.Pem))
	if block == nil {
		t.Fatal("no public key")
	}
	if pub, err := x509.ParsePKIXPublicKey(block.Bytes); err != nil {
		t.Errorf("public key: %v", err)
	} else if _, ok := pub.(*ecdsa.PublicKey); !ok {
		t.Errorf("public key is %T", pub)
	}
}

// checkScheduler runs both jobs now: the nightly one's message reaches the
// subscription, and the hourly one posts to Cloud Storage.
func checkScheduler(t *testing.T, base int, _ func(string) string) {
	jobs := fmt.Sprintf("http://localhost:%d/v1/projects/my-project/locations/europe-west1/jobs", base+10)
	for _, j := range []string{"nightly-maintenance", "hourly-report"} {
		res, err := http.Post(jobs+"/"+j+":run", "application/json", strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != 200 {
			t.Fatalf("run %s: %d", j, res.StatusCode)
		}
	}
	if got := waitForObject(t, fmt.Sprintf("http://localhost:%d/storage/v1/b/my-project-reports/o/hourly.json?alt=media", base+1)); got != `{"report":"hourly"}` {
		t.Errorf("report: %s", got)
	}
	pull := fmt.Sprintf("http://localhost:%d/v1/projects/my-project/subscriptions/maintenance-worker:pull", base+2)
	res, err := http.Post(pull, "application/json", strings.NewReader(`{"maxMessages":1}`))
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		ReceivedMessages []struct{ Message struct{ Data string } }
	}
	json.NewDecoder(res.Body).Decode(&got)
	res.Body.Close()
	if len(got.ReceivedMessages) != 1 {
		t.Fatalf("pull: %+v", got)
	}
	if data, _ := base64.StdEncoding.DecodeString(got.ReceivedMessages[0].Message.Data); string(data) != `{"task":"vacuum"}` {
		t.Errorf("message: %s", data)
	}
}

// checkTasks adds a task to the queue Terraform made, aimed at gcp-local's
// own Cloud Storage upload URL: the object appearing proves the task was
// delivered with its body.
func checkTasks(t *testing.T, base int, output func(string) string) {
	upload := fmt.Sprintf("http://localhost:%d/upload/storage/v1/b/my-project-outbox/o?uploadType=media&name=emails/ann.json", base+1)
	body := `{"task":{"httpRequest":{"url":"` + upload + `","body":"` + base64.StdEncoding.EncodeToString([]byte(`{"to":"ann"}`)) + `"}}}`
	res, err := http.Post(fmt.Sprintf("http://localhost:%d/v2/%s/tasks", base+9, output("queue")), "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("create task: %d", res.StatusCode)
	}
	if got := waitForObject(t, fmt.Sprintf("http://localhost:%d/storage/v1/b/my-project-outbox/o/emails%%2Fann.json?alt=media", base+1)); got != `{"to":"ann"}` {
		t.Errorf("delivered object: %s", got)
	}
}

// checkNetwork reads what Terraform built: the peering is active on both
// sides, and the internal address came from the subnetwork.
func checkNetwork(t *testing.T, base int, output func(string) string) {
	// The address and the PSC forwarding rule both take an IP from the
	// workloads subnetwork, created at the same time: between them they hold
	// the first two after the gateway, in whichever order Terraform made them.
	res, err := http.Get(fmt.Sprintf("http://localhost:%d/compute/v1/projects/my-project/regions/europe-west1/forwardingRules/psc-producer", base+8))
	if err != nil {
		t.Fatal(err)
	}
	var rule struct{ IPAddress string }
	json.NewDecoder(res.Body).Decode(&rule)
	res.Body.Close()
	if got := []string{output("db_proxy_ip"), rule.IPAddress}; !slices.Equal(got, []string{"10.10.0.2", "10.10.0.3"}) && !slices.Equal(got, []string{"10.10.0.3", "10.10.0.2"}) {
		t.Errorf("db_proxy_ip and the PSC forwarding rule's IP: %v, want 10.10.0.2 and 10.10.0.3", got)
	}
	res, err = http.Get(fmt.Sprintf("http://localhost:%d/compute/v1/projects/my-project/global/networks", base+8))
	if err != nil {
		t.Fatal(err)
	}
	var list struct {
		Items []struct {
			Name                  string
			AutoCreateSubnetworks bool
			Subnetworks           []string
			Peerings              []struct{ Name, State string }
		}
	}
	json.NewDecoder(res.Body).Decode(&list)
	res.Body.Close()
	for _, n := range list.Items {
		if n.Name == "auto" {
			if !n.AutoCreateSubnetworks || len(n.Subnetworks) == 0 {
				t.Errorf("auto-mode network: %+v", n)
			}
			continue
		}
		if len(n.Peerings) != 1 || n.Peerings[0].State != "ACTIVE" {
			t.Errorf("network %s peerings: %v", n.Name, n.Peerings)
		}
	}
	if len(list.Items) != 3 {
		t.Errorf("networks: %v", list.Items)
	}
}

// checkRedis talks to the servers Terraform made, at the host and port the
// instances report: the session cache wants its AUTH string, and what's
// written to the queue store is readable at its read endpoint.
func checkRedis(t *testing.T, base int, output func(string) string) {
	if output("sessions_host") != containers.HostName {
		t.Errorf("sessions_host: %s", output("sessions_host"))
	}
	sessions := net.JoinHostPort(output("sessions_host"), output("sessions_port"))
	auth := output("sessions_auth_string")
	do := func(addr, password string, args ...string) (string, error) {
		return redis.RESP{}.Do(context.Background(), addr, password, args...)
	}
	if _, err := do(sessions, "", "GET", "user"); err == nil || !strings.Contains(err.Error(), "NOAUTH") {
		t.Errorf("a command without the AUTH string: %v", err)
	}
	if _, err := do(sessions, "not-the-string", "GET", "user"); err == nil {
		t.Error("a wrong AUTH string was accepted")
	}
	if out, err := do(sessions, auth, "SET", "user", "ann"); err != nil || out != "OK" {
		t.Fatalf("SET: %q %v", out, err)
	}
	if out, err := do(sessions, auth, "GET", "user"); err != nil || out != "ann" {
		t.Errorf("GET: %q %v", out, err)
	}
	// The same host and port work from a container gcp-local runs, such
	// as a Cloud Run service.
	var fromContainer strings.Builder
	code, err := (&containers.Docker{}).Run(context.Background(), containers.Container{Image: "redis:7.0", Name: fmt.Sprintf("gcp-local-test-redis-client-%d", base),
		Command: []string{"redis-cli", "-h", output("sessions_host"), "-p", output("sessions_port"), "--no-auth-warning", "-a", auth, "GET", "user"}}, &fromContainer)
	if err != nil || code != 0 || strings.TrimSpace(fromContainer.String()) != "ann" {
		t.Errorf("GET from a container: exit %d, %v, %q", code, err, fromContainer.String())
	}
	if out, err := do(sessions, auth, "INFO", "server"); err != nil || !strings.Contains(out, "redis_version:7.0") {
		t.Errorf("sessions version: %q %v", out, err)
	}
	if out, err := do(sessions, auth, "CONFIG", "GET", "maxmemory-policy"); err != nil || out != "maxmemory-policy allkeys-lru" {
		t.Errorf("redis_configs not applied: %q %v", out, err)
	}

	roots := x509.NewCertPool()
	ca, err := base64.StdEncoding.DecodeString(output("queue_ca_base64"))
	if err != nil || !roots.AppendCertsFromPEM(ca) {
		t.Fatal("invalid queue CA")
	}
	secured := redis.RESP{TLSConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}}
	do = func(addr, password string, args ...string) (string, error) {
		return secured.Do(context.Background(), addr, password, args...)
	}
	queue := net.JoinHostPort(output("queue_host"), output("queue_port"))
	if out, err := do(queue, "", "RPUSH", "jobs", "a", "b"); err != nil || out != "2" {
		t.Fatalf("RPUSH: %q %v", out, err)
	}
	if out, err := do(queue, "", "WAIT", "2", "5000"); err != nil || out != "2" {
		t.Fatalf("queue replication: %q %v", out, err)
	}
	if out, err := do(output("queue_read_endpoint"), "", "LRANGE", "jobs", "0", "-1"); err != nil || out != "a b" {
		t.Errorf("LRANGE at the read endpoint: %q %v", out, err)
	}
	if out, err := do(queue, "", "INFO", "server"); err != nil || !strings.Contains(out, "redis_version:7.2") {
		t.Errorf("queue version: %q %v", out, err)
	}
}

// checkLoadBalancer calls the HTTPS load balancer for the website, its 404
// page and the Cloud Run API, and the HTTP one for its redirect.
func checkLoadBalancer(t *testing.T, base int, _ func(string) string) {
	res, err := http.Get(fmt.Sprintf("http://localhost:%d/_gcp-local/load-balancers?project=my-project", base+8))
	if err != nil {
		t.Fatal(err)
	}
	var list struct {
		LoadBalancers []struct{ ForwardingRule, URL string }
	}
	json.NewDecoder(res.Body).Decode(&list)
	res.Body.Close()
	lbs := map[string]string{}
	for _, lb := range list.LoadBalancers {
		lbs[lb.ForwardingRule] = lb.URL
	}
	// Load balancers take ports from base+100.
	for _, u := range lbs {
		port, _ := strconv.Atoi(u[strings.LastIndex(u, ":")+1:])
		if port < base+100 || port >= base+200 {
			t.Errorf("load balancer port: %s", u)
		}
	}
	if len(lbs) != 2 {
		t.Fatalf("load balancers: %v", list)
	}
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true, ServerName: "shop.example.com"}}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	for _, c := range []struct {
		lb, path   string
		code       int
		body, goes string
	}{
		{"web-https", "/", 200, "<h1>Shop</h1>", ""},
		{"web-https", "/nope", 404, "<h1>Not here</h1>", ""},
		{"web-https", "/api/", 200, "Congratulations", ""},
		{"web-https", "/api/blocked", 403, "Cloud Armor", ""},
		{"web-https", "/private/", 401, "Sign in", ""},
		{"web-http", "/x?q=1", 301, "", "https://shop.example.com/x?q=1"},
	} {
		req, _ := http.NewRequest("GET", lbs[c.lb]+c.path, nil)
		req.Host = "shop.example.com"
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode != c.code || !strings.Contains(string(body), c.body) || res.Header.Get("Location") != c.goes {
			t.Errorf("%s %s: %d %s %.200s", c.lb, c.path, res.StatusCode, res.Header.Get("Location"), body)
		}
	}
}

// checkFirestore writes an order with Google's Firestore client: the
// function's trigger runs it, and the function writes a receipt through the
// client library, using the settings document Terraform made. The Eventarc
// trigger sends the same write to the Cloud Run service.
func checkFirestore(t *testing.T, base int, _ func(string) string) {
	// The client library reads the emulator's address from the environment.
	// This test runs in parallel with another, so t.Setenv isn't allowed; no
	// other test in the package uses Firestore.
	os.Setenv("FIRESTORE_EMULATOR_HOST", fmt.Sprintf("localhost:%d", base+7))
	defer os.Unsetenv("FIRESTORE_EMULATOR_HOST")
	ctx := context.Background()
	c, err := firestore.NewClient(ctx, "my-project")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.Doc("orders/o1").Set(ctx, map[string]any{"total": 42, "status": "new"}); err != nil {
		t.Fatal(err)
	}
	docs := fmt.Sprintf("http://localhost:%d/v1/projects/my-project/databases/(default)/documents", base+7)
	if got := waitForObject(t, docs+"/receipts/o1"); !strings.Contains(got, `"EUR"`) || !strings.Contains(got, `"orders/o1"`) {
		t.Errorf("receipt: %s", got)
	}
	page := fmt.Sprintf("http://localhost:%d/_gcp-local/api/v1/projects/my-project/summary", base)
	backstop := time.Now().Add(5 * time.Minute) // the service's first start pulls its image
	for {
		if res, err := http.Get(page); err == nil {
			body, _ := io.ReadAll(res.Body)
			res.Body.Close()
			if strings.Contains(string(body), `"Source":"documents orders/{orderId}"`) && strings.Contains(string(body), `"LastEvent":"1 event; last at`) &&
				strings.Contains(string(body), `, answered 200"`) {
				return
			}
			if time.Now().After(backstop) {
				t.Fatalf("the Eventarc trigger's delivery never showed in the summary:\n%s", body)
			}
		}
		time.Sleep(time.Second) // polling for the outcome; the backstop above bounds it
	}
}

// checkRun calls the service at both its URLs: under the run port's path,
// and at the root of its *.localhost name.
func checkRun(t *testing.T, base int, output func(string) string) {
	for _, u := range []string{output("web_url") + "/", fmt.Sprintf("http://web.europe-west1.my-project.localhost:%d/", base+6)} {
		res, err := http.Get(u)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode != 200 || !strings.Contains(string(body), "Congratulations") {
			t.Errorf("%s: %d %.200s", u, res.StatusCode, body)
		}
	}
	// Each request is in Cloud Logging, as Cloud Run logs it.
	waitForEntry(t, base, `log_id("run.googleapis.com/requests") resource.type="cloud_run_revision" resource.labels.service_name="web" httpRequest.status=200`)
}

// waitForEntry polls Cloud Logging until an entry matches filter, and
// returns what it read.
func waitForEntry(t *testing.T, base int, filter string) string {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"resourceNames": []string{"projects/my-project"}, "filter": filter})
	backstop := time.Now().Add(2 * time.Minute)
	for {
		res, err := http.Post(fmt.Sprintf("http://localhost:%d/v2/entries:list", base+14), "application/json", strings.NewReader(string(body)))
		if err == nil {
			got, _ := io.ReadAll(res.Body)
			res.Body.Close()
			if res.StatusCode == 200 && strings.Contains(string(got), `"insertId"`) {
				return string(got)
			}
		}
		if time.Now().After(backstop) {
			t.Fatalf("no log entry matches %s", filter)
		}
		time.Sleep(time.Second) // polling for the outcome; the backstop above bounds it
	}
}

// checkFunctions calls the HTTP function, and publishes an order for the
// Pub/Sub-triggered one, which records it in a bucket through the Cloud
// Storage client library; that write triggers the storage-triggered one. Each
// object showing up proves an event reached a function and the function
// reached gcp-local from its container.
func checkFunctions(t *testing.T, base int, output func(string) string) {
	res, err := http.Get(output("hello_url") + "?name=test")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 200 || string(body) != "Hello, test!" {
		t.Fatalf("hello: %d %s", res.StatusCode, body)
	}

	res, err = http.Post(fmt.Sprintf("http://localhost:%d/v1/projects/my-project/topics/orders:publish", base+2), "application/json",
		strings.NewReader(`{"messages":[{"data":"`+base64.StdEncoding.EncodeToString([]byte(`{"order":1}`))+`"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	var pub struct{ MessageIds []string }
	json.NewDecoder(res.Body).Decode(&pub)
	res.Body.Close()
	if len(pub.MessageIds) != 1 {
		t.Fatalf("publish: %d %v", res.StatusCode, pub)
	}
	// record-order saves the order; that write fires audit-order, which
	// writes an audit entry: a Pub/Sub trigger, then a storage trigger.
	order := fmt.Sprintf("http://localhost:%d/storage/v1/b/my-project-orders/o/orders%%2F%s.json?alt=media", base+1, pub.MessageIds[0])
	if got := waitForObject(t, order); got != `{"order":1}` {
		t.Errorf("recorded order: %s", got)
	}
	audit := fmt.Sprintf("http://localhost:%d/storage/v1/b/my-project-audit/o/audit%%2Forders%%2F%s.json?alt=media", base+1, pub.MessageIds[0])
	if got := waitForObject(t, audit); !strings.Contains(got, `"bucket":"my-project-orders"`) || !strings.Contains(got, `"size":"11"`) {
		t.Errorf("audit entry: %s", got)
	}
	// The function's structured log line is in Cloud Logging, read from the
	// container's output.
	waitForEntry(t, base, `log_id("run.googleapis.com/stdout") resource.labels.service_name="record-order" severity=NOTICE jsonPayload.message="order recorded"`)
}

// checkLogging writes entries as a client library would, then finds each
// where the config routes it: errors in Pub/Sub, payments entries (not the
// debug one) in their bucket's view, audit entries in the archive bucket,
// and health checks nowhere.
// checkMonitoring writes a point to the custom metric and an error to the
// checkout log, and reads both back as time series.
// checkMonitoringAlerts writes a value over the alert's threshold and waits,
// on gcp-local's real clock, for the incident to reach the webhook (a Cloud
// Storage object) and the Pub/Sub channel, and for the uptime check to have
// recorded a pass. The check that fails would also publish: the topic must
// hold only the backlog incident.
func checkMonitoringAlerts(t *testing.T, base int, output func(string) string) {
	if a := output("backlog_alert"); !strings.HasPrefix(a, "projects/my-project/alertPolicies/") {
		t.Errorf("alert policy name: %s", a)
	}
	api := fmt.Sprintf("http://localhost:%d/v3/projects/my-project/", base+portIndex("monitoring"))
	body := fmt.Sprintf(`{"timeSeries":[{"metric":{"type":"custom.googleapis.com/orders/backlog"},"resource":{"type":"global","labels":{"project_id":"my-project"}},
		"points":[{"interval":{"endTime":%q},"value":{"int64Value":"250"}}]}]}`, time.Now().UTC().Format(time.RFC3339Nano))
	res, err := http.Post(api+"timeSeries", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if res.Body.Close(); res.StatusCode != 200 {
		t.Fatalf("write time series: %d", res.StatusCode)
	}

	var hook struct {
		Version  string
		Incident map[string]any
	}
	raw := waitForObject(t, fmt.Sprintf("http://localhost:%d/storage/v1/b/my-project-incidents/o/incident.json?alt=media", base+1))
	if err := json.Unmarshal([]byte(raw), &hook); err != nil || hook.Version != "1.2" || hook.Incident["state"] != "open" ||
		hook.Incident["policy_name"] != "Order backlog" || hook.Incident["observed_value"] != "250" || hook.Incident["threshold_value"] != "100" {
		t.Errorf("webhook payload (%v): %s", err, raw)
	}

	pull := fmt.Sprintf("http://localhost:%d/v1/projects/my-project/subscriptions/alerts-worker:pull", base+portIndex("pubsub"))
	var msgs []map[string]any
	deadline := time.Now().Add(2 * time.Minute) // backstop; the pull itself waits for messages
	for len(msgs) == 0 && time.Now().Before(deadline) {
		res, err := http.Post(pull, "application/json", strings.NewReader(`{"maxMessages":10}`))
		if err != nil {
			t.Fatal(err)
		}
		var got struct {
			ReceivedMessages []struct{ Message struct{ Data string } }
		}
		json.NewDecoder(res.Body).Decode(&got)
		res.Body.Close()
		for _, m := range got.ReceivedMessages {
			data, _ := base64.StdEncoding.DecodeString(m.Message.Data)
			var v map[string]any
			json.Unmarshal(data, &v)
			msgs = append(msgs, v)
		}
	}
	if len(msgs) != 1 || msgs[0]["version"] != "1.2" || msgs[0]["incident"].(map[string]any)["policy_name"] != "Order backlog" {
		t.Errorf("Pub/Sub notifications: %v", msgs)
	}

	// The uptime check ran on its own and passed.
	filter := `metric.type="monitoring.googleapis.com/uptime_check/check_passed" AND metric.label.check_id="` + output("uptime_check_id") + `"`
	for deadline := time.Now().Add(2 * time.Minute); ; {
		q := url.Values{"filter": {filter}, "interval.startTime": {time.Now().UTC().Add(-time.Hour).Format(time.RFC3339)},
			"interval.endTime": {time.Now().UTC().Add(time.Minute).Format(time.RFC3339)}}
		res, err := http.Get(api + "timeSeries?" + q.Encode())
		if err != nil {
			t.Fatal(err)
		}
		var got struct {
			TimeSeries []struct {
				Points []struct{ Value struct{ BoolValue bool } }
			}
		}
		json.NewDecoder(res.Body).Decode(&got)
		res.Body.Close()
		if len(got.TimeSeries) == 1 && len(got.TimeSeries[0].Points) > 0 {
			if !got.TimeSeries[0].Points[0].Value.BoolValue {
				t.Errorf("the uptime check failed against %s", filter)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("no uptime check result: %+v", got)
		}
		time.Sleep(time.Second) // polling for the outcome; the deadline above bounds it
	}
}

func checkMonitoring(t *testing.T, base int, output func(string) string) {
	if a := output("queue_alert"); !strings.HasPrefix(a, "projects/my-project/alertPolicies/") {
		t.Errorf("alert policy name: %s", a)
	}
	if id := output("uptime_check_id"); !strings.HasPrefix(id, "shop-home-page-") {
		t.Errorf("uptime check ID: %s", id)
	}
	api := fmt.Sprintf("http://localhost:%d/v3/projects/my-project/", base+15)
	call := func(method, u, body string) []byte {
		req, _ := http.NewRequest(method, u, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode != 200 {
			t.Fatalf("%s %s: %d %s", method, u, res.StatusCode, b)
		}
		return b
	}
	now := time.Now().UTC()
	call("POST", api+"timeSeries", fmt.Sprintf(`{"timeSeries":[{"metric":{"type":"custom.googleapis.com/orders/queue_depth","labels":{"queue":"eu"}},
		"resource":{"type":"global","labels":{"project_id":"my-project"}},"points":[{"interval":{"endTime":%q},"value":{"int64Value":"42"}}]}]}`, now.Format(time.RFC3339Nano)))
	call("POST", fmt.Sprintf("http://localhost:%d/v2/entries:write", base+14), `{"logName":"projects/my-project/logs/checkout","resource":{"type":"global"},
		"entries":[{"severity":"ERROR","textPayload":"card declined"},{"severity":"INFO","textPayload":"paid"}]}`)

	// sum adds up the int64 points a filter matches over the last ten minutes.
	sum := func(filter string) (total int64, series int) {
		q := url.Values{"filter": {filter}, "interval.startTime": {now.Add(-10 * time.Minute).Format(time.RFC3339)},
			"interval.endTime": {time.Now().UTC().Add(time.Minute).Format(time.RFC3339)}}
		var got struct {
			TimeSeries []struct {
				Metric struct{ Labels map[string]string }
				Points []struct{ Value struct{ Int64Value string } }
			}
		}
		if err := json.Unmarshal(call("GET", api+"timeSeries?"+q.Encode(), ""), &got); err != nil {
			t.Fatal(err)
		}
		for _, ts := range got.TimeSeries {
			for _, p := range ts.Points {
				n, _ := strconv.ParseInt(p.Value.Int64Value, 10, 64)
				total += n
			}
		}
		return total, len(got.TimeSeries)
	}
	if total, n := sum(`metric.type="custom.googleapis.com/orders/queue_depth" AND metric.labels.queue="eu"`); total != 42 || n != 1 {
		t.Errorf("queue depth: %d in %d series, want 42 in 1", total, n)
	}
	if total, _ := sum(`metric.type="logging.googleapis.com/user/checkout-errors"`); total != 1 {
		t.Errorf("checkout errors counted: %d, want 1", total)
	}
}

func checkLogging(t *testing.T, base int, output func(string) string) {
	if w := output("errors_writer"); !strings.HasPrefix(w, "serviceAccount:service-") || !strings.HasSuffix(w, "@gcp-sa-logging.iam.gserviceaccount.com") {
		t.Errorf("writer identity: %s", w)
	}
	api := fmt.Sprintf("http://localhost:%d/v2/", base+14)
	post := func(path, body string) []byte {
		res, err := http.Post(api+path, "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode != 200 {
			t.Fatalf("%s: %d %s", path, res.StatusCode, b)
		}
		return b
	}
	post("entries:write", `{"logName":"projects/my-project/logs/payments-api","resource":{"type":"global"},"entries":[
		{"severity":"ERROR","labels":{"team":"payments"},"jsonPayload":{"message":"card declined","reason":"insufficient_funds"}},
		{"severity":"DEBUG","labels":{"team":"payments"},"textPayload":"retrying"},
		{"logName":"projects/my-project/logs/audit","textPayload":"ann signed in"},
		{"logName":"projects/my-project/logs/lb","httpRequest":{"requestUrl":"/healthz","status":200}}]}`)

	res, err := http.Post(fmt.Sprintf("http://localhost:%d/v1/projects/my-project/subscriptions/log-errors-alerts:pull", base+2), "application/json", strings.NewReader(`{"maxMessages":10}`))
	if err != nil {
		t.Fatal(err)
	}
	var pulled struct {
		ReceivedMessages []struct{ Message struct{ Data string } }
	}
	json.NewDecoder(res.Body).Decode(&pulled)
	res.Body.Close()
	if len(pulled.ReceivedMessages) != 1 {
		t.Fatalf("errors topic: %+v", pulled)
	}
	if data, _ := base64.StdEncoding.DecodeString(pulled.ReceivedMessages[0].Message.Data); !strings.Contains(string(data), "card declined") {
		t.Errorf("errors topic message: %s", data)
	}

	read := func(resource, filter string) string {
		body, _ := json.Marshal(map[string]any{"resourceNames": []string{resource}, "filter": filter})
		return string(post("entries:list", string(body)))
	}
	if got := read("projects/my-project/locations/europe-west1/buckets/payments/views/_AllLogs", ""); !strings.Contains(got, "card declined") || strings.Contains(got, "retrying") {
		t.Errorf("payments bucket: %s", got)
	}
	if got := read("projects/my-project/locations/europe-west1/buckets/payments/views/errors", ""); strings.Count(got, `"insertId"`) != 1 {
		t.Errorf("payments errors view: %s", got)
	}
	if got := read("projects/my-project", `log_id("lb")`); strings.Contains(got, "healthz") {
		t.Errorf("a health check was kept: %s", got)
	}

	res, err = http.Get(fmt.Sprintf("http://localhost:%d/storage/v1/b/my-project-log-archive/o?prefix=audit/", base+1))
	if err != nil {
		t.Fatal(err)
	}
	var objects struct{ Items []struct{ Name string } }
	json.NewDecoder(res.Body).Decode(&objects)
	res.Body.Close()
	if len(objects.Items) != 1 || !strings.HasSuffix(objects.Items[0].Name, "_S0.json") {
		t.Fatalf("archive: %+v", objects)
	}
}

// checkEventarc publishes an order and uploads a file, then waits for the
// console's summary to show that both triggers delivered to the service in
// Docker and it answered 200.
func checkEventarc(t *testing.T, base int, output func(string) string) {
	if sub := output("orders_subscription"); !strings.HasPrefix(sub, "projects/my-project/subscriptions/eventarc-europe-west1-orders-") {
		t.Errorf("subscription: %s", sub)
	}
	res, err := http.Post(fmt.Sprintf("http://localhost:%d/v1/projects/my-project/topics/orders:publish", base+2), "application/json",
		strings.NewReader(`{"messages":[{"data":"`+base64.StdEncoding.EncodeToString([]byte(`{"order":1}`))+`"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	res, err = http.Post(fmt.Sprintf("http://localhost:%d/upload/storage/v1/b/my-project-uploads/o?uploadType=media&name=in/a.txt", base+1), "text/plain", strings.NewReader("hello"))
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	page := fmt.Sprintf("http://localhost:%d/_gcp-local/api/v1/projects/my-project/summary", base)
	backstop := time.Now().Add(5 * time.Minute) // the service's first start pulls its image
	for {
		if res, err := http.Get(page); err == nil {
			body, _ := io.ReadAll(res.Body)
			res.Body.Close()
			if strings.Count(string(body), `"LastEvent":"1 event; last at`) == 2 && strings.Count(string(body), `, answered 200"`) == 2 {
				return
			}
			if time.Now().After(backstop) {
				t.Fatalf("deliveries never showed in the summary:\n%s", body)
			}
		}
		time.Sleep(time.Second) // polling for the outcome; the backstop above bounds it
	}
}

// waitForObject polls for an object (or document) written by a function and
// returns it.
func waitForObject(t *testing.T, objectURL string) string {
	t.Helper()
	backstop := time.Now().Add(5 * time.Minute) // a cold start under emulation is slow
	for {
		if res, err := http.Get(objectURL); err == nil {
			body, _ := io.ReadAll(res.Body)
			res.Body.Close()
			if res.StatusCode == 200 {
				return string(body)
			}
		}
		if time.Now().After(backstop) {
			t.Fatalf("%s never appeared", objectURL)
		}
		time.Sleep(time.Second) // polling for the outcome; the backstop above bounds it
	}
}

// inShard reports whether the i-th example (0-based) belongs to this run:
// GCP_LOCAL_IAC_SHARD=k/n runs every n-th example from the k-th (1-based),
// so CI can spread a tool's examples over n runners. Unset, it's every
// example.
func inShard(t *testing.T, i int) bool {
	v := os.Getenv("GCP_LOCAL_IAC_SHARD")
	if v == "" {
		return true
	}
	var k, n int
	if _, err := fmt.Sscanf(v, "%d/%d", &k, &n); err != nil || n < 1 || k < 1 || k > n {
		t.Fatalf("GCP_LOCAL_IAC_SHARD=%q: want k/n, such as 2/3", v)
	}
	return i%n == k-1
}

// importEach imports the example's resources one at a time with
// `terraform import`, and checks each one's state.
func importEach(t *testing.T, ex example, mustTF func(...string) string) {
	t.Helper()
	for _, im := range ex.imports {
		mustTF("state", "rm", im.addr)
		if out := mustTF("import", im.addr, im.id); !strings.Contains(out, "Import successful") {
			t.Errorf("import %s:\n%s", im.addr, out)
		}
		out := mustTF("state", "show", im.addr)
		for _, want := range im.shows {
			if !strings.Contains(out, want) {
				t.Errorf("imported %s lacks %q:\n%s", im.addr, want, out)
			}
		}
	}
}

// importAll takes the example's imports out of state and brings them back
// with import blocks, all in one apply: the provider's import and read are
// the same as `terraform import`'s, without three commands (and their
// provider starts) for each resource. The same apply writes back the
// Terraform-only settings an import can't read (force_destroy,
// deletion_protection, terraform_labels), so it may change resources in
// place, but must add and destroy nothing. Then each resource's state must
// show what it should.
func importAll(t *testing.T, dir string, ex example, mustTF func(...string) string) {
	t.Helper()
	var outputs map[string]string
	value := func(s string) string {
		name, ok := strings.CutPrefix(s, "output.")
		if !ok {
			return s
		}
		if outputs == nil {
			var err error
			if outputs, err = iactest.Outputs(mustTF("output", "-json")); err != nil {
				t.Fatal(err)
			}
		}
		return outputs[name]
	}
	blocks := make([]iactest.Import, len(ex.imports))
	addrs := make([]string, len(ex.imports))
	for i, im := range ex.imports {
		blocks[i], addrs[i] = iactest.Import{Addr: im.addr, ID: value(im.id)}, im.addr
	}
	shows := map[string][]string{}
	for _, im := range ex.imports {
		for _, want := range im.shows {
			shows[im.addr] = append(shows[im.addr], value(want))
		}
	}
	mustTF(append([]string{"state", "rm"}, addrs...)...)
	file := filepath.Join(dir, "acceptance_imports.tf")
	if err := os.WriteFile(file, []byte(iactest.ImportBlocks(blocks)), 0o644); err != nil {
		t.Fatal(err)
	}
	out := mustTF("apply", "-auto-approve", "-input=false")
	os.Remove(file)
	want := regexp.MustCompile(fmt.Sprintf(`Resources: %d imported, 0 added, \d+ changed, 0 destroyed`, len(ex.imports)))
	if !want.MatchString(out) {
		t.Errorf("import apply didn't match %q:\n%s", want, out)
	}
	shown := iactest.ResourceBlocks(mustTF("show"))
	for _, im := range ex.imports {
		for _, want := range shows[im.addr] {
			if !strings.Contains(shown[im.addr], want) {
				t.Errorf("imported %s lacks %q:\n%s", im.addr, want, shown[im.addr])
			}
		}
	}
}

// iacLaneSlots is how many stacks the acceptance test runs at once, on
// slots 1 to 4: a TEST_PORT_OFFSET's range has room for five.
const iacLaneSlots = 4

// activeExamples are the examples a tool runs: this shard's, but not the ones
// that build containers (GCP_LOCAL_DOCKER_TESTS=1, Terraform only), narrowed
// by TEST_EXAMPLES=alloydb,sql while working on one.
func activeExamples(t *testing.T, tool string) []example {
	var active []example
	only := strings.Split(os.Getenv("TEST_EXAMPLES"), ",")
	for i, ex := range examples {
		if !inShard(t, i) {
			continue
		}
		if os.Getenv("TEST_EXAMPLES") != "" && !slices.Contains(only, ex.dir) {
			continue
		}
		if !ex.docker || (os.Getenv("GCP_LOCAL_DOCKER_TESTS") == "1" && tool == "terraform") {
			active = append(active, ex)
		}
	}
	return active
}

// pluginCacheDir is a tool's Terraform plugin cache, one per concurrent copy
// of the suite (TEST_PORT_OFFSET). Its lanes share it: lockPluginCache keeps
// their inits from writing it at once.
func pluginCacheDir(t *testing.T, tool string) string {
	cache, err := os.UserCacheDir()
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(cache, "gcp-local-tests", "plugins-"+tool+"-"+firstNonEmptyEnv("TEST_PORT_OFFSET", "0"))
	os.MkdirAll(dir, 0o755)
	return dir
}

// lockPluginCache holds an exclusive lock on a plugin cache while init fills
// it: two inits writing the same provider at once corrupt it.
func lockPluginCache(t *testing.T, dir string) (unlock func()) {
	t.Helper()
	f, err := os.OpenFile(filepath.Join(dir, ".lock"), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		t.Fatal(err)
	}
	return func() {
		syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		f.Close()
	}
}

// iacAcceptance runs examples one after another on one stack.
func iacAcceptance(t *testing.T, tool string, slot int, pluginCache string, active []example) {
	s := newStack(t, slot)
	s.env = append(s.env, "TF_PLUGIN_CACHE_DIR="+pluginCache, "TF_IN_AUTOMATION=1",
		// With no lock file, Terraform's init reinstalls the provider into
		// the cache each time (1.2 s per example, measured), rewriting in
		// place a file other lanes are running; this reuses it untouched.
		"TF_PLUGIN_CACHE_MAY_BREAK_DEPENDENCY_LOCK_FILE=true",
		// Variables examples declare for local URLs; Terraform ignores the
		// ones a config doesn't declare.
		fmt.Sprintf("TF_VAR_report_url=http://localhost:%d/upload/storage/v1/b/my-project-reports/o?uploadType=media&name=hourly.json", s.base+1),
		fmt.Sprintf("TF_VAR_webhook_url=http://localhost:%d/upload/storage/v1/b/my-project-incidents/o?uploadType=media&name=incident.json", s.base+1),
		fmt.Sprintf("TF_VAR_check_port=%d", s.base+portIndex("monitoring")),
		"TF_VAR_check_path=/v3/projects/my-project/alertPolicies",
		fmt.Sprintf("TF_VAR_archive_url=http://localhost:%d/upload/storage/v1/b/my-project-order-archive/o?uploadType=media&name=latest.json", s.base+1))

	dirs := map[string]string{}
	for _, ex := range active {
		dir := t.TempDir()
		for _, f := range ex.files {
			data, err := os.ReadFile(filepath.Join("..", "..", "examples", "gcp", "terraform", ex.dir, f))
			if err != nil {
				t.Fatal(err)
			}
			os.MkdirAll(filepath.Dir(filepath.Join(dir, f)), 0o755)
			os.WriteFile(filepath.Join(dir, f), data, 0o644)
		}
		dirs[ex.dir] = dir
	}
	tfIn := func(dir string) (func(...string) (string, error), func(...string) string) {
		tf := func(args ...string) (string, error) {
			return s.runIn(dir, append([]string{tool}, append(args, "-no-color")...)...)
		}
		return tf, func(args ...string) string {
			t.Helper()
			out, err := tf(args...)
			if err != nil {
				t.Fatalf("gcp-local %s %s: %v\n%s", tool, strings.Join(args, " "), err, out)
			}
			return out
		}
	}

	func() {
		defer lockPluginCache(t, pluginCache)() // released even if an init fails the test
		for _, ex := range active {
			_, mustTF := tfIn(dirs[ex.dir])
			mustTF("init", "-input=false")
			if ex.docker {
				// Registered before start, so it runs after the stack is killed:
				// removes containers and function images even when the test fails
				// before destroy.
				t.Cleanup(func() { s.runErr("reset", "--yes") })
			}
		}
	}()
	config := map[string]any{}
	if slices.ContainsFunc(active, func(ex example) bool { return ex.disableVMContainers }) {
		config["compute"] = map[string]any{"vm_containers": "off"}
	}
	for _, ex := range active {
		maps.Copy(config, ex.config)
	}
	if len(config) > 0 {
		data, err := json.Marshal(config)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(s.home, "config.json"), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	s.start()

	for _, ex := range active {
		t.Run(ex.dir, func(t *testing.T) {
			dir := dirs[ex.dir]
			tf, mustTF := tfIn(dir)
			out := mustTF("apply", "-auto-approve", "-input=false")
			if !strings.Contains(out, fmt.Sprintf("Apply complete! Resources: %d added", ex.resources)) {
				t.Fatalf("apply:\n%s", out)
			}

			output := func(name string) string {
				// The output is the last line; the wrapper's notice (on stderr,
				// which runIn merges) comes before it.
				out := strings.Split(strings.TrimSpace(mustTF("output", "-raw", name)), "\n")
				return out[len(out)-1]
			}
			// The checks use clients without a token: with
			// GCP_LOCAL_IAM_ENFORCE=1 only the Terraform side is verified.
			checks := os.Getenv(gcplocal.EnvIAMEnforce) == ""
			if ex.afterApply != nil && checks {
				ex.afterApply(t, s.base, output)
			}
			if ex.afterRestart != nil && checks {
				s.stop()
				s.start()
				ex.afterRestart(t, s.base, output)
			}

			// No drift: the emulator returns what the provider wrote. Exit code 0
			// means no changes, 2 means changes (and checks the wrapper passes it through).
			out, err := tf("plan", "-detailed-exitcode", "-input=false")
			if err != nil {
				t.Fatalf("plan after apply should report no changes (%v):\n%s", err, out)
			}

			if ex.importEach {
				importEach(t, ex, mustTF)
			} else if len(ex.imports) > 0 {
				importAll(t, dir, ex, mustTF)
			}

			if ex.afterImports != nil {
				ex.afterImports(t, s.base, mustTF)
			}
			if ex.beforeDestroy != nil {
				ex.beforeDestroy(t, s.base)
			}
			if out := mustTF("destroy", "-auto-approve", "-input=false"); !strings.Contains(out, fmt.Sprintf("Destroy complete! Resources: %d destroyed", ex.resources)) {
				t.Errorf("destroy:\n%s", out)
			}
			res, err := http.Get(ex.leftURL(s.base))
			if err != nil {
				t.Fatal(err)
			}
			var list map[string][]any
			json.NewDecoder(res.Body).Decode(&list)
			res.Body.Close()
			if len(list[ex.listKey]) != 0 {
				t.Errorf("left after destroy: %v", list[ex.listKey])
			}

			// The user's directory: no override left behind, no real .terraform touched.
			if _, err := os.Stat(filepath.Join(dir, iac.OverrideFile)); !os.IsNotExist(err) {
				t.Errorf("override left behind: %v", err)
			}
			if _, err := os.Stat(filepath.Join(dir, ".terraform")); !os.IsNotExist(err) {
				t.Errorf(".terraform was created: %v", err)
			}
			if _, err := os.Stat(filepath.Join(dir, iac.StateFile)); err != nil {
				t.Errorf("local state file missing: %v", err)
			}
		})
	}

	// Calls the override can't redirect (here, an aliased provider block with
	// its own credentials) are blocked, not sent to Google. It uses the
	// storage example's directory, so it runs when that example does.
	dir, ok := dirs["storage"]
	if !ok {
		s.stop()
		return
	}
	tf, _ := tfIn(dir)
	os.WriteFile(filepath.Join(dir, "aliased.tf"), []byte(`
provider "google" {
  alias        = "elsewhere"
  project      = "my-project"
  access_token = "pretend-real-token"
}
data "google_storage_bucket" "real" {
  provider = google.elsewhere
  name     = "some-real-bucket"
}
`), 0o644)
	out, err := tf("plan", "-input=false")
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || !strings.Contains(out, "gcp-local blocked a call to storage.googleapis.com:443") {
		t.Errorf("aliased provider should be blocked (%v):\n%s", err, out)
	}
	os.Remove(filepath.Join(dir, "aliased.tf"))

	s.stop()
}

func TestTerraformRefusesForeignOverride(t *testing.T) {
	if _, err := exec.LookPath("terraform"); err != nil {
		t.Skip("terraform isn't installed")
	}
	s := newStack(t, 3)
	dir := t.TempDir()
	foreign := filepath.Join(dir, iac.OverrideFile)
	os.WriteFile(foreign, []byte("# mine\n"), 0o644)
	out, err := s.runIn(dir, "terraform", "init")
	if err == nil || !strings.Contains(out, "wasn't written by gcp-local") {
		t.Errorf("got %v:\n%s", err, out)
	}
	if data, _ := os.ReadFile(foreign); string(data) != "# mine\n" {
		t.Errorf("foreign override changed: %q", data)
	}
}

func firstNonEmptyEnv(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}

func TestInShardSplitsEveryExampleOnce(t *testing.T) {
	for i := range 10 {
		hits := 0
		for k := 1; k <= 3; k++ {
			t.Setenv("GCP_LOCAL_IAC_SHARD", fmt.Sprintf("%d/3", k))
			if inShard(t, i) {
				hits++
			}
		}
		if hits != 1 {
			t.Errorf("example %d is in %d of 3 shards, want 1", i, hits)
		}
	}
	t.Setenv("GCP_LOCAL_IAC_SHARD", "")
	if !inShard(t, 7) {
		t.Error("without a shard, every example runs")
	}
}
