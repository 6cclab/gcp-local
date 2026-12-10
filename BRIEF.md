# stackyard: design brief

stackyard runs Google Cloud (gcp-local), AWS (aws-local) and GitHub Actions (github-local) on your
machine. Most of this brief is gcp-local's; aws-local's and github-local's are in their docs.

## What It Is
A local emulator stack for GCP (Google Cloud Platform) services, modeled after LocalStack's approach for AWS. Enables developers to use real GCP client SDKs locally with zero configuration changes — just point at `localhost` and get working responses.

## The Problem
Developers need to test GCP-dependent code locally:
- Real GCP calls incur costs (even at $0 tiers, quotas apply)
- Integration testing against production is slow/risky
- Mocking the full GCP API surface is tedious
- Local development workflows require real-ish service behavior

## The Solution
`gcp-local` runs lightweight emulated services on localhost that implement real GCP REST API contracts. Use real `google-cloud-go` client libraries pointing at `localhost:9001` instead of production endpoints.

## Target User
Backend developers building applications on Google Cloud who need local testing capabilities, CI/CD pipeline emulation, or just want to iterate faster without hitting the cloud.

## Core Services (Phase 1)
1. **Cloud Storage** - Bucket/object CRUD, presigned URLs, ACLs (High fidelity)
2. **Pub/Sub** - Topics/subscriptions, publish/subscribe, ack/nack, push/pull (Medium-High)
3. **Secret Manager** - Secret CRUD, versioning, encrypted at rest (High)
4. **IAM** - Service accounts, role assignments (Medium)
5. **Functions/Cloud Run** - Deploy/invoke serverless functions (Medium)

## Infrastructure as Code
Teams bootstrap GCP with IaC, so gcp-local must accept the same code. The goal: the Terraform (or
OpenTofu) config that builds a real project builds the local stack too, with no edits to it.

- **Terraform / OpenTofu (primary).** `stackyard gcp terraform <args>` and `stackyard gcp tofu <args>` wrap
  the tool. For the length of one command they add `gcp_local_override.tf` (Terraform merges
  `*_override.tf` files into the config), then remove it. The override:
  - forces a `local` backend (`gcp-local.tfstate`), so a local run never reads or writes the team's
    real remote state;
  - sets the provider's placeholder `access_token` and every `*_custom_endpoint` the installed provider
    version has (read from `providers schema -json`, so the list always matches the version).
    Emulated APIs point at their service; every other API points at the **gateway** (base port, 9000).

  The wrapper also keeps its own `TF_DATA_DIR` (`.terraform-gcp-local/`), so the real `.terraform/`
  is never reconfigured, and (outside `init`, which downloads providers) routes all other traffic
  through the gateway as an HTTP proxy, which refuses it. A call the override can't redirect (an aliased provider block, a token exchange, a
  remote state read) fails with "gcp-local blocked a call to <host>" instead of reaching Google.
- **Gateway.** Answers the project lookups most configs make through `data "google_project"`
  (Resource Manager `projects.get`, Cloud Billing `billingInfo`), stores project IAM policies
  (Resource Manager `getIamPolicy`/`setIamPolicy`, behind `google_project_iam_*`), and answers every
  API gcp-local doesn't emulate with 501 naming the API.
- **Fields gcp-local doesn't model** (bucket `lifecycle`, `cors`, `website`, `logging`; object
  `customTime`, holds, …) are stored as sent and returned unchanged, so Terraform reads back what it
  wrote and sees no drift. Their behaviour isn't emulated. Pub/Sub stores whole topics and
  subscriptions this way, so every field round-trips.
- **Pulumi, gcloud and others.** `pulumi-gcp` is built from the same Terraform provider and takes the
  same endpoint settings; gcloud has `api_endpoint_overrides`. Documented, and tested once the tools
  are part of CI.

Known limits: the override covers provider blocks named `google` and `google-beta`; aliased blocks
and other local names aren't redirected, so their calls are blocked by the gateway rather than
served.

Acceptance bar, per service, as part of that service's phase: `apply` creates its resources, a
second `plan` reports no changes, `import` works for the resources the provider can import, and
`destroy` removes everything. Tested against both Terraform and OpenTofu
(`cmd/stackyard/gcp/terraform_test.go`).

## Tech Stack
- **Language**: Go 1.23+
- **CLI Framework**: `github.com/spf13/cobra`
- **Database**: SQLite (via `modernc.org/sqlite`, pure Go)
- **HTTP Server**: Standard library `net/http`, custom middleware. Unencrypted HTTP/2 is on, so gRPC
  clients connect to the same ports as REST clients
- **gRPC**: `google.golang.org/grpc`, for APIs whose client libraries use gRPC (Pub/Sub). Their REST
  API is transcoded from the `google.api.http` annotations in the API's protos (`pkg/gcp/rest`), so one
  implementation answers both
- **Serialization**: `encoding/json`, `golang.org/x/net/html/charset` for text

## Architecture
Single binary with embedded per-service HTTP servers on dedicated ports:
```
localhost:9000 → Gateway          (project lookups, "not emulated" answers, network guard, console)
localhost:9001 → Cloud Storage (REST API)
localhost:9002 → Pub/Sub          (gRPC for client libraries and REST, on one port)
localhost:9003 → Functions        (Cloud Functions v2 API, gRPC and REST; function URLs proxied to containers)
localhost:9004 → IAM              (service accounts; gRPC and REST, on one port)
localhost:9005 → Secret Manager   (gRPC and REST, on one port)
```

Each service shares a persistent state directory (`~/.gcp-local/projects/<project>/`).

## Data Model
- **Metadata**: SQLite per-project databases for topics, buckets, secrets, policies
- **Blob data**: One file per object generation under `projects/<p>/storage/<bucket>/`. Not a gsutil-style
  tree: GCS allows names a filesystem can't hold (`a` next to `a/b`, names ending in `/`)
- **Pub/Sub messages**: SQLite too, one row per message per subscription, holding its lease, deadline
  and delivery attempts. Retention and deadlines run on the service's clock, so tests can step it
- **Secret values**: encrypted with AES-256-GCM, with a key generated on first start and kept in the
  state directory (`secretmanager.key`, mode 0600). It keeps values out of the database file, not away
  from anyone who can read your home directory. `reset` leaves the key in place
- **IAM policies**: one table per project database (`pkg/gcp/iampolicy`), shared by every service that has
  resources with policies: buckets, topics, subscriptions, secrets, service accounts, projects
- **Functions**: specs and long-running operations in SQLite; each build is a Docker image
  (`gcp-local-fn/<state key>/<project>/<region>/<function>`), and the last build's log is under
  `projects/<p>/functions/`. Containers are started on the first call and removed on stop
- **Persistence**: Every change is written through to SQLite, so nothing is lost on a crash or
  restart; `stackyard gcp reset` clears all, function images included

## Auth Model
No real GCP credentials needed. A local config file (`~/.gcp-local/config.json`) defines projects and endpoints. All endpoints bypass auth checks — purely for development/testing.

CLI commands:
```bash
stackyard gcp start    # Start all services (foreground)
stackyard gcp stop     # Graceful shutdown
stackyard gcp status   # Show running state + project info
stackyard gcp config PROJECT  # Set default project
stackyard gcp reset [--project]  # Wipe state and function images (while running: through the admin API, as snapshot restore)
stackyard gcp terraform|tofu ... # Run IaC against gcp-local
```

## Directory Structure
Tests sit next to the code they test (`*_test.go`), so unit tests can reach unexported rules.
```
gcp-local/
├── cmd/stackyard/gcp/       # CLI: start, stop, status, config, reset, terraform/tofu/firebase wrappers
│                          # (plus the CLI and IaC acceptance tests)
├── pkg/gcp/gcplocal/        # Shared: config, server lifecycle, SQLite helpers, run state
├── pkg/gcp/gateway/           # Project lookups and IAM, "not emulated" for every other API
├── pkg/console/           # Management console: its API, the proxy, the embedded app (dist/)
│   └── gencatalog/        # Writes catalog.json from Google's discovery documents
├── web/                   # The console's React app (Vite, Vitest, Playwright)
├── pkg/gcp/client/            # SetEndpoints: points google-cloud-go at a running gcp-local
├── pkg/iac/               # Renders the Terraform override from the provider schema
├── pkg/gcp/rest/              # REST → gRPC transcoding from google.api.http annotations
├── pkg/gcp/iampolicy/         # IAM policies for every service's resources (etags, masks, validation)
├── pkg/gcp/storage/           # Cloud Storage: buckets, objects, uploads, ACLs, signed URLs, IAM
├── pkg/gcp/pubsub/            # Pub/Sub: topics, subscriptions, delivery, push, dead letters
├── pkg/gcp/secretmanager/     # Secret Manager: secrets, versions, encryption
├── pkg/gcp/iam/               # IAM: service accounts, keys
├── pkg/gcp/functions/         # Cloud Run functions
│   ├── service.go         # Functions API, operations, deploys
│   ├── invoke.go          # Function URLs, cold starts, Pub/Sub events as CloudEvents
│   ├── runtime.go         # Docker: buildpacks builds and containers
│   └── rules.go           # Pure rules: names, validation, defaults, build env, archives
├── examples/gcp/terraform/    # Terraform configs used by the IaC acceptance tests
├── README.md
├── BRIEF.md               # This document
└── go.mod
```

## Phase Plan
### Phase 1: Foundation + Cloud Storage
- Project scaffold, cobra CLI, package structure
- Server lifecycle manager (`pkg/gcp/gcplocal/server.go`)
- Config loader (`~/.gcp-local/config.json`)
- **Cloud Storage** — full bucket CRUD, object CRUD, presigned URLs, ACLs

### Phase 1b: IaC foundation (done after Phase 1, before Phase 2)
- `stackyard gcp terraform` / `stackyard gcp tofu` wrappers, and the gateway
- Cloud Storage meets the IaC acceptance bar (`google_storage_bucket`, `google_storage_bucket_object`,
  bucket and object ACL resources)

### Phase 2: Pub/Sub
- **Pub/Sub** — topics, subscriptions, publish/subscribe, ack/nack, push/pull
- Message queue persisted in SQLite, with retention, ack deadlines and redelivery
- Integration tests for pull and push delivery modes
- IaC acceptance bar for topics and subscriptions

Built: the Publisher and Subscriber APIs over gRPC (`PUBSUB_EMULATOR_HOST`) and REST (`/v1/`), on one
port. Pull, streaming pull and push (wrapped and unwrapped payloads; 102, 200, 201, 202 and 204
acknowledge). Ack, nack, deadline extension, and redelivery when a deadline passes. Retry-policy
backoff, dead-letter topics with delivery attempts, subscription filters, ordering keys, retention,
detach, and a deleted topic's subscriptions moving to `_deleted-topic_`. Push retries back off from
10s to 600s even without a retry policy; real Pub/Sub's push backoff isn't documented in the API, so
this is a guess. Stopping the stack ends open streams with UNAVAILABLE, which clients retry.
Topics, subscriptions and dead-letter topics can be in different projects (each is stored in its own
project's state; `pkg/gcp/pubsub/crossproject_test.go`, `examples/gcp/terraform/pubsub-cross-project`).

BigQuery and Cloud Storage subscriptions: built in wave 2 (`pkg/gcp/pubsub/export.go`, `exportrules.go`).
An export loop beside the push loop leases messages, writes them, acks what was written and nacks the
rest with the retry backoff. BigQuery through `pkg/gcp/bigquery/insert.go` (`TableColumns`, `InsertRows`:
into an existing table, never creating or widening it): `data`, `write_metadata`, `use_table_schema`,
`use_topic_schema` (Avro and proto), `drop_unknown_fields` (top level). Cloud Storage: batches by
`max_duration`, `max_bytes` and `max_messages` on the service clock, kept in memory and flushed on stop;
text or Avro. Phase 39 builds on these export and delivery paths. Topic and subscription IAM was
added in Phase 3. Topic retention, `retain_acked_messages`, seek and snapshots arrived in Phase 25.

### Phase 3: Secret Manager + IAM
- **Secret Manager** — secret CRUD, versioning, encrypted storage
- **IAM** — service accounts, role assignments
- Persistence wiring across all services
- IaC acceptance bar for secrets, service accounts and IAM bindings (including the `*_iam_member`
  resources on buckets, topics and secrets)

Built:
- **Secret Manager**: secrets, versions (add, access, enable, disable, destroy), `latest` and version
  aliases, CRC32C checks, etags, update masks and IAM policies, over gRPC and REST. Client libraries
  have no emulator variable for it: point the client at the port with `option.WithEndpoint`, no
  authentication and an insecure gRPC connection.
- **IAM**: service accounts (create, get by email or unique ID, list, patch, enable, disable,
  delete), keys (real RSA keys: the JSON key file is returned once and the private key isn't stored)
  and IAM policies on service accounts, over gRPC and REST. Terraform reaches it through both
  `iam_custom_endpoint` and `iam_beta_custom_endpoint`.
- **Role assignments** are IAM policies, stored per resource: projects (on the gateway), buckets
  (`/b/{bucket}/iam`), topics and subscriptions, secrets, service accounts. Etags guard
  read-modify-write, so concurrent `*_iam_member` changes don't lose each other. Policies are
  stored and returned, never enforced, and `testIamPermissions` allows everything.
- **Persistence**: every service writes through to SQLite. Services share a project's database, so
  migrations and the switch to WAL are safe when several services open it at once.

Phase 3 left out custom roles, service account undelete, key upload, signBlob and signJwt, workload
identity, regional secrets, secret rotation, filters on list calls, secret expiry and
`version_destroy_ttl`, and returned project IDs in secret names. Custom roles came with Phase 31;
the rest is in Phase 39.

The Terraform provider waits on its own after creating a service account (10s), a key (10s) and each
IAM member (3s; 6s for project members), so the IAM example takes about 30s to apply even though
every call returns at once.

### Phase 4: Functions + Polish
- **Functions** — deploy/list/invoke/delete via HTTP handlers
- IaC acceptance bar for functions
- Client injection helper (`SetEndpoints(project string)` for google-cloud-go)
- Dashboard for inspection/debugging
- Documentation, examples, README

Built:
- **Functions**: the Cloud Functions v2 API (create, get, list, update, delete, upload URLs,
  runtimes, IAM policies) with long-running operations, over gRPC and REST. Deploying reads the zip
  from Cloud Storage and builds it with Google's buildpacks in Docker (`gcr.io/buildpacks/builder`,
  run through the `pack` CLI in a container, so only Docker is needed). A change to the service
  config alone redeploys without a rebuild. Calls to `http://localhost:9003/PROJECT/REGION/FUNCTION`
  start the function's container if it isn't running and are proxied to it, retrying while a new
  container starts. Containers get the emulator variables (through `host.docker.internal`), the
  function's environment variables and its secret environment variables, read from Secret Manager.
- **Pub/Sub triggers**: deploying creates a push subscription on the topic (and the topic, when the
  trigger names none), and each push reaches the function as a binary-mode CloudEvent, as Eventarc
  sends it. `RETRY_POLICY_RETRY` hands failures back to Pub/Sub for redelivery; otherwise they're
  acknowledged. An update that keeps the topic keeps the subscription and the messages waiting in
  it.
- **IaC**: `google_cloudfunctions2_function` and its IAM resources, through
  `cloudfunctions2_custom_endpoint`. The functions example runs in the acceptance test with
  `STACKYARD_DOCKER_TESTS=1` (Terraform only: OpenTofu adds nothing here, and builds take minutes).
- **Client helper**: `pkg/gcp/client.SetEndpoints(project)` finds the running gcp-local, sets
  `STORAGE_EMULATOR_HOST`, `PUBSUB_EMULATOR_HOST` and `GOOGLE_CLOUD_PROJECT`, and returns gRPC and REST
  client options for the other services. It returns an `*Endpoints` as well as the error, since
  those services have no emulator variable.
- **Dashboard** at `http://localhost:9000/_gcp-local/`: per project, buckets and objects (with
  download links), topics and subscriptions with their backlogs and delivery attempts, secrets
  (never their values), service accounts, and functions with their state, container and build log.
  Read-only; reload to refresh. Replaced by the console (Phase 23).
- **Docs**: README, and a README per Terraform example.

Phase 44 describes the current function runtime limits, invocation and event delivery. Builds
from source repositories remain unsupported. On arm64, the builder and function images run
under amd64 emulation.

### Phase 5: Cloud Storage triggers
- **Bucket notifications** — Pub/Sub notification configs on buckets
- **Storage triggers** — functions that run for object changes, as Eventarc delivers them

Built:
- **Notifications**: notification configs (`/b/{bucket}/notificationConfigs`: insert, list, get,
  delete) with event types, an object name prefix, custom attributes and the `JSON_API_V1` or
  `NONE` payload. Object writes, overwrites, deletes and metadata updates publish to their topics
  with Cloud Storage's attributes (`eventType`, `bucketId`, `objectId`, `objectGeneration`,
  `overwroteGeneration` and so on). An overwrite reports the old generation deleted (archived, with
  versioning) and then the new one finalized. Publishing happens before the write returns; a
  notification whose topic is gone is dropped, as in Cloud Storage. `GET /projects/{p}/serviceAccount`
  returns the project's Cloud Storage service agent, which IaC grants publish rights.
- **Storage triggers**: a function with a `google.cloud.storage.object.v1.*` trigger and a `bucket`
  filter gets an Eventarc topic, a notification on the bucket for that event type, and a push
  subscription. Each change reaches the function as a CloudEvent with the object resource as its
  data (`ce-source //storage.googleapis.com/projects/_/buckets/B`, `ce-subject objects/NAME`).
  Updating the function keeps all three while the bucket and event type stay the same; deleting it
  removes them. Topics gcp-local creates for Pub/Sub triggers without a topic are now removed with
  the function too.
- **IaC**: `google_storage_notification` and `data.google_storage_project_service_account` (in the
  storage example), and a storage-triggered function in the functions example, fired by another
  function's write.
- **Fixed along the way**: Pub/Sub accepts messages with attributes and no data.

Phase 43 adds Eventarc object name path filters and metadata-update notifications for object ACL changes.

Fixed along the way: Cloud Storage now accepts the open-ended `Content-Range: bytes N-*/*` the
Node.js client sends for single-request uploads, and `STORAGE_EMULATOR_HOST` is printed as a URL
(`http://…`), since the Node.js client reads a bare `host:port` as https.

### Phase 6: Cloud Run services
- **Services** — `google_cloud_run_v2_service` deploys a user's image, as Cloud Run does

Built:
- **Cloud Run Admin API**: v2 REST and gRPC on port 9006 for services, revisions, operations, and
  service IAM policies. The v1 API serves domain mappings and the service deployment paths used by
  gcloud. The revision delete operation removes revisions that are eligible for deletion.
- **Revisions and serving**: an image or template change creates a revision. Local images are used
  as-is and other images are pulled. Requests reach the service by path or `*.localhost` host.
  Traffic weights select immutable revisions, and tagged URLs can reach revisions at 0%. The API
  reports resolved traffic statuses.
- **Instances**: sidecars share the ingress container's network namespace. Dependency order and
  startup probes gate readiness. Liveness probes replace unhealthy instances. The shared HTTP
  container pool honors request concurrency and maximum instances, keeps revision minimums warm,
  queues at capacity, and stops spare instances when idle.
- **Volumes**: in-memory empty directories, Secret Manager files, Cloud Storage bucket directories,
  and Cloud SQL sockets. Cloud Storage writes go directly to generation files. An NFS mount fails
  startup with a specific error. VPC access and Direct VPC egress are stored without a data plane.
- **Access**: invoker IAM consumes gcp-local-issued ID tokens. Internal ingress distinguishes
  local service callers and the local load balancer. Domain mapping status includes DNS records.
- **Source builds**: staged Dockerfile archives build in Docker and push to local Artifact Registry.
  Cloud Run serves build submission and the Cloud Build status polling used for that flow.
- **IaC**: `examples/gcp/terraform/run` covers service IAM, sidecars, volumes, probes, scaling, a
  tagged traffic split after a second deployment, and a domain mapping.

Cloud Run jobs are implemented separately. Worker pools, GPUs, and Cloud Run for Anthos are
outside the emulator.

### Phase 7: Firestore
- **Firestore** — documents, queries, transactions and listeners, for client libraries and IaC
- **Firestore triggers** — functions that run for document changes

Built:
- **Google's emulator, not a rewrite**: gcp-local runs the Firestore emulator from the Cloud SDK
  image (pinned: `google-cloud-cli:594.0.1-emulators`, arm64 and amd64) in Docker, behind port 9007,
  and proxies gRPC (over HTTP/2) and REST (over HTTP/1.1: the emulator's REST API refuses JSON over
  HTTP/2). Query, transaction and listener behaviour is Google's. The emulator starts with the first
  request for data, so a stack that doesn't use Firestore doesn't run it. Tokens that aren't Firebase
  ID tokens (Terraform's, gcloud's) get admin access, as server client libraries do; requests with an
  ID token or none are checked against the security rules loaded into the emulator.
- **Persistence**: the emulator keeps data in memory and doesn't export on SIGTERM, so gcp-local
  calls its export API per database: a few seconds after a write and when it stops, into
  `projects/P/firestore/DATABASE/export-N` (run as the user, so the files are theirs). On start it
  imports the newest complete export. The databases to save are the ones requests named (the
  `google-cloud-resource-prefix` header client libraries send, or the REST path) or the Admin API
  created. A check at start makes sure Docker shares the state directory, since Docker mounts an
  empty folder for one it may not share.
- **Admin API** (gRPC and REST): databases (create, get, list, update, delete, with delete
  protection; deleting one clears its documents), indexes (ending on `__name__`, duplicates
  refused) and fields (index config, TTL). Operations are recorded under
  `projects/P/databases/D/operations`. See the Firestore and Datastore Admin phase below for
  index enforcement and operations that now advance on the clock.
- **Triggers**: functions take `google.cloud.firestore.document.v1.{created,updated,deleted,written}`
  (and `.withAuthContext`) with `database`, `document` (exact or `match-path-pattern`) and
  `namespace` filters. gcp-local registers each with the emulator's trigger API, and again each
  time the emulator starts. The emulator posts every change to the Firestore port, which routes it to
  the function (Eventarc triggers share the routing: Phase 27).
- **IaC**: `examples/gcp/terraform/firestore`: `google_firestore_database`, `google_firestore_index`,
  `google_firestore_field` (TTL), `google_firestore_document`, a function that writes a receipt
  for each new order, and (Phase 27) an Eventarc trigger on the same collection.

TTL (wave 2): `ttlConfig` fields are swept every minute (`Options.TTLInterval`, injected clock) once
the emulator runs; expired documents are deleted through its REST API (`pkg/gcp/firestore/ttl.go`), so
delete triggers fire. Field paths with backticks or dots weren't tried.

The Firestore and Datastore Admin phase adds index requirements, backups, managed transfers,
named database coverage, and rules persistence. MongoDB compatibility is out of scope.

### Phase 8: Load balancers
- **External Application Load Balancer** — the Compute resources Terraform makes one from, and the
  load balancer itself, routing to Cloud Run services, functions and buckets

Built:
- **Compute API, load balancing part** (REST on port 9008, under `/compute/v1/`): global addresses,
  global forwarding rules, target HTTP and HTTPS proxies, URL maps, backend services, backend
  buckets, regional network endpoint groups, SSL certificates, and global and regional operations.
  Changes finish at once and return a `DONE` operation, as Compute's own operations look. References
  are stored as self links, must point at resources that exist, and a resource something uses can't
  be deleted (Compute's `resourceInUseByAnotherResource`, so Terraform's delete order matters as it
  does in Google Cloud). Fingerprints are checked on update. Defaults Compute fills in come back the
  same, so a plan after apply shows no changes. Every other Compute API answers 501.
- **No separate proxy**: the load balancer is a Go reverse proxy inside gcp-local, like the Cloud
  Run and functions proxies. Each global forwarding rule listens on its own port from
  `port_base + 100`, kept in `compute_ports` so it survives restarts. Every request reads the rule,
  proxy and URL map, so changes apply at once.
- **Routing** (`pkg/gcp/compute/urlmap.go`, unit tested as a pure function): host rules (exact, then the
  longest wildcard, then `*`; a `.localhost` suffix is ignored), route rules by priority (prefix,
  full path, regex, header and query matches, `invert_match`, `ignore_case`), path rules by longest
  match, weighted backend services, redirects (`https_redirect`, host, path, prefix, `strip_query`,
  response codes), prefix and host rewrites, request and response header actions, the backend
  service's custom headers, and the route's or backend's timeout. Requests get `X-Forwarded-For`,
  `X-Forwarded-Proto` and `Via: 1.1 google`.
- **Backends**: serverless network endpoint groups for Cloud Run services and functions, reached
  in-process with the path unchanged; backend buckets, with the bucket's `website` settings (main
  page and 404 page).
- **IaC**: `examples/gcp/terraform/loadbalancer`: a website bucket and a Cloud Run API behind an HTTPS
  load balancer with a managed certificate, and an HTTP load balancer that redirects to HTTPS.

Built (global external load balancer extension): HTTPS forwarding rules terminate TLS with SNI,
self-managed certificates, managed certificates issued by the local CA (`lb-ca.pem` in the state
directory), Certificate Manager maps and SSL policies. VM instance groups and zonal
`GCE_VM_IP_PORT` endpoints receive traffic over published ports. Health checks run on Compute's tick
and backend service `getHealth` reports their state. Traffic excludes unhealthy endpoints while
healthy endpoints are available. Serverless NEG URL masks, path templates, retries, CORS, cookie
and header affinity, client IP affinity, fault injection and mirroring are implemented. The
`loadbalancer-vm` Terraform example covers the global Compute resources.

Built (regional and network load balancers): regional external and internal HTTP(S) listeners
use the same URL map engine and `compute_ports` allocator as global rules. Managed regional
rules require a proxy-only subnet. Internal listeners publish a Docker host address on their
allocated port. Global and regional TCP and SSL proxies use healthy endpoints. Regional TCP
and UDP passthrough rules support backend services and legacy target pools with client tuple
affinity. Internet and hybrid NEGs connect to the host-reachable origins. Traffic Director
gRPC proxy resources validate URL map references and are stored without xDS serving.

Built (backend policies): Cloud Armor applies source IP and CEL rules, redirects, throttling and
rate-based bans, including backend bucket edge policies. WAF rule sets are represented by
expressions that evaluate false. IAP uses local Google identity tokens, backend service IAM
grants and signed assertions. Cloud CDN supports memory caching, cache keys and TTLs, negative
caching, URL map invalidation and signed URLs and cookies. Backend rate, connection and
estimated utilization limits spill traffic to available endpoints. App Engine backends,
Cloud Armor Adaptive Protection and threat intelligence, Media CDN and xDS are out of scope.

### Phase 9: Project setup
- **Enabled APIs** — `google_project_service`, which nearly every real config has

Built:
- **Service Usage API** (REST, mounted on the gateway at `/service_usage/v1/`, the path the
  Terraform override already sent it to): get, list (with `state:ENABLED`/`state:DISABLED` filters),
  batch get, enable, batch enable, disable, and operations, which finish at once. States are stored
  per project and named with the project number, as Google names them. See the Phase 9 follow-up
  below for dependency handling, consumer quotas and opt-in enforcement.
- **System parameters**: REST handlers now ignore `fields`, `quotaUser` and the other parameters
  every Google API takes (the provider sends `fields` when it lists services).
- **IaC**: `examples/gcp/terraform/iam` enables two APIs, one with `disable_on_destroy`.
- **VPC networking**, stored in the Compute API's generic store: networks (with peering, which is
  `ACTIVE` once both networks peer, `INACTIVE` otherwise), subnetworks (CIDR checked, gateway
  address, secondary ranges, private Google access, range expansion), firewalls, routers (Cloud
  NAT and BGP), routes and regional addresses (an internal one takes the next free IP of its
  subnetwork; a global `VPC_PEERING` range gets a `10.x` range). Defaults come back as Compute
  writes them (MTU 1460, regional routing, ingress `0.0.0.0/0`, NAT timeouts), so plans after apply
  show nothing. PATCH is a JSON merge patch (a list replaces the list).
- **Lookups**: regions and zones (Google Cloud's list, filtered by region for
  `data "google_compute_zones"`), and the project's Compute settings with its default service
  account. IAM answers for Google's default service accounts (Compute Engine's
  `NUMBER-compute@developer.gserviceaccount.com`, App Engine's `PROJECT@appspot.gserviceaccount.com`)
  without their being created.
- **IaC**: `examples/gcp/terraform/network`: a custom-mode network, a subnetwork with secondary ranges,
  three firewall rules, a router with NAT, an internal address, a private services range, a route,
  and a two-way peering.

Built in the Phase 9 follow-up:

- Auto-mode networks create the published regional subnetworks. Custom-mode conversion keeps
  the generated subnetworks, and legacy networks store their single IPv4 range. Subnet range
  changes reject overlapping primary or secondary ranges, including routes exchanged by active
  peerings. REST PATCH retains JSON field presence, so an empty list or null can clear a field.
- Compute stores hierarchical and network firewall policy rules and associations, VPN gateways and
  tunnels, Interconnects and attachments, and Shared VPC host and service project associations.
  Effective firewall responses order hierarchical and network policies relative to VPC firewalls.
  VM creation on a Shared VPC subnetwork checks host-project IAM when enabled. Matching local
  HA VPN tunnels report established. VPC routing, packet filtering and real VPN or Interconnect
  links are outside the local data plane.
- Private Service Connect stores service attachments and endpoint connection state. Accepted
  endpoints can relay TCP to the local internal load-balancer listener. Google APIs bundles
  and UDP Private Service Connect traffic are configuration-only.
- Service Usage lists available services and defaults, activates dependencies, and checks for
  enabled dependents on disable. It persists consumer quota overrides. Recent usage checks
  and quota enforcement are outside the emulator. The optional `service_usage.enforce`
  setting uses the IAM request interception path to return `SERVICE_DISABLED` with
  `ErrorInfo` when it resolves a disabled project API.
- The network and IAM Terraform examples include these resources and exercise the provider's
  apply, refresh, plan, and destroy paths.

### Phase 10: Cloud Tasks
- **Queues and HTTP tasks** — tasks delivered to their URL with Cloud Tasks' rate limits and retries

Built:
- **Cloud Tasks API v2** (gRPC and REST on port 9009): queues (create, get, list with a state
  filter, update with or without a mask, delete, pause, resume, purge, IAM policies stored), tasks
  (create, with a name or a generated ID; get and list in BASIC or FULL view; delete; run).
  Defaults Cloud Tasks fills in come back the same (500/s, burst 100, 1000 concurrent, 100 attempts,
  0.1s to 1h backoff, 16 doublings), so plans after apply show nothing.
- **Dispatching** (`pkg/gcp/tasks/dispatch.go`): one loop sends due tasks while each running queue has
  a token (a token bucket at `max_dispatches_per_second`) and room under
  `max_concurrent_dispatches`. A 2xx answer finishes the task; anything else, or no answer by the
  dispatch deadline, retries it after Cloud Tasks' documented backoff (doubling `max_doublings`
  times, then growing linearly, capped at `max_backoff`) until both `max_attempts` and
  `max_retry_duration` are used, then drops it. `RunTask` sends a task at once, even from a paused
  queue. Attempts record `dispatch_count`, `response_count`, `first_attempt` and `last_attempt`.
- **Requests**: the task's method, headers and body; `Content-Type: application/octet-stream` for a
  body without one; Cloud Tasks' headers (`User-Agent: Google-Cloud-Tasks`, `X-CloudTasks-QueueName`,
  `TaskName`, `TaskRetryCount`, `TaskExecutionCount`, `TaskETA`, `TaskPreviousResponse`,
  `TaskRetryReason`); the queue's HTTP target overrides (URI, method, headers, tokens); and for OIDC,
  an ID token with Google's claims (audience defaulting to the URL), signed (see Signed OIDC tokens).
- **Names**: a finished or deleted task's name stays taken for an hour, as in Cloud Tasks. A deleted
  queue's name stays taken for seven days, on the service clock (`FAILED_PRECONDITION`, as Cloud Tasks
  answers); the wait survives a restart.
- **Signed OIDC tokens** (`pkg/gcp/oidc`, shared with Cloud Scheduler): one RSA key gcp-local keeps as
  `oidc.key` in the state directory signs every task and job ID token (RS256, `iss`
  `https://accounts.google.com`, Google's claims). The gateway serves its public half as a JWKS at
  `/oauth2/v3/certs`, the path Google's libraries read. Google's Go validator
  (`google.golang.org/api/idtoken`) takes no certs-URL option: its URL is fixed, so point its HTTP
  client at the gateway (a transport that rewrites the host; the tests do). `Signer.VerifyOIDC(token,
  audience)` checks a token in-process, for Cloud Run services and functions that check invokers.
  One key signs for every service account (Google signs with its own keys, not per account); a token
  from before `oidc.key` was deleted stops verifying. Eventarc's tokens are still unsigned.
- **Batch operations**: `BatchCreateTasks` and `BatchDeleteTasks` return operations that are done when
  the request returns (`projects/P/locations/L/operations/ID`, readable through the Operations API,
  gRPC and REST). Each request is tried on its own: metadata lists failures by position
  (`PARTIALLY_SUCCEEDED`), and when all fail the operation ends with the first error. `request_id` is
  accepted and not used to deduplicate.
- **Task log**: a queue with `stackdriver_logging_config.sampling_ratio` writes an `attemptDispatchLog`
  entry when an attempt is sent and an `attemptResponseLog` entry when it ends (status, retry time) to
  `cloudtasks.googleapis.com/task_operations_log` in Cloud Logging, resource `cloud_tasks_queue`,
  with the `google.cloud.tasks.logging.v1.TaskActivityLog` payload. An attempt is logged when a roll
  (injectable) is under the ratio; 1 logs all, 0 none. Written only when Cloud Logging runs.
- **CMEK**: `GetCmekConfig` and `UpdateCmekConfig` on `projects/P/locations/L/cmekConfig`. The key must
  exist in gcp-local's Cloud KMS and be an encryption key with an enabled primary version
  (`kms.Service.CheckKey`); an empty key turns CMEK off. Stored and returned, not applied: stored
  tasks aren't encrypted with it.
- **IaC**: `examples/gcp/terraform/tasks`: a queue with rate limits, a retry policy and logging, and an
  enqueuer IAM member. Its acceptance check sends a task to gcp-local's Cloud Storage upload URL
  and waits for the object.

Not emulated: App Engine tasks and routing, encrypting stored tasks with the CMEK key (the config is
stored and the key checked), and deduplicating batches by `request_id`.

### Phase 11: Cloud Scheduler
- **Cron jobs** — HTTP and Pub/Sub targets on a schedule

Built:
- **Cloud Scheduler API v1** (gRPC and REST on port 9010): jobs (create, get, list, update with or
  without a mask, delete, pause, resume, run). A job without a retry policy is returned without one
  (Terraform reads a returned default as a change) and runs with the defaults (no retries, 5s to 1h,
  5 doublings).
- **Scheduling**: unix-cron (five fields, names, ranges, lists, steps; day of month and day of week
  match either, as in cron) through `robfig/cron`, in the job's IANA time zone (`time/tzdata` is
  embedded). One loop runs due jobs on an injected clock; a paused job skips its runs; `RunJob` runs
  any job now. Runs missed while gcp-local is stopped are skipped: Google doesn't catch up either
  (its schedule docs describe one exception, re-enabling the Cloud Scheduler API itself, where a job
  that failed to run in the interim runs at once; gcp-local has no such state). Decided on the docs,
  not on a running service.
- **App Engine cron.yaml syntax** (`pkg/gcp/scheduler/legacy.go`), every form the App Engine
  reference lists: `every N minutes|mins|hours`, with `from HH:MM to HH:MM` or `synchronized`;
  `every day HH:MM`, `every monday,friday HH:MM`; ordinals with weekdays (`1st,3rd tuesday`,
  `2nd,third wednesday of month 09:00`, `1st mon,wednesday,thu of sep,oct,nov 17:00`); and day lists
  (`1,8,15,22 of month 09:00`, `1 of jan,april,july,oct 00:00`). Times default to 00:00; ordinals
  are `1st` to `5th` or `first` to `fifth`. Unix-cron is tried first. An interval counts from the
  start of the day (or its `from` time), so one that doesn't divide the day restarts at midnight;
  Google's unsynchronized intervals count from the last run, which gcp-local doesn't.
  The schedule is stored as written.
- **Targets**: Pub/Sub, published in-process to gcp-local's Pub/Sub; HTTP, with
  `User-Agent: Google-Cloud-Scheduler`, `X-CloudScheduler`, `X-CloudScheduler-JobName`,
  `X-CloudScheduler-ScheduleTime`, and an OIDC or OAuth token. Retries follow the documented backoff
  (shared with Cloud Tasks in `pkg/gcp/delivery`) and never run into the next scheduled run.
  OIDC tokens are signed with gcp-local's key, as for Cloud Tasks (see Phase 10).
- **IaC**: `examples/gcp/terraform/scheduler`: a Pub/Sub job in a time zone, an HTTP job with an OIDC
  token and retries, a paused job, and a job on the `2nd monday of month 09:00` schedule.

Not emulated: App Engine targets, and catching up on missed runs (Google doesn't do it either).

### Phase 12: Cloud KMS
- **Keys** with real cryptography, for envelope encryption, signing and MACs

Built:
- **Cloud KMS API v1** (gRPC and REST on port 9011): key rings (create, get, list), keys (create,
  get, list, update with a mask, set primary version, delete once every version is destroyed),
  versions (create, get, list with a state filter, enable/disable, destroy, restore), encrypt,
  decrypt, asymmetric sign and decrypt, get public key, MAC sign and verify, random bytes, and IAM
  policies on key rings and keys.
- **Algorithms**: Google symmetric encryption (AES-256-GCM; the ciphertext names its version, so
  decrypt finds it after rotation), RSA-PSS and PKCS#1 signing (2048 to 4096), EC P-256/P-384 and
  Ed25519 signing, RSA-OAEP decryption (SHA-1/256/512), HMAC (SHA-1/224/256/384/512). CRC32C
  checksums are checked and returned as Cloud KMS does.
- **Raw encryption**: keys with purpose `RAW_ENCRYPT_DECRYPT` and `AES_128_GCM`, `AES_256_GCM`,
  `AES_128_CBC`, `AES_256_CBC`, `AES_128_CTR`, `AES_256_CTR`; `RawEncrypt` and `RawDecrypt` return
  and take the bare AES output plus the IV (12 bytes for GCM, 16 for CBC and CTR; made when not
  given), so another AES implementation decrypts it. GCM takes additional data and a 12 to 16 byte
  tag (default 16, appended to the ciphertext); CBC has no padding, so the plaintext must be a
  multiple of 16 bytes.
- **Post-quantum signing** (`pq.go`, Cloudflare CIRCL v1.6.5, BSD-3-Clause): `PQ_SIGN_ML_DSA_44`,
  `_65`, `_87` and `PQ_SIGN_SLH_DSA_SHA2_128S`. `AsymmetricSign` signs `data` (not a digest, empty
  context); `GetPublicKey` returns the raw NIST encoding in `public_key` with format `NIST_PQC`, no
  PEM. Not built: the `_EXTERNAL_MU` variants and `PQ_SIGN_HASH_SLH_DSA_SHA2_128S_SHA256`.
- **Import jobs** (`importjob.go`): `CreateImportJob`, `GetImportJob`, `ListImportJobs` with the RSA
  methods (`RSA_OAEP_3072_SHA1_AES_256`, `RSA_OAEP_4096_SHA1_AES_256`, the SHA-256 forms, and direct
  `RSA_OAEP_3072_SHA256`, `RSA_OAEP_4096_SHA256`), SOFTWARE and HSM. A job is `ACTIVE` at once with an
  RSA wrapping key (PEM; the private half sealed) and expires three days later, on the service clock
  (`EXPIRED`, key dropped). `ImportCryptoKeyVersion` unwraps (RSA-OAEP, then AES-KWP, RFC 5649, for
  the AES methods), checks the material fits the algorithm (key length, PKCS #8 type and size), and
  adds an enabled version with `import_job` and `import_time`; a symmetric key's first version
  becomes primary. Import-only keys need `skip_initial_version_creation`. Not built: the HPKE methods
  (ML-KEM, X-Wing), importing into an existing version (`crypto_key_version`), post-quantum imports.
  `DELETE` on an import job answers 404, as Google does, so Terraform's destroy goes through.
- **Autokey** (`autokey.go`): `AutokeyAdmin` (`GetAutokeyConfig`, `UpdateAutokeyConfig`,
  `ShowEffectiveAutokeyConfig`) on `folders/F/autokeyConfig` and `projects/P/autokeyConfig`, and
  `Autokey` (`CreateKeyHandle`, `GetKeyHandle`, `ListKeyHandles` with a `resource_type_selector`
  filter). A project's own config wins, then its folder's (the project's folder is read from the
  Resource Manager parent kept in its state). `CreateKeyHandle` is an operation, done when it
  returns: it creates the key ring `autokey` in the handle's location of the key project, and in it an
  HSM `GOOGLE_SYMMETRIC_ENCRYPTION` key named after the handle with a one-year rotation. Not built:
  granting the resource's service agent access to the key, and IAM checks on the Autokey methods under
  `iam.enforce`.
- **Time**: on an injected clock, versions scheduled for destruction are destroyed (material erased)
  once `destroy_scheduled_duration` passes, and keys with a `rotation_period` rotate, both applied
  when a key is next read.
- **Storage**: key material sealed with AES-256-GCM under `kms.key` in the state directory
  (`pkg/seal`, shared with Secret Manager).
- **IaC**: `examples/gcp/terraform/kms`: a rotating key, a signing key, an IAM binding and
  `google_kms_secret_ciphertext`, plus a raw AES-GCM key, an import job with an import-only key, and
  an Autokey config with a key handle for a project in a folder.

Not emulated: EXTERNAL and EXTERNAL_VPC protection levels (they need an external key manager; the
level is rejected on create), the items listed under import jobs, post-quantum signing and Autokey
above. Ciphertexts aren't compatible with Google's.

### Phase 13: Artifact Registry
- **Repositories** and a Docker registry, so images built locally deploy to Cloud Run; the package
  formats (npm, Maven, Python, apt, yum, Go), remote and virtual repositories and cleanup policies

Built:
- **Artifact Registry API v1** (gRPC and REST on port 9012): repositories (create and delete as
  finished operations, get, list, update), Docker images, packages, versions (delete, with force for
  tagged ones) and tags (create, update, delete), and IAM policies on repositories. Repositories
  report Google Cloud's `registry_uri` and their size.
- **Docker registry** (OCI distribution spec) under `/v2/` on the same port, for standard DOCKER
  repositories: chunked, monolithic and mounted blob uploads with digest checks, manifests and
  indexes (Docker and OCI) by tag or digest, references checked on push, tag listing with paging,
  deletes by digest or tag, immutable tags. Blobs are content-addressed per project under its state
  directory; unreferenced ones are deleted an hour after upload, at the next delete.
- **Cloud Run**: images at `LOCATION-docker.pkg.dev/PROJECT/REPO/...` are pulled from the local
  registry when that repository exists in gcp-local; others (Google's public images) from Google.
- **IaC**: `examples/gcp/terraform/artifactregistry`: Docker repositories (cleanup policy, immutable
  tags), npm, a remote Docker Hub repository and an IAM binding. Verified with a real `docker push`,
  `docker pull` and a Cloud Run deploy of the pushed image.

- **Package formats** on the same port under a prefix (`/npm/`, `/maven/`, `/python/`, `/go/`,
  `/apt/`, `/yum/`), each in its own file in `pkg/gcp/artifactregistry`: the npm registry API
  (publish, packument, tarballs, dist-tags), Maven paths with generated `maven-metadata.xml` and
  checksums (version policy and release immutability enforced), the Python simple index (HTML and
  PEP 691) with twine's upload, apt (`Release` and `Packages(.gz)` built from stored packages), yum (`repomd.xml` and primary metadata built from the rpm headers) and the GOPROXY
  protocol. apt packages, rpms and Go modules are uploaded through the REST media-upload endpoints
  (`aptArtifacts:create`, `yumArtifacts:create`, `goModules:create`). All of them keep packages,
  versions, files and tags in one generic store, so the API's `packages`, `versions`, `files`,
  `tags`, `npmPackages`, `pythonPackages` and `mavenArtifacts` show what a tool uploaded, and a
  delete through the API removes what the tool sees.
- **Remote repositories** for Docker, npm, Maven, Python, apt and yum cache upstream artifacts.
  Docker Hub, npmjs, Maven Central, PyPI and apt presets are supported along with custom URIs.
  Cache misses require network access to the upstream. Configured upstream credentials come from
  a local Secret Manager version. With IAM enforcement, the Artifact Registry service agent needs
  `secretmanager.versions.access`.
- **Virtual repositories** for Docker, npm, Maven, Python, apt, yum and Go read member repositories by
  priority. apt and yum merge standard members. The format endpoints check repository IAM when
  enforcement is enabled.
- **OS package imports and signing** cover apt and yum imports from local Cloud Storage URIs with
  wildcards and per-file errors. Standard and virtual apt repositories sign `InRelease` and
  `Release.gpg` with persisted per-repository keys.
- **Generic and KFP repositories** serve versioned uploads and downloads. KFP templates also
  resolve by tag.
- **Cleanup policies** run daily on the service clock. Delete conditions match tag state, prefixes
  and age. Keep conditions and most-recent-version rules take precedence. Dry runs record
  candidates in `Service.CleanupLog` and Cloud Logging's Data Access audit log.
- **Rules and attachments** are stored and served through the API.
- **IaC** covers custom and Docker Hub upstreams, virtual Docker, generic repositories and cleanup
  conditions in `examples/gcp/terraform/artifactregistry`. The formats example covers npm, Maven
  and Python.

Not emulated: remote Go serving, rule-resource CEL expressions, and vulnerability scanning.

### Phase 14: Cloud Run jobs
- **Jobs** that run tasks to completion, for batch work

Built:
- **Jobs, Executions and Tasks APIs** (Cloud Run Admin API v2, gRPC and REST on port 9006): jobs
  (create and update pull the image; delete stops running executions), run with overrides (args,
  env, task count, timeout), executions (get, list newest first, cancel, delete) and tasks, IAM on
  jobs. `start_execution_token` and `run_execution_token` run the job when they change.
- **Running**: each task runs its container to completion through `Runtime.Run` (Docker removes the
  container if the run is cancelled), with Cloud Run's task variables, the job's env and secrets,
  and Artifact Registry images from the local registry. Parallelism caps concurrent tasks; non-zero
  exits and timeouts (on an injected clock) are retried up to `max_retries`. Executions and tasks
  report counts, conditions and attempt results as Cloud Run does; the job tracks its latest
  execution. Output is kept per task (first 1 MiB) and shown in the console.
- **Restarts**: executions stopped by gcp-local, cleanly or not, are marked failed.
- **IaC**: `examples/gcp/terraform/runjob` (Docker): two tasks reading a secret, retries, timeout, IAM.

Phase 44 describes task sidecars and volumes and how both execution tokens work. GPUs remain
unsupported. Use Cloud Scheduler to run a job at a scheduled time.

### Phase 15: Eventarc triggers
- **Triggers** that route events to Cloud Run services, for event-driven services that aren't
  functions

Built:
- **Eventarc API v1** (gRPC and REST on port 9013): triggers (create, get, list, update with a
  mask, delete, `validate_only`, `allow_missing`, etags), the Pub/Sub, Cloud Storage and Firestore
  providers. Operations finish at once.
- **Routing**: `google.cloud.pubsub.topic.v1.messagePublished` (the trigger's topic, or one made for
  it) and `google.cloud.storage.object.v1.*` (a bucket notification feeding a topic made for it),
  through a push subscription, the same plumbing (`pkg/gcp/events`) event-triggered functions use.
  Events go to a Cloud Run service's URL plus the trigger's path, or an HTTP endpoint, in binary
  CloudEvents mode with an ID token for the trigger's service account. Non-2xx answers and
  unreachable destinations go back to Pub/Sub, which redelivers with backoff; a retry policy of one
  attempt acknowledges them. An update that keeps the source keeps the subscription and what's
  waiting in it.
- **Dashboard**: triggers, with deliveries since start and the last answer.
- **IaC**: `examples/gcp/terraform/eventarc` (Docker): Pub/Sub and Cloud Storage triggers to a Cloud Run
  service, with the IAM a real project needs.

Not emulated: other event types (audit logs and third-party providers), filter operators on Pub/Sub
triggers, channels, Workflows, GKE and function destinations, and the network attachment of HTTP
endpoints. `match-path-pattern` works on Firestore's `document` (Phase 27) and Storage's `name`
(Phase 43).

Built later: Admin Activity audit logs from local REST and unary gRPC methods in the IAM permission
map, matched by `serviceName`, `methodName`, and `resourceName` (including path patterns). Channels and
channel connections are stored by the Eventarc API. The Publishing API accepts channel CloudEvents
and routes them to channel triggers. Workflows starts an execution with the CloudEvent as its JSON
argument. GKE uses the cluster's Kubernetes service proxy, and Cloud Functions receives the event at
its invocation URL. HTTP network attachment settings are stored. HTTP delivery uses the endpoint
directly. The Terraform example includes an audit trigger with a Workflows target and a channel.

Direct Pub/Sub provider filters support exact `type` and select the topic in transport settings. The audit
log `resourceName` and Firestore paths use the shared matcher. Third-party provider catalogs and
Eventarc Advanced routing remain outside this implementation.

### Phase 16: Cloud Logging
- **Logs** for what clients and gcp-local's services write, read the way Cloud Logging reads them

Built:
- **Logging API v2** (gRPC and REST on port 9014): `entries:write` (defaults for resource, time and
  insert ID, request labels, partial success, dry run), `entries:list` (projects and log views,
  ordering, paging, each entry once), `entries:tail` (gRPC), logs (list, delete), monitored resource
  descriptors.
- **Query language** (`pkg/gcp/logging/filter.go`): comparisons on any field, case-insensitive except
  regular expressions, severities and timestamps compared by order, value lists, AND/OR/NOT/-,
  bare words, `log_id`, `SEARCH` and `source`.
- **Routing**: the `_Default` and `_Required` sinks and buckets, user sinks to log buckets, Pub/Sub
  (LogEntry JSON), Cloud Storage (one file per log and hour, rewritten in place: no soft-deleted or noncurrent copy,
  `storage.Service.WriteObject`) and BigQuery (Phase 24), sink exclusions, project exclusions
  on `_Default`, writer identities. Retention per bucket on the injected clock.
- **Config**: sinks, buckets (sync and async create and update, locking), views, exclusions,
  settings, log-based metrics (descriptor filled as Cloud Logging fills it).
- **Service logs**: Cloud Run services and functions (`cloud_run_revision`) and job tasks
  (`cloud_run_job`, labelled with execution, task and attempt) log each line of output to
  `run.googleapis.com/stdout` and `stderr`, structured when it's JSON (Cloud Logging's special
  fields), and each request to `run.googleapis.com/requests` with its status, sizes, latency and
  trace. Container output comes from `docker logs --follow`, or alongside a job task's log.
- **Dashboard**: logs with entry counts, and a page of newest entries with a filter box.
- **IaC**: `examples/gcp/terraform/logging`: sinks to Pub/Sub, Cloud Storage and a log bucket with the
  IAM their writers need, a view, an exclusion, `_Default` retention, a log-based metric.

Phase 43 extends Logging to hierarchy scopes, cross-project routing, copy operations, bucket
undelete, CMEK validation and analytics. Cloud Monitoring reads the log-based metric values.

### Phase 17: Cloud Monitoring
- **Metrics and alerting config** for what clients write and Terraform manages

Built:
- **Monitoring API v3 and Dashboards API v1** (gRPC and REST on port 9015).
- **Time series**: `CreateTimeSeries` for writable metric types (custom, workload, external,
  prometheus): one point per series per request, GAUGE and CUMULATIVE, points in order and at least
  5 seconds apart, partial success. The first write creates the descriptor, with its labels; a
  declared descriptor fixes them. Points are kept six weeks on the injected clock.
- **Reading** (`pkg/gcp/monitoring/rules.go`): `ListTimeSeries` filters with the Logging query language
  plus Cloud Monitoring's value functions (`starts_with`, `one_of`, `monitoring.regex.full_match` and
  so on); aligners DELTA, RATE, MIN, MAX, MEAN, COUNT, SUM and NEXT_OLDER, with cumulative resets;
  reducers SUM, MEAN, MIN, MAX and COUNT with `group_by_fields`; distributions merged bucket by
  bucket; the HEADERS view and paging.
- **Log-based metrics**: `logging.googleapis.com/user/NAME` descriptors and DELTA series, a point per
  minute per resource and extracted labels, counted (or a distribution of the extracted value) from
  Cloud Logging's entries when read.
- **Config**: metric and monitored resource descriptors; alert policies (conditions named,
  channels checked, update masks); notification channels (types and their labels, verification with
  a fixed code, deletion refused while a policy uses the channel unless forced); groups (parents,
  recursive delete, members from written series); uptime checks (defaults, periods, IDs from the
  display name); services and SLOs; snoozes; dashboards (etags).
- **Dashboard**: metrics with series counts and latest points, and counts of policies, channels,
  uptime checks and dashboards.
- **IaC**: `examples/gcp/terraform/monitoring`: a custom metric with an alert, an alert on a log-based
  metric, email and webhook channels, an uptime check, a group, a service with an SLO, and a
  dashboard.

Built later (wave 2): alerting. A loop (`Options.EvalEvery`, 10 s; `Tick()` runs one pass, tests step
the clock and call it) judges enabled policies with the code `ListTimeSeries` uses (`Service.query`):
threshold (aggregations, a one-minute NEXT_OLDER when none, duration as aligned points that must all
violate, `evaluationMissingData`, trigger count and percent, `denominatorFilter`), absence (24 h
lookback) and log match (entries since the last pass, never gcp-local's own alert log). Incidents per
condition and series (`AND`: per policy), `autoClose`, `notificationPrompts`,
`notificationRateLimit`, snoozes; stored in `monitoring_incidents`, logged to `gcp-local-alerts`;
`Service.Incidents` and `OpenIncidents` for the console. Webhook and Pub/Sub channels get Google's
incident JSON 1.2; other types are logged. HTTP(S) and TCP uptime checks write `check_passed` and
`request_latency`. Uptime checks and webhooks reach only this machine (`gcplocal.IsLocalHost`).
`examples/gcp/terraform/monitoring-alerts`.

Built later (wave 3): Monitoring computes request-based and windows-based SLIs from stored
time series, including Cloud Run basic availability and latency. Health, compliance, budget
fraction and burn rate are available as time-series selectors, and burn rate can drive a
threshold alert. Forecast conditions use a linear fit over the condition window. PromQL
queries, discovery endpoints and alert conditions use the upstream Prometheus engine and an
adapter for stored numeric samples and distributions. MQL queries return UNIMPLEMENTED and MQL conditions are
stored without evaluation.

Email, SMS, Slack, PagerDuty and Google Chat payloads go to the notification outbox on the alert
policy's console page. Slack and Google Chat can also send to local webhooks. Uptime checks
resolve local group members, Cloud Run, load balancer listeners and private Service Directory
endpoints declared in the state directory. The shared recorder writes read-only service metrics
from Run, Functions, Pub/Sub, Tasks, Storage and Load Balancing. Metrics scopes include linked
projects in time-series reads. Custom DELTA points require non-overlapping intervals. MONEY
descriptors round-trip and the v3 point schema has no MONEY value field. The Monitoring Terraform
example covers a burn-rate alert, a PromQL condition and a monitored project.

Not emulated: synthetic monitors, Prometheus scraping, Application Monitoring, App Hub and Service
Directory management.

### Phase 18: Cloud DNS

Built:
- **Cloud DNS API v1 and v1beta2** (`pkg/gcp/dns`) for public and private zones, record sets, changes,
  zone operations, DNS and response policies, response rules, DNS keys and project quotas. Changes
  update the apex SOA serial. The API checks attached Compute network references and enforces local
  resource and change limits.
- **DNS server** on port 9016 over UDP and TCP, shared with REST. It serves authoritative records and
  referrals with glue, supports wildcards and CNAMEs, and returns NXDOMAIN or NODATA with the SOA.
  WRR, geo, and primary/backup policies select answers. Geo uses `dns.client_location` (default
  `us-central1`). Internal load balancer targets use Compute's health state.
- **DNSSEC** persists KSKs and ZSKs, serves DNSKEY and signed answers with DO, and provides NSEC or
  NSEC3 denial records and DS digests. Key algorithms include RSA/SHA-256 and ECDSA P-256/SHA-256.
- **Private resolution** uses the source VPC when a Compute guest's address is visible. Hosts and
  unrecognized addresses can see all private zones. Forwarding uses UDP with TCP fallback, peering
  uses the target network, and response rules supply local data, bypass, or NXDOMAIN. Outbound server
  policies take precedence, and inbound forwarding permits host-resolver fallback for recursive
  queries outside managed zones.
- **IaC and dashboard**. The Terraform example exercises a DNSSEC zone, standard and routed records,
  a VPC, private and forwarding zones, a DNS policy and response rules. The dashboard shows zones
  with their record set counts.

AXFR and IXFR return REFUSED because Cloud DNS has no zone transfer service.
[Google Cloud DNS best practices](https://docs.cloud.google.com/dns/docs/best-practices)

Settings stored without data-plane behavior include query logging, DNSSEC transfer mode,
Service Directory zones, GKE bindings and external endpoint health checks. Google-managed ingress
addresses and upstream target ranking are outside the local emulator.

### Phase 19: Memorystore for Redis
- **Instances** that are real Redis servers, so `google_redis_instance` gives you something to
  connect to

Built:
- **API v1** (gRPC and REST on port 9017, operations under `/v1/`) supports create,
  get, list, update, delete, `GetInstanceAuthString`, upgrade, failover, Cloud Storage
  export and import, and maintenance rescheduling.
- **Servers** run the requested official Redis image in Docker, from Redis 3.2 through
  7.2. The reported host is `gcp-local.localhost`. Standard Tier runs real replicas on
  a private Docker bridge. Stable TCP endpoints route to the primary and, when enabled,
  balance connections across read replicas. Failover promotes a replica and repoints
  the others. Limited-data-loss failover checks replication offsets against a 30 MB
  threshold. Forced failover skips the lag check.
- **TLS and AUTH** work on both endpoints and across replica connections. TLS requires
  Redis 6.0 or later and returns a per-instance CA in `server_ca_certs`. Certificates
  persist across restarts. Certificate rotation is outside the local lifecycle.
- **Data and settings** include configurable RDB persistence, snapshot-based upgrades,
  and export to and import from existing local Cloud Storage buckets. Import replaces
  the dataset while the instance restarts and rejects RDB files from newer Redis
  releases. Standard Tier reserves 10% of capacity for replication. Redis reports
  the applied limit through `CONFIG GET maxmemory`.
- **Maintenance** uses the service clock and a weekly UTC policy. Scheduled maintenance
  snapshots the dataset, restarts the topology on the existing Docker image, and
  advances the local maintenance version. The API accepts immediate, next-window,
  and specific-time rescheduling.
- **Dependencies** include Compute VPC and Private Service Access range validation
  when Compute is enabled, and regional Cloud KMS key checks with the Memorystore
  service agent's IAM grant when enforcement is on. VPC settings are stored as sent
  with Compute disabled. Data traffic uses local endpoints and data is stored without
  CMEK encryption.
- **IaC and dashboard** expose the instance state and endpoints. The Terraform example
  covers AUTH, verified TLS, read replicas, RDB persistence, a maintenance policy, and
  a regional Cloud KMS key.

### Phase 20: Cloud SQL
- **Real PostgreSQL and MySQL servers**: `google_sql_database_instance`, `google_sql_database` and
  `google_sql_user` create a server, database and user in Docker that you can log in to

Built:
- **Cloud SQL Admin API v1beta4** (a discovery REST API, port 9018, `pkg/gcp/cloudsql`): instances
  (insert, get, list, patch, update, delete, restart), databases (insert, get, list, delete), users
  (insert, get, list, update, delete), operations (get, list), tiers and flags lists.
- **Servers**: `POSTGRES_14`, `15`, `16` and `MYSQL_8_0` run `postgres:<v>` and `mysql:8.0`. A new
  server runs a setup script once: the `postgres` role (a member of `cloudsqlsuperuser`, which owns
  the databases) or MySQL's `root@%`, with `rootPassword`, and an admin account of gcp-local's own
  (`gcp_local_admin`, never listed, so deleting `root@%`, which Terraform does, is safe). Databases and
  users are made over the database's own protocol (`pgx`, `go-sql-driver/mysql`). Data is under the
  project's state directory and survives restarts; gcp-local starts each instance's server again
  when it starts.
- **Operations**: insert is asynchronous (PENDING_CREATE until the server accepts logins, then
  RUNNABLE; FAILED, with the operation's error, when the image or server doesn't start); the rest
  finish at once, restart asynchronously.
- **Fields as GCP fills them**: `connectionName`, `ipAddresses` (PRIMARY, 127.0.0.1),
  `serviceAccountEmailAddress`, `settings` defaults, `settingsVersion` raised on each change (a stale
  one is refused with 412), `deletionProtectionEnabled` (blocks delete).
- **Ports**: a new server asks for its engine's usual port, falls back to any free one, and keeps
  the port (`containers.Container.HostPort`). The port is `gcpLocalPort` in the instance JSON, a
  field Cloud SQL doesn't have, and in the console.
- **Sockets for Cloud Run**: each server also listens on a Unix socket at
  `/cloudsql/PROJECT:REGION:INSTANCE` in a Docker volume per gcp-local home
  (`containers.CloudSQLVolume`; `reset` removes it). Cloud Run services and jobs with a
  `cloud_sql_instance` volume get that volume at their mount path. A named volume rather than a host
  directory, so the sockets never cross a file share between the host and Docker's VM.
  Instances whose socket path would pass Linux's 107-byte limit get no socket (logged).
- **Dashboard**: instances with version, state, address and databases.
- **IaC**: `examples/gcp/terraform/sql`: a PostgreSQL and a MySQL instance, each with a database and a
  user, and a Cloud Run job that runs `psql` through the orders socket; the e2e logs in as each user,
  creates and reads a table, and runs the job.

The Cloud SQL operations phase below extends this initial implementation. Tiers, disk size,
maintenance windows, Insights and CMEK are stored. Changing a database's charset or collation
remains unsupported.

Built after Phase 20: the SQL Admin API serves connection metadata, ephemeral certificates, client
certificate resources and server CA rotation. The shared TLS tunnel accepts Auth Proxy v2 and
Cloud SQL connector traffic, routes by SNI or client CA, and forwards the database protocol.
Use the Admin API root at `http://localhost:9018/` with `--sqladmin-api-endpoint` or
`WithAdminAPIEndpoint`. The tunnel port defaults to 3307. Native database TLS supports the
`ENCRYPTED_ONLY` and `TRUSTED_CLIENT_CERTIFICATE_REQUIRED` modes. The tunnel checks local IAM
tokens for IAM users and service accounts when the instance flag is enabled. Group users and PSC
settings are stored. Private network attachments allocate an address from the Compute VPC peering
range. Private-only instances publish no database port and connect through the tunnel or the
Cloud Run socket. The Terraform SQL example includes a client certificate and IAM user.


### Phase 21: Cloud Spanner
- **Spanner** through Google's emulator (`gcr.io/cloud-spanner-emulator/emulator`), with what Terraform
  and the clients need added

Built:
- **Emulator in Docker** (`pkg/gcp/spanner`), pinned image, started with the first request and stopped
  with gcp-local. One port (9019) serves gRPC (h2c, proxied to the emulator's 9010) and REST
  (proxied to its 9020): data, queries and transactions, and the instance and database admin APIs,
  are the emulator's. `containers.Container.ExtraPorts` and `Runtime.HostPort` publish and find the
  second port.
- **Instances and databases that last**: after every admin write (REST or gRPC, recognized by method
  and path) gcp-local lists the project's instances, databases and DDL from the emulator and saves
  them in the project database, before the client gets its answer. When the emulator starts it
  creates them again (instance, database, then DDL). If that fails, Spanner says why and doesn't
  start, so the record isn't overwritten with less.
- **Instance admin**: GetInstance, ListInstances, UpdateInstance (gRPC and REST) and the operations
  UpdateInstance returns, from the recorded instances, because the emulator can't update an instance
  and Terraform does for any label, display name or node count change. Nodes and processing units
  are kept consistent as the emulator reports them.
- **IAM** on instances and databases initially used REST. Policies have etags and conditions through `iampolicy`,
  for an instance or database that exists, dropped when it's deleted.
- **Dashboard**: instances (config, capacity) with their databases (dialect, tables).
- **IaC**: `examples/gcp/terraform/spanner`: an instance with labels, a database with DDL and an index,
  IAM members on both; the e2e writes and reads rows (through the index) with Google's Go client.

Rows that last (wave 2): `pkg/gcp/spanner/rows.go` saves each database's rows to
`projects/P/spanner/INSTANCE.DATABASE.rows` (JSON lines: a header per table with its columns and Spanner
types, then one array of wire-format values per row) from one read-only transaction through Google's
client library, tables in load order (`tableOrder`: interleave parents and foreign-key targets first),
rows in key order, generated columns left out. The proxy notices Commit and BatchWrite (gRPC and REST)
and BeginTransaction with partitioned DML (body read ahead and put back); the database comes from
`google-cloud-resource-prefix`, `x-goog-request-params` or the REST path, and a write naming none saves
every database. Saved 5 s after the first unsaved write (`gcplocal.Dirty`, injected clock), after a DDL
change, and on stop; loaded as `InsertOrUpdate` batches of up to 5,000 cells after the DDL is re-created.
A file that can't be loaded is logged and not saved over until a restart. A crash loses at most 5 s of
writes. Not tried: a self-referencing foreign key whose rows span several load batches, TOKENLIST,
PROTO and ENUM columns, and a partitioned DML longer than the delay (saved half done, then completed by
the next save).

Instance configs, moves, list filters, IAM policy storage over gRPC and REST, and backups
and restores were added in Phase 48. Phase 47 added optional IAM enforcement. Instance
partitions, autoscaling and CMEK remain outside the emulator.

### Phase 22: Cloud Bigtable and Datastore
- **Cloud Bigtable** — data, table administration and instance administration, for client libraries
  and IaC
- **Datastore** — entities, queries and transactions, for client libraries

Built (Bigtable, port 9020):
- **Google's emulator for data and tables**: the Cloud SDK image (`google-cloud-cli:594.0.1-emulators`,
  the one Firestore uses, so one image serves both; the smaller images with only `cbtemulator` aren't
  published by Google) runs `cbtemulator` in Docker. gcp-local proxies every gRPC call it doesn't
  serve, message by message (a gRPC-level proxy, so the emulator's status and trailers arrive as it
  sent them). It starts with the first data or table call; instance calls don't start it.
- **Instance Admin API** (gRPC, and REST under `/v2/`): instances (create, get, list, update, partial
  update, delete), clusters (create, get, list, update, partial update with autoscaling, delete; the
  last cluster stays), app profiles (create, get, list, update, delete; routing checked against the
  instance's clusters, standard isolation defaults to `PRIORITY_HIGH`, etags) and instance IAM
  policies (`iampolicy`). Operations finish before they're returned, and are polled at
  `projects/P/instances/I/operations/ID`. Instances keep what the Go client and Terraform read back:
  type, edition, labels, tags, cluster location, node scaling factor, storage type.
- **Tables and rows survive restarts**: the emulator keeps everything in memory. After each
  CreateTable, ModifyColumnFamilies, UpdateTable or DeleteTable the emulator answers, gcp-local reads
  the table from it and records its schema (column families, garbage-collection rules, granularity,
  deletion protection) in the project's database, before the client sees the call end. When the
  emulator starts, gcp-local creates the recorded tables again. A CreateTable in an instance that
  doesn't exist fails with NOT_FOUND, as in Bigtable. Deleting an instance deletes its tables, protected
  or not. Rows (wave 2): `pkg/gcp/bigtable/rows.go` saves each instance's tables to
  `projects/P/bigtable/INSTANCE.rows` (JSON lines, every cell with its microsecond timestamp, bytes as
  base64) through ReadRows, 5 s after the first unsaved write (MutateRow, MutateRows,
  CheckAndMutateRow, ReadModifyWriteRow, DropRowRange and the table calls) and on stop, and loads it
  with MutateRows batches of 1,000 rows once the tables exist. Deleting an instance removes the file.
- **Finding it**: Terraform's instance and table resources use gRPC against the endpoint, with TLS, so
  `stackyard gcp terraform` sets `BIGTABLE_EMULATOR_HOST` (which Google's Go client honours for the admin
  clients too); the app profile resource calls REST at `bigtable_custom_endpoint`. Client libraries
  find it through `BIGTABLE_EMULATOR_HOST`, as with Google's emulator.
- **Dashboard**: instances with their type, clusters and tables.
- **IaC**: `examples/gcp/terraform/bigtable`: `google_bigtable_instance` (two clusters),
  `google_bigtable_table` (two column families), `google_bigtable_gc_policy`,
  `google_bigtable_app_profile` (multi-cluster and single-cluster routing) and
  `google_bigtable_instance_iam_member`; the test writes and reads a row through Google's Go client.

Built (Datastore, port 9021):
- **Google's emulator in Datastore mode**: the Firestore emulator (`--database-mode=datastore-mode`,
  same image as Firestore) in Docker, with gRPC (`DATASTORE_EMULATOR_HOST`, as Google's client
  libraries use it) and REST proxied through the port, as the Firestore service does. It starts with
  the first request.
- **Persistence**: as Firestore's: each project's data is exported to
  `projects/P/datastore/export-N` a few seconds after a write and when gcp-local stops, and
  imported when the emulator starts. A write marks its project (the `google-cloud-resource-prefix`
  header, or the REST path). A check at start makes sure Docker shares the state directory.
- **Dashboard**: the project's kinds, while the emulator runs (a `__kind__` query).
- **IaC**: nothing to add: `google_datastore_index` no longer exists in the Google provider, and
  `google_firestore_database` with `type = "DATASTORE_MODE"` is a Firestore Admin API call, which the
  Firestore service already answers. A Docker test runs Google's Go Datastore client (put, get,
  queries, aggregation, a transaction, an insert that fails, a restart) against the real emulator.

Phase 48 added backups, snapshots, authorized views, resource IAM policies and change streams.
Logical and materialized views, schema bundles and row key schemas are stored definitions.
Memory layers, hot tablets, CMEK, placement and replication between clusters, real node counts,
autoscaling and `ignore_warnings` remain outside the emulator. The Firestore and Datastore
Admin phase adds Datastore indexes, managed transfers and named database persistence.

### Phase 23: Console
A management UI in place of the read-only dashboard, at the same address. Spec:
`docs/spec-console.md`; design: studio project `gcp-local`, file `Console`.

Built:
- **A single-page app and its API on the gateway**: React and TypeScript in `web/`, built into
  `pkg/console/dist` (committed, so `go build` needs no Node) and served at `/_gcp-local/`. The API
  at `/_gcp-local/api/v1/` has the services and their health, the projects, the catalog, the
  locations a project's resources are in, the per-project summary (every section the dashboard
  had), what Terraform manages, metrics, and build and task logs.
- **Resources through the services' own APIs**: `proxy/SERVICE/PATH` forwards to the service's
  port, so the console creates, edits and deletes exactly as client libraries and Terraform do.
- **Catalog**: 76 resource types from Google's discovery documents (`go run
  ./pkg/console/gencatalog`), kept to the collections in `pkg/console/collections.txt`, each checked
  against a running stack. Parents the documents don't nest (Cloud Storage, Cloud SQL, Cloud DNS)
  come from the paths.
- **Screens**: overview (errors in logs, containers and their memory, state size, services with
  resource and Terraform counts, recent logs); resource lists and pages with fields edited in
  place; the JSON editor with schema checks and field docs; the Terraform warning with the HCL that
  keeps a change; invoke for functions (the Pub/Sub or Cloud Storage event Eventarc sends, through
  the function's event endpoint) and Cloud Run services (HTTP); logs; Terraform's resources.
  Actions: objects (browse, upload, download, delete), publish, pull and ack, secret versions, job
  runs and task output, Firestore documents.
- **Terraform**: `stackyard gcp terraform` and `tofu` record each configuration directory; the
  console reads its `gcp-local.tfstate` (including blocks and maps, with sensitive values left out) and matches
  resources by id, self link, or a short id on a type of the same name.
- **Later additions**: Workflows (with each workflow's executions), AlloyDB (clusters, instances,
  users and backups) and Pub/Sub snapshots and schemas, which brings the catalog to 87 resource
  types (`pkg/console/collections.txt`), and overview counts for Workflows and AlloyDB
  (`pkg/console/summary.go`).
- **Shutdown**: connections that never sent a request are closed when shutdown starts. net/http
  counts one as idle only after 5 seconds, so an open browser held every stop that long. And
  `stop` no longer waits out its 10 seconds when nothing has reaped `start` yet (a script that
  runs `stop` before waiting on its child): the exited process is a zombie, which still answers
  `kill(pid, 0)`, so `start` now removes its run state file as its very last step and `stop`
  takes that as stopped.

Built later (wave 2): lists load a page at a time with Load more (`web/src/lib/paging.ts`), and an
alert policy's page lists its incidents (`incidents?policy=`). Both consoles compare live API values
against local Terraform state and show the HCL diff on a managed resource's page. The editor uses the
same comparison for its pre-save warning. The Terraform and OpenTofu wrappers cache each installed
provider's resource schema so the console can derive attribute and block names, including singular
blocks, wrap nested API objects, and skip computed-only and sensitive values. API fields without a
Terraform counterpart and state fields unavailable from API reads are excluded. The comparison recognizes
Google resource links and names, durations in seconds, and maps such as tags and labels. Firewall
rules, bucket lifecycle rules, secondary subnet ranges, Cloud Run env vars, IAM bindings, and EC2
security group rules use their identities. Other lists use position, with scalar provider sets
compared by value.

The comparison covers the resource types matched in `web/src/lib/terraform.ts`:

- **Google**: Storage, Pub/Sub, Cloud Functions (both generations), IAM service accounts and custom
  roles, Secret Manager, Cloud Run, Firestore, Compute, Cloud Tasks, Cloud Scheduler, Cloud KMS,
  Artifact Registry, Eventarc, Logging, Monitoring, Cloud DNS, Redis, Cloud SQL, Spanner, Bigtable,
  Datastore, BigQuery, Workflows, AlloyDB, and Cloud Billing.
- **AWS**: S3 buckets, SQS queues, SNS topics and subscriptions, Secrets Manager secrets, SSM
  parameters, KMS keys and aliases, DynamoDB tables, IAM roles, users and policies, CloudWatch Logs
  groups and streams, EventBridge buses and rules, Data Firehose delivery streams, Kinesis streams,
  Lambda functions, and EC2 security groups.

Known differences from a provider refresh: optional computed defaults can still appear as drift
when a provider canonicalizes the API value. Cloud Run v1 metadata annotations and compound
DynamoDB index and Firehose destination settings are examples where provider-specific transformations
can affect the comparison. AWS settings exposed only by separate read operations, such as KMS
rotation and resource tags on APIs that return them separately, aren't compared. Existing state
without a cached schema uses its saved attribute names until the next wrapped Terraform command.

Not built: no sign-in, like every gcp-local API.

### Phase 24: BigQuery
- **BigQuery** through `ghcr.io/goccy/bigquery-emulator` (ZetaSQL on SQLite), with what Terraform,
  the client libraries and Logging's sinks need added

Built:
- **An emulator per project** (`pkg/gcp/bigquery`), started by the project's first request, its SQLite
  database under `projects/P/bigquery` so data lasts. Port 9022 serves the REST API with or
  without `/bigquery/v2` (the Node.js client leaves it out) and uploads under
  `/upload/bigquery/v2`. `BIGQUERY_EMULATOR_HOST` for Python and Node.js, `big_query_custom_endpoint`
  for Terraform, `client.REST("bigquery")` for Go.
- **Mends**, each with a unit test of its pure rule: int64 fields as strings (Terraform sends
  numbers), times in milliseconds, self links to the request's host, 204 on delete, 409 on a
  duplicate dataset (the emulator answers 500, which Python's client retries forever), row keys in
  the schema's case for `insertAll` (the Go client sends field names), query parameter values as
  strings (Node.js sends numbers), a job ID when there's none, and 501 for what the emulator lacks.
- **Datasets**: access lists, creation and modification times and an etag, kept by gcp-local
  (the emulator drops them); a new dataset gets BigQuery's default access list. Dataset IAM is the
  access list, as in BigQuery. **Tables and routines**: IAM policies through `iampolicy`.
- **Writes one at a time per project** (a read-write lock), as the emulator's database doesn't take
  concurrent writes; reads run side by side.
- **Load jobs**: from gcp-local's Cloud Storage (the emulator reads through BigQuery's port, which
  serves CSVs as the emulator needs: skipped rows dropped, the schema's header added, and gives the
  job its `gs://` URIs back), from a multipart upload, and from a resumable upload kept by
  gcp-local. Other calls the emulator makes to Cloud Storage pass through unchanged.
- **Projects**: `projects.list` and `getServiceAccount` (`bq-NUMBER@bigquery-encryption...`), without
  an emulator.
- **Logging's BigQuery sinks**: a table per log, one a day or one partitioned on `timestamp`, columns
  from the LogEntry's JSON with names BigQuery takes. The emulator can't add a column (a schema
  patch and `ALTER TABLE` answer success and change nothing), so a table that needs one is made
  again with its rows. Deliveries run in the background, so a log write never waits for the
  emulator to start.
- **Console**: datasets, tables and jobs from the discovery document, a query panel on a dataset,
  a table's rows, and the overview's dataset count (from gcp-local's records, without starting an
  emulator).
- **IaC**: `examples/gcp/terraform/bigquery`: a dataset, a partitioned table, a view, dataset and table
  IAM, a log sink with its writer on the dataset; the e2e streams rows, queries the view, loads a
  CSV from Cloud Storage and reads a log entry back from the sink's table, with Google's Go client.
  Python and Node.js clients were checked by hand (queries, loads from a local file, access lists).

Phase 49 adds cross-project reads, row access policies, Storage Read and Write, and the Data
Transfer, Reservation and Connection APIs. Opt-in BigQuery IAM enforcement is covered in
Phase 47. `protoPayload` remains unsupported in log sink tables. Node.js uploads need a
placeholder token. A crash while a sink's table is being made again loses its rows.

### Phase 25: Pub/Sub snapshots, schemas and exactly-once delivery
- **Seek and snapshots**, **schemas** and **exactly-once delivery** for `pkg/gcp/pubsub`, the parts of the
  Pub/Sub API Phase 2 left at 501

Built:
- **Snapshots and seek**: create, get, list, update (labels, expire time), delete, `ListTopicSnapshots`;
  seek to a snapshot or to a time. A snapshot saves the unacked messages when taken and keeps all later
  ones, by reading a per-topic message log that exists only while the topic has retention or a snapshot.
  Subscriptions with `retain_acked_messages` keep acked messages (`acked_at`) within
  `message_retention_duration`. Snapshots expire at 7 days less the oldest unacked message's age, on the
  injected clock. A seek clears every lease. A deleted topic's snapshots point at `_deleted-topic_`.
- **Schemas**: the Schema service with revisions, `AVRO` (hamba/avro parses; validation walks the parsed
  schema for Avro JSON and Avro binary) and `PROTOCOL_BUFFER` (protocompile for `.proto` text, which can't
  import; a compiled `FileDescriptorSet`; `dynamicpb` for messages). Topic `schema_settings` (with a
  revision range) validate on publish and add the `googclient_schema*` attributes. Deleting a schema sets
  its topics' schema to `_deleted-schema_`, and publishes to them aren't validated.
- **Exactly-once delivery**: per-ack-ID results through `ErrorInfo` details on `Acknowledge` and
  `ModifyAckDeadline` (`FAILED_PRECONDITION`), ack IDs valid once and until the deadline,
  `exactly_once_delivery_enabled` in streaming-pull subscription properties. Push subscriptions can't
  turn it on.
- **IaC**: `examples/gcp/terraform/pubsub-schema`: two schemas, two topics that use them and a subscription,
  with an acceptance check.

Phase 39 adds acknowledgments and deadline confirmations on streaming pull. The unary
`ErrorInfo` reason (`EXACTLY_ONCE_ACKID_FAILURE`), the wording of schema error details and the
7-day cap on `UpdateSnapshot` are emulator choices.

### Phase 26: Cloud Storage data protection
- **Retention, holds, soft delete and encryption keys** for `pkg/gcp/storage`, the way buckets that need
  protecting use them

Built:
- **Retention policies**: bucket `retentionPolicy` with `effectiveTime`; `lockRetentionPolicy` (needs
  `ifMetagenerationMatch`), after which the period only grows; objects show `retentionExpirationTime`
  and refuse delete, overwrite and archive before it, with GCS's 403.
- **Holds**: object `temporaryHold` and `eventBasedHold`, bucket `defaultEventBasedHold`; releasing an
  event-based hold restarts the retention clock.
- **Object retention**: the bucket's `objectRetention` mode, per-object `retention`, and
  `overrideUnlockedRetention` on patch.
- **Soft delete**: default 7 days, or 0, or 7 to 90 days; `softDeleted=true` on list and get, `restore`,
  purge by the injected clock (when the bucket is next used), `softDeleteTime` and `hardDeleteTime`.
  Local writes that replace an object in place (Logging's sink files) skip it.
- **Customer-managed keys (CMEK)**: through `storage.Keys`, an interface Cloud Storage takes from Cloud KMS
  (`storage.Service.SetKeys`, the way notifications get Pub/Sub; `pkg/gcp/kms/storage_keys.go`). The key must
  exist, be usable and be shared with the Cloud Storage service agent
  (`roles/cloudkms.cryptoKeyEncrypterDecrypter`); reads fail when the version is disabled or destroyed.
- **Customer-supplied keys (CSEK)**: the key's hash is recorded, and required on reads and on copy sources.
- **IaC**: `examples/gcp/terraform/storage-protect`, with acceptance checks through the Go client.

Phase 43 adds at-rest encryption, KMS location checks, bucket recovery and bulk restore.

### Phase 27: Firestore triggers through Eventarc
- **Eventarc triggers on Firestore documents**, retries and update masks, with event routing moved into
  the Firestore service (`pkg/gcp/firestore/events.go`)

Built:
- **Triggers**: functions and Eventarc triggers take `google.cloud.firestore.document.v1.{created,
  updated,deleted,written}` (and `.withAuthContext`) with `database`, `document` (exact or
  `match-path-pattern`) and `namespace` filters; `database` and `document` are required. gcp-local
  registers each with the emulator's trigger API (`eventarcTrigger`), and again each time the emulator
  starts. The emulator posts every change, with old and new values, to the Firestore port
  (`--functions_emulator` is gcp-local's own port). gcp-local decodes the base64 body to Eventarc's
  protobuf `DocumentEventData`, fills the update mask of an update (the emulator leaves it empty), fixes
  `ce-source`, and posts it in the background to the trigger's target, a function or an Eventarc trigger.
- **Retries**: a trigger that retries (a function with `RETRY_POLICY_RETRY`, an Eventarc trigger without
  `max_attempts = 1`) is tried again with Eventarc's backoff, 10 seconds up to 10 minutes, for 24 hours.
  Retries are in memory and don't survive a restart.
- **Why the emulator's own trigger support**: it sees every write with old and new values, from any
  client. A Listen stream per trigger would miss writes between a restart and a reconnect and has no old
  value, and a proxy would miss writes that reach the emulator any other way.
- **Eventarc**: the Firestore provider (`firestore.googleapis.com`); a trigger's source reads
  `documents <path>`. Firestore events are `application/protobuf`; another `event_data_content_type` is
  refused. An operator on any other event filter is refused with 501.
- **IaC**: `examples/gcp/terraform/firestore` adds a `google_eventarc_trigger` (type `written`, document pattern
  `orders/{orderId}`) to a Cloud Run service, next to the function.

The Firestore and Datastore Admin phase adds Datastore entity triggers, auth context and
named database coverage. Trigger retries remain in memory. The running emulator keeps a removed
Firestore trigger registered until restart, and gcp-local drops its events.

### Phase 28: Cloud Workflows
- **Cloud Workflows** (`pkg/gcp/workflows`, service `workflows`, port index 23): deploy a workflow, run it,
  read the result

Built:
- **Workflows API v1** (gRPC and REST): create, get (with `revisionId`), list, update (with
  `updateMask`), delete and `listRevisions`, as long-running operations. Labels, service account,
  `userEnvVars` and `callLogLevel`. A new revision for every change except labels. The source is parsed
  on deploy, and a bad one fails the operation.
- **Executions API v1** (gRPC and REST on the same port): create (with a JSON argument), get, list (BASIC
  and FULL views, newest first), and cancel. Executions run in goroutines,
  with `sys.sleep` and retry backoff on an injectable clock. An execution running when the stack stops
  comes back `FAILED`.
- **An interpreter in pure Go** (`program.go` parses, `expr.go` evaluates expressions, `interp.go` is the
  step machine): the Workflows language and standard library, with Workflows-style error maps and tags.
  `http.*` makes real HTTP calls; `auth` is accepted and ignored.
- **Connectors** to Pub/Sub, Secret Manager, Cloud Storage, Firestore, Cloud Tasks and Workflows
  executions, as REST calls to gcp-local's own ports (a table of routes in `connectors.go`). Others
  raise `NotImplementedError`.
- **Logs**: `sys.log` and call logs go to Cloud Logging (`workflows.googleapis.com/executions` and
  `executions_system`).
- **IaC**: `workflows_custom_endpoint`; `examples/gcp/terraform/workflows`, with an acceptance check that runs
  an execution with the Go Executions client.
- **gcloud**: `workflows` and `workflowexecutions` endpoint overrides; `gcloud workflows deploy`, `run`
  and `executions list` and `describe` checked with gcloud 594.
- **Console**: workflows and their executions, and an overview count (Phase 23).

Built later (wave 2): callbacks (`events.create_callback_endpoint`, `events.await_callback` on the
injected clock, Executions REST `callbacks.list`; in memory, dropped when the execution ends), step
entries (`stepEntries.list`/`get` on REST, stored in `workflows_step_entries` when the
execution ends, up to 10,000), `sys.sleep_until`, `hash.*`, `retry.always`/`never`/`default_backoff`,
`experimental.executions.run`/`map`, `ParallelNestedError` for a failing branch, and the documented 1.25
backoff multiplier for `http.default_retry`. The Go gRPC client (cloud.google.com/go/workflows v1.22.1)
has no ListStepEntries or ListCallbacks, so both are REST routes beside the gRPC service.
`retry_policy()` and `events.publish` aren't in Google's standard library reference.

Built later: workflow and execution list filters reuse Secret Manager's AIP-160 parser for state,
timestamps, labels, and boolean expressions. Basic execution history includes unnamed step entries
and `navigationInfo`. Detailed history captures in-scope variables and iteration progress. Set the
level on the workflow or override it on an execution through REST. With IAM enforcement enabled,
callback requests are checked for `workflows.callbacks.send` on the workflow.

Not emulated: CMEK (accepted, not used), custom list ordering and quotas.

### Phase 29: AlloyDB

Built:
- **Admin API** (`pkg/gcp/alloydb`, service `alloydb`, port index 24) serves v1 REST and gRPC.
  Clusters, instances, backups, operations and connector CAs persist in per-project SQLite.
  Connector methods also serve v1alpha and v1beta. The mTLS listener on 5433 handles metadata
  exchange and checks `alloydb.instances.connect` under enforcement.
- **PostgreSQL servers** run in Docker on PostgreSQL 13 through 18, with 16 as the default.
  Read pools expose one endpoint for multiple physical standbys. Secondary clusters can be
  promoted or switched over after the source flushes WAL and the standby replays it.
- **Database users and SQL** use PostgreSQL roles. IAM database users authenticate with local
  OAuth tokens and `alloydb.users.login` under enforcement. `executeSql` returns PostgreSQL
  results over the Admin API.
- **Backups and data operations** include on-demand and scheduled logical backups, continuous
  WAL archiving and point-in-time restore, SQL and CSV transfer through local Cloud Storage,
  and dump-and-restore major upgrades for primaries without replicas.
- **Shared PostgreSQL tooling** lives in `pkg/gcp/postgres` and `pkg/containers/dbserver`.
  Cloud SQL and AlloyDB share physical seeding, logical dump and restore tooling, flag
  definitions, connector transport, certificate handling, and helpers for IAM logins.
- **Settings** apply supported PostgreSQL flags and Docker CPU and memory limits.
  Network and maintenance configuration round-trip through the API.
- **IaC** uses `alloydb_custom_endpoint`. The Terraform example covers primary and secondary
  instances, read pools, IAM users, backup policies, and flags. Docker tests exercise the Go
  connector and physical replication, restoration, and SQL operations.

### Phase 30: Snapshots, MCP and the env guard
- **Developer tooling**: reset a test suite to a known state, let a coding agent see the stack, and keep
  clients from reaching Google Cloud

Built:
- **Project snapshots**: `stackyard gcp snapshot save|restore|list|delete`. `pkg/gcp/snapshot` copies a project
  directory under `$GCP_LOCAL_HOME/snapshots/NAME/` (manifest plus `data/`), replaces the target
  atomically (rename), and refuses a restore into another project.
- **Live save and restore**: the gateway serves `POST /_gcp-local/admin/ops` and `GET .../ops/N`; the
  `start` command stops the whole stack (every service flushes on stop), runs the operation on the
  files, and starts again on the same ports in the same process. There is no per-service reload code:
  each service keeps in-memory copies of what it stored (Cloud Storage's bucket index, Pub/Sub's state,
  scheduler timers) and emulators keep data in containers, so swapping files under a running service
  would be wrong.
- **The admin API** takes only JSON requests whose Host is localhost, so a web page can't call it.
- **Env guard**: `RunState.CheckLocal` (`pkg/gcp/gcplocal/guard.go`) refuses a run state with a service whose
  URL is empty or isn't http on localhost, 127.x, ::1 or 0.0.0.0. `stackyard gcp env` and
  `client.SetEndpoints` call it. `stackyard gcp env` also warns on stderr about emulator variables set to
  another address.
- **`stackyard gcp mcp`**: MCP over stdio (`github.com/modelcontextprotocol/go-sdk`) with `status`,
  `list_projects`, `project_resources`, `read_logs`, `reset_project`, `snapshot_save`,
  `snapshot_restore`, `snapshot_list` and `env`. It reads the stack through the run state, the console
  API and Cloud Logging's `entries:list`.

Not done: a GitHub Actions composite action (a follow-up would be a `setup-gcp-local` action that
downloads the released binary, runs `stackyard gcp start`, waits for `status` and
exposes `snapshot restore` as a step). Restoring a project restarts every service, not only that
project's. A live save or restore of a project with Cloud SQL on Linux hasn't been tried: the database
container may write files the host user can't read (reported as a copy error naming the file).

### Phase 31: IAM enforcement (opt-in)

Built: `iam.enforce` / `GCP_LOCAL_IAM_ENFORCE` (shown by `status`). `pkg/gcp/iamcheck`: a `Guard` per service
port (HTTP middleware, gRPC first-message peek, the `pkg/gcp/rest` `Authorizer` hook), method-to-permission
tables for Cloud Storage, Pub/Sub, Secret Manager, Cloud KMS, Cloud Tasks and IAM, predefined roles to
permissions, and the evaluator (union over the resource's ancestors; `allUsers`, `allAuthenticatedUsers`,
`domain:` and legacy project members). Callers: `Bearer
gcp-local:user:EMAIL`, `gcp-local:serviceAccount:EMAIL`, `gcp-local:admin`, IAM Credentials
`generateAccessToken` tokens (gateway `/iam_credentials/`), and key files whose `token_uri` is the
gateway's `/oauth2/token` (JWT-bearer exchange; self-signed JWTs verify too). 401 for unknown or expired
tokens and anonymous callers a policy doesn't let in; 403 in each service's wording. Cross-project Pub/Sub:
`CreateSubscription` needs `pubsub.subscriptions.create` in the subscription's project and
`pubsub.topics.attachSubscription` on the topic; pull, streaming pull, ack and publish are checked on their
own resource. Gateway project policies need `resourcemanager.projects.*IamPolicy`. Terraform runs as
`gcp-local:admin` or `GCP_LOCAL_TERRAFORM_TOKEN`; Workflows' and BigQuery's HTTP to other services carries
`gcp-local:admin`. Cloud Tasks and Scheduler send a task's or job's OAuth token as
`delivery.AccessToken(email)` = `gcp-local:serviceAccount:EMAIL`, which the guard takes as that account,
so their calls to gcp-local's APIs are checked as the service account.
Off, every wrapper returns the handler unchanged.

Tests: the evaluator, tables and tokens as pure tests; Google's clients in-process with an allowed and a
denied identity per service; Terraform acceptance with enforcement on (the after-apply checks are skipped
then: they use token-less clients).

`testIamPermissions` (every service, Storage's bucket test, the gateway's project) answers through
`iampolicy.Test(ctx, resource, permissions)`: the guard puts itself in the request context as an
`iampolicy.Tester`, and `Holds` keeps the permissions `Check` would allow. Services check the resource
exists under their lock and call `Test` after releasing it (the guard reads accounts and bucket policies
through IAM and Storage).

Built: project custom roles in IAM v1, with a seven-day soft delete on the service clock, and
grantable-role and testable-permission queries from the local catalog. Version-3 allow policies
evaluate CEL time, resource and grant-change attributes. Tag checks return false because the
emulator has no resource tags. IAM v2 completes project deny policy writes as long-running
operations and checks deny rules before evaluating allow bindings. User and service account
principals and the public principal set are evaluated. The Terraform `iam-advanced` example
applies, plans, imports and destroys all three resources.

Not emulated: VPC
Service Controls and organization policy constraints (`actAs`, the dead-letter identity, Workflows
connectors' identity and the other services are Phase 43). Roles:
`pkg/gcp/iamcheck/roles.json`, generated by `pkg/gcp/iamcheck/genroles` from
cloud.google.com/iam/docs/roles-permissions/{storage,secretmanager,cloudkms,cloudtasks,iam,pubsub,resourcemanager},
kept to those services' permissions. The hand-written table it replaced had 20 roles wrong (comparison
2026-12-04: e.g. taskRunner listing tasks, serviceAccountAdmin with actAs, cloudkms.viewer without
getIamPolicy). Basic roles are built in `roleHas` (no reference page exists for them).

### Phase 32: Firebase CLI deploys

Built: `stackyard gcp firebase …` (`cmd/stackyard/gcp/firebase.go`) runs the user's `firebase` (firebase-tools,
tried with 15.38.1) with each API origin it reads from the environment (`src/api.ts`:
`FIREBASE_FUNCTIONS_V2_URL`, `CLOUD_RUN_URL`, `FIREBASE_SERVICE_USAGE_URL`, …) pointed at a running
service or a gateway path, the gateway as the proxy for everything else, and `XDG_CONFIG_HOME` at
`~/.gcp-local/firebase`. The command writes that configstore file on every run: a signed-in account
(the CLI insists on one), the message of the day marked as just fetched, and the APIs it would enable
by name marked as enabled in its cache, including Runtime Config, so it skips the enablement wait.

What firebase-tools needed, found by deploying `examples/gcp/firebase` with `--debug` and fixing each
failing call:

- The gateway: the Firebase Management API (`/firebase/`: a project, `adminSdkConfig`), persistent
  Extensions instances (`/firebase_extensions/`), the refresh-token grant (`/oauth_refresh/`), and
  `billingEnabled: true` (no billing account), since it won't deploy functions without the Blaze plan.
- Service Usage: the CLI names an API by its endpoint's host, so `localhost` counts as enabled;
  v1beta1 `generateServiceIdentity` answers with the agent's email.
- Functions: IDs follow Google's rule (`onOrder`, `fn_1`). The Cloud Run service, image, container,
  revision, trigger and `K_SERVICE` use the derived service name (lowercase, `_` → `-`), and two
  functions can't share one. The v2 API filters by generation and the v1 API lists first-generation
  functions. The v1 API deploys through the shared buildpacks path and delivers Pub/Sub, Storage and
  Firestore events as background events. First-generation deployments snapshot Runtime Config.
  The v2 update mask accepts `name` and ignores Direct VPC fields absent from the Go protos.
- Cloud Run: service IAM at the v1 paths. A service Run doesn't hold goes to `Options.Functions`,
  which keeps a function's invoker policy with the function.
- Cloud Scheduler: the English-like schedules `onSchedule` uses (`every 5 minutes`, `every day
  02:00`, `every monday,friday 09:00`), turned into cron (`groc`); `name` may be in an update mask.
- IAM: firebase-tools sends `Bearer owner` to every `http://` origin (its emulator convention), never
  its sign-in, so the guard takes `owner` as `gcp-local:admin`, and Firebase deploys run as admin.

- Firebase Rules: Firestore releases apply to the emulator and persist across restarts. Cloud
  Storage rulesets and releases are stored without evaluation. Realtime Database's management and
  rules endpoints accept rules deploys. The Realtime Database data service is outside this phase.
- Firestore indexes and field overrides deploy through the Firestore Admin API.
- Hosting: sites, versions, verified gzip uploads, channels and releases. The gateway serves
  `SITE.web.app.localhost` and preview channels. It applies redirects, headers, file and backend
  rewrites, clean URLs and trailing-slash settings.
- Extensions: local installs record instance metadata and the Extensions list returns it.
  Running extensions is outside this phase.

Tests cover Hosting routing and the Google clients for Rules, Hosting, Functions v1 and Runtime Config.
`TestFirebaseDeploy` uses Docker, firebase-tools and npm to deploy the example, invoke Hosting
rewrites and functions, and check that Firestore rejects an unauthenticated write.

### Phase 33: fixes from a real config (BUGS.md, 2026-12-04)

A user applied a 553-resource config with the Google provider pinned to `~> 6.0` and reported four
bugs and some gaps. Fixed:

1. **The version twice.** Before 8.0 the provider's older clients (`google.golang.org/api`) drop
   an endpoint's version only for `https://` (`RemoveBasePathVersion` matches `http[s]://`), so
   provider 6.x and 7.x sent `/v1/v1/projects/P/serviceAccounts`, `/resource_manager/v1/v1/…`. Every
   port but Cloud Storage serves a repeated leading version as one (`gcplocal.OneVersion`; the
   gateway's after the API name, `OneVersionAfterAPI`).
2. **Storage notifications.** With IAM enforced, creating one needs the bucket project's Storage
   agent to hold `pubsub.topics.publish` on the topic (403 otherwise; Google's wording isn't
   documented), and each delivery checks it again (`Storage.SetPublishCheck`, `Guard.Allowed`).
3. **DNS record sets crashed provider 6.x.** Its DNS client also does
   `strings.ReplaceAll(base, "/dns/", "")`, so `…/dns/v1/` became `http://localhost:PORTv1/`. The
   endpoint is now `/v1/dns/`, and the DNS port serves `/v1/dns/projects/…` and
   `/v1/dns/v1/projects/…` as `/dns/v1/projects/…`.
4. **DCL resources hung.** `google_firebaserules_ruleset` and `google_apikeys_key` go through DCL,
   which retries every status but 400, 403, 404 and 409 ("Unexpected HTTP error, assuming
   retryable"). Requests with `DeclarativeClientLib/` in the User-Agent get "not emulated" as 400, in
   the status and the body (`gcplocal.NotEmulatedFinal`).

Tests: unit tests of each wrapper; `examples/gcp/terraform/provider-6` (pinned `~> 6.0`, 9 resources)
in the IaC acceptance test with Terraform and OpenTofu; `TestBucketNotificationAcrossProjects`.
Checked by hand: providers 6.50.0, 7.12.0 and 8.12.0 apply, plan with no changes and destroy the
repro config; the DCL resources fail in under a second on 6.50.0 and 8.12.0.

The report's missing APIs, built afterwards (implemented by codex from briefs, reviewed and
checked here):

- **Compute**: the regional Application Load Balancer chain (regional backend services, URL maps,
  target HTTP(S) proxies, SSL certificates, forwarding rules for `INTERNAL_MANAGED` and
  `EXTERNAL_MANAGED`), global and regional health checks and SSL policies. Regional rules get a
  listener and route like global ones (`serveLB` follows each ref at its own scope). Rules from
  Google: refs stay in their region, an internal rule needs an active proxy-only subnetwork and
  takes its IP from its subnetwork, serverless backend services take no health checks, SSL policy
  profile and minimum TLS combinations, and `enabledFeatures` from Google's cipher table.
- **Certificate Manager** (`pkg/gcp/certmanager`), **Serverless VPC Access** (`pkg/gcp/vpcaccess`) and
  **Network Connectivity** service connection policies (`pkg/gcp/netconnectivity`): proto services on
  `rest.Handler` with `lro.Store` operations, mounted on the gateway (`network_connectivity` and
  `network_connectivityv1`, the provider's two settings). The vpcaccess Go module (v1.16.1, the
  latest) has no `UpdateConnector`, so `pkg/gcp/vpcaccess/patch.go` adds that method's descriptor.

Tests: unit and client tests per package; `examples/gcp/terraform/internal-lb` (16 resources) and
`examples/gcp/terraform/network-apis` (8) in the acceptance test with Terraform and OpenTofu, and by hand
with provider 6.x (apply, no-change plan, destroy) and an in-place connector update on 8.x.

Gaps closed afterwards: **project numbers** set in the config (`"projects": {"ID": {"number": "…"}}`,
`Config.UseProjectNumbers`, read by `ProjectNumber` and `ResolveProject`). The report's missing
**default service account** (a 404 on `371272199218-compute@developer.gserviceaccount.com`) came
from the number: default accounts were already created on first use (`pkg/gcp/iam` `defaultAccount`),
but only for gcp-local's derived number.

### Phase 34: Cloud Billing

Built: gateway-mounted Cloud Billing v1, Billing Catalog and Billing Budgets v1 on
`rest.Handler`, with shared SQLite state in `pkg/gcp/billing`. Accounts include the default USD
account, auto-created accounts on first project link, subaccounts and account IAM policies.
Resource Manager serves the project lifecycle calls Terraform uses around linking, refresh and
unlinking. Billing records estimated USD usage from Compute VM running time, Storage stored
bytes, Cloud Run service instance capacity and Cloud SQL runnable instances at fixed catalog
list prices. Usage can also be injected on a local gateway route. The console shows gross spend
by project and service. On the service clock, budgets evaluate calendar or custom periods,
filters, previous-period amounts and linear forecasts, and publish periodic updates to Pub/Sub
using the billing publisher's IAM permissions. Billing can export a subset of the standard
usage cost schema to a configured BigQuery dataset. Email recipients and Monitoring channels
are stored. Run job and worker pool usage and charges from other services are outside the
usage estimates. See the README for configuration and sampling details.

The billing Terraform example covers project creation with a link, unlinking on update,
subaccounts, account IAM, separate billing associations, Pub/Sub notification setup and budget import and deletion.
Subaccounts persist after Terraform destroy, matching the provider's behavior.

### Phase 35: Vertex AI

Built: Port 9025 serves publisher-model generation, streaming, token counting and
computation, text embeddings and model discovery over v1 and v1beta1 REST.
Prediction and token utility RPCs also support gRPC. The Vertex OpenAI-compatible
chat route supports unary and streamed completions. A deterministic stub is the
default. Configured Ollama and OpenAI-compatible backends receive translated
messages, tools and JSON output settings. Safety settings are accepted without
enforcement. Inference has no persistent state or Terraform-managed resources.

### Phase 36: Compute Engine VMs

**Built:** Compute serves zonal instances, zonal and regional persistent disks, public and custom
images, snapshots, a machine-type catalog, global and regional templates, and zonal and regional
managed instance groups. Zonal unmanaged groups have explicit membership. Instance lifecycle
transitions advance on the service clock. Disk references track attachments, and instance IP
allocations share the subnetwork allocator with internal addresses and forwarding rules.

With Docker, a running VM uses its mapped container image and a named boot volume. Each start
runs the startup script, with per-instance metadata and IAM access tokens available to the
container. Startup output reaches serial port 1 and Cloud Logging when enabled. The state machine
also runs when Docker is unavailable or `compute.vm_containers` is `off`. Boot and data disk
volumes can be snapshotted to tar archives and restored through snapshots and custom images.
Opt-in OpenSSH reads instance metadata keys and uses a published loopback port.
Zonal and regional managed groups scale from CPU, Cloud Monitoring and schedules, with
cooldown, scale-in controls and mode. Proactive template updates enforce surge and
unavailability budgets. Opportunistic updates apply on new instances. Load balancing
utilization, scheduling and shielded settings are stored. OS Login is outside the emulation.

The Terraform example covers an autoscaler, a snapshot and a restored disk. Stepped REST
tests cover resizing and rollout. Docker tests cover restored files and metadata SSH.

### Phase 37: GKE

Built: Kubernetes Engine v1 gRPC and v1/v1beta1 REST on port 9026. Standard clusters run
a pinned k3s server and agent containers in Docker. Autopilot runs on the server. Cluster
and pool operations are persisted and report progress from Kubernetes readiness checks.
Docker volumes retain Kubernetes state until cluster deletion or reset. Pools add agents
for unschedulable pods and remove idle agents after ten minutes. Workload Identity serves
local IAM tokens through a pinned cluster relay after checking the bound Kubernetes
service account. GCE-class HTTP ingress provisions Compute load balancers with NodePort
backends and updates Ingress status. Terraform covers Workload Identity bindings and an
autoscaling node pool.

GKE networking, logging, monitoring, maintenance and node auto-provisioning settings are
stored. Ingress TLS and host-network Workload Identity are outside this implementation.

### Phase 38: Dataproc

Built: the Dataproc v1 REST and gRPC API on port 9027, with per-project SQLite and
long-running operations. Spark standalone clusters use Docker. PySpark, Spark JAR, Spark
SQL and Hive jobs use the pinned Apache Spark Python image and Cloud Storage connector.
Serverless batches run in local mode. Workflows instantiate stored or inline templates,
select a labeled cluster or create a managed one, run jobs in DAG order, and report
graph progress and managed-cluster cleanup. Terraform covers a two-step workflow template.

Machine, disk, network, retry and graceful decommission settings and autoscaling policies
are stored. Hadoop MapReduce, Pig, SparkR, Presto, Trino and Flink return a job-specific
error. The emulator uses one Spark image and keeps the additional runtimes out of cluster
startup. Template parameters and workflow DAG timeouts are outside this implementation.

### Phase 39: Resource hierarchy and groups

Built: one organization per home (config `organization: {id, display_name}`; none by default, which
keeps projects' `parent` stored as sent), folders under it, and Cloud Identity groups. `pkg/gcp/hierarchy`
keeps them in `<state>/hierarchy/` (organization and folder IAM policies, folders, groups, memberships,
operations) and serves them on the gateway: Resource Manager organizations (v1, v3), folders (v2, v3:
create, get, list, search, patch, move, soft delete as `DELETE_REQUESTED`, undelete, IAM; 10 levels, unique
sibling names, delete only when empty) and Cloud Identity v1 groups and memberships. Projects
(`pkg/gcp/gateway/projects.go`) take a `parent` on create (v1 `{type, id}` and v3 `folders/N`; stored in
the v1 shape in the project's metadata, where Autokey reads it), and get `projects.move`, v3 and v1
search and list by parent, and `getAncestry`. The folders' operations are stored and done when returned;
Cloud Identity's carry no name, because the Terraform provider takes a group's ID from it when it has one.

IAM evaluation changes only what `iamcheck` gathers: `Options.Hierarchy` (an interface the store
implements) gives a resource's ancestors and a caller's groups. A resource's policies are its own, its
project's, then each folder's and the organization's, nearest first; deny policies along the same chain
are checked before allow; conditions run at every level. `group:EMAIL` members match the caller's
groups, direct or nested (`hierarchy.Closure`), and `principalSet://goog/group/EMAIL` works in deny
rules. `Principal` keeps its groups in a string so it stays comparable. Folder and organization methods
check `resourcemanager.folders.*` and `resourcemanager.organizations.*` (roles.json regenerated with those
prefixes); IAM v2 deny policies attach to folders and the organization, kept in the hierarchy database
under ids prefixed with the attachment, with their operations filed under
`gcplocal.HierarchyProject`. Lookup order and locking: the gateway never calls the store while holding
its own lock; the store calls the gateway (`Projects`) without holding its own for project parents.
Tests: pure-function tests of the chain, nested groups and policy gathering; enforcement through Cloud
Storage with Google's client (grant on a folder reaches the project below and not one outside, an
organization deny policy, nested group grants, conditions); Google's Go clients for Resource Manager
v1 and v3 and Cloud Identity against the gateway; the Terraform `hierarchy` example (folders, nested
folder, a project in it, folder and organization IAM members, a group and a membership) applies, plans
clean, imports and destroys.

Not emulated: VPC Service Controls, organization policies (constraints; not even stored), tags and
tag bindings, Essential Contacts, billing account hierarchy, purging of deleted
folders after 30 days, Cloud Identity group search beyond `parent`, transitive membership search and
`modifyMembershipRoles`, access control on the Cloud Identity API.

### Phase 41: Pub/Sub delivery and topic policies

Built: push signs OIDC tokens using the gateway's persisted RSA key. Subscription expiration
records activity in SQLite and applies the TTL on the service clock, including after restart.
Publish checks customer-managed key usability and in-transit storage policies for recognized
regional endpoint hosts. Requests whose host leaves the region unknown are allowed. Bigtable
writes and reads through the existing emulator, using the message ID as the row key, the
`data` family for payloads and optional `pubsub_metadata` cells. BigQuery and Cloud Storage
check explicit export accounts under IAM enforcement and keep denied messages queued.
Cloud Storage writes Avro files from protobuf descriptors and appends metadata to topic schema
records when requested. Exactly-once streams return per-ID ack and deadline confirmations.
The Pub/Sub Terraform example exercises the new topic, push, expiration and Bigtable settings.

Bigtable's custom service account setting is stored without enforcement. Change data capture,
custom Bigtable column family mappings and export location states are outside the implemented
behavior. Topic CMEK validation checks usability of the key.

### Phase 42: Firestore and Datastore Admin

Built:

- Structured queries and aggregations check for required indexes before reaching the emulator.
  Firestore resolves single-field overrides and collection-group scope. Both Admin APIs advance
  composite indexes from `CREATING` to `READY` on the clock. `firestore.require_indexes` defaults
  to true and controls both proxies. [Firestore index types](https://firebase.google.com/docs/firestore/query-data/index-overview)
- Default and named databases keep separate restart snapshots. The Firestore Admin API manages
  daily and weekly backup schedules, retention, backup retrieval and deletion, and restores into a
  new database. Backups contain emulator exports and index configurations. The Datastore-mode
  emulator supplies snapshots for Firestore Admin operations on `DATASTORE_MODE` databases.
  TTL policies and rules are independent of backup data. [Firestore backups](https://docs.cloud.google.com/firestore/native/docs/backups)
- Managed transfers stream the emulator's export files to and from local Cloud Storage. Firestore
  accepts collection filters. Datastore accepts kind and namespace filters. Import rewrites document
  or entity keys to the destination project and database. Google Cloud byte compatibility has not
  been verified.
- Datastore commits generate entity events with the old and new snapshots for functions and
  Eventarc. Firestore correlates emulator events with proxied writes to fill `authtype` and
  `authid` on `.withAuthContext` events. Direct emulator rule updates and Firebase Rules releases
  are persisted and replayed by database at startup. [Datastore entity triggers](https://docs.cloud.google.com/datastore/docs/extend-with-functions-2nd-gen)
- The Firestore Terraform example includes a composite index, an index exemption on a named
  database, and a daily backup schedule. Docker tests cover query rejection and index readiness,
  cross-database transfers, backup and restore, Datastore function events, and rules replay.

The Admin API stores PITR and CMEK settings for IaC. MongoDB compatibility, point-in-time reads,
and CMEK encryption are outside this phase.

### Phase 43: Secret Manager and IAM credentials gaps

Built:
- **Secret Manager**: regional secrets (same port, names with a location; Terraform's
  `secret_manager_regional_custom_endpoint`), Pub/Sub notifications to a secret's topics
  (`SECRET_CREATE`, `_UPDATE`, `_DELETE`, `SECRET_VERSION_ADD`, `_ENABLE`, `_DISABLE`, `_DESTROY`,
  `_DESTROY_SCHEDULED`, `SECRET_ROTATE`, with Google's attributes), rotation on the service clock,
  expiry (`expire_time`, `ttl`), delayed destruction with `version_destroy_ttl` (the version reads
  `DISABLED` with `scheduled_destroy_time`: Google's v1 API has no `DESTROY_SCHEDULED` state; enabling it
  first cancels), list filters (`filter.go`, a pure parser: `:`, `=`, `!=`, comparisons, `NOT`/`-`, `AND`,
  `OR`, parentheses, value groups) and project numbers in returned names (requests take either; config
  `secret_manager.project_ids` brings IDs back). Due work runs in `Tick` (every second from `Start`), and
  before any call on the project it touches, so a stepped clock needs no waiting.
- **IAM**: a persisted Google-managed key pair per service account (`SYSTEM_MANAGED` in `keys.list`;
  `keys.list` with no key types lists every type, as IAM does), served as JWK and X.509 on the gateway
  (`/service_accounts`, `/robot`), IAM Credentials `signBlob` and `signJwt` signed with it (also without
  enforcement: the credentials API is mounted always), `keys.upload`, and service account undelete for
  30 days by unique ID.
- **Workload identity federation**: pools and providers as hand-written REST on the IAM port, with
  operations that are already done, soft delete and undelete, validation of mappings and conditions
  (CEL, `iamcondition/assertion.go`); the STS token exchange at `/sts/v1/token`; federated principals
  (`principal://` and `principalSet://`) evaluated in IAM policies (`Principal.Also`) and usable with
  `roles/iam.workloadIdentityUser`. AWS identities are checked by sending the signed request to
  aws-local (`AWS_ENDPOINT_URL_STS` or `AWS_ENDPOINT_URL`); with no address they are refused, and
  `amazonaws.com` is never called.

Not done: SAML and X.509 providers exchange nothing (stored only), workforce pools, `delegates` on
signBlob and signJwt, and permission checks on pool and provider calls. Existing secret state has no expiry or rotation times until the secret is updated.

### Phase 44: Cloud SQL operations

Built: Cloud SQL runs PostgreSQL 12–17 and MySQL 5.7, 8.0 and 8.4 using pinned official
images. PostgreSQL streaming and MySQL GTID replicas are read-only and can be promoted.
Regional failover restarts the local container and swaps the advertised zones. Logical dumps
support current-data clone, on-demand and daily backups with retention, and same-version
restore. SQL and CSV transfers use local Cloud Storage. Forward major version upgrades use
dump and restore. The service validates and applies the flags listed by `flags.list`. SQL
Server 2019 and 2022 support database and login operations on Docker with amd64 execution.
Deleted names are reserved for seven days unless `cloud_sql.allow_deleted_name_reuse` is
enabled. Point-in-time clone returns an error. The Cloud SQL Terraform example exercises
replica creation, backup configuration, server flags and MySQL 8.4.

### Phase 46: Cloud Logging hierarchy, storage and analytics

Built:

- Projects, folders, organizations and billing accounts own Logging resources and settings.
  Organization and folder sinks can aggregate descendants and intercept matching entries,
  preserving the source's `_Required` route. The REST API supports `interceptChildren` and
  `defaultSinkConfig`, which the Logging Go protobuf does not expose. Built-in resources snapshot
  inherited defaults at first Logging use.
- Cross-project sinks check destination permissions as their writer identity when IAM enforcement
  is on. Sinks can forward to another project's router for one hop. Delivery errors appear in the
  sink owner's logs. Copy operations export filtered entries to the same hourly Cloud Storage
  layout as sinks. Bucket deletion retains the bucket and name for the seven-day undelete window
  on the local clock.
- Logging validates configured CMEK keys and checks the bucket's key on delivery. Entries remain
  plaintext. Router settings validate keys at configuration time.
- Project bucket links expose `_AllLogs` as a read-only BigQuery view over a fresh snapshot.
  The local `queryData` REST endpoint runs GoogleSQL over analytics-enabled buckets and views
  through the same emulator. Both paths use a subset of the analytics schema and limit expanded
  SQL to 1 MB. BigQuery exposes only the linked `_AllLogs` view.
- The Logging Terraform example includes an organization sink, a folder exclusion, a
  cross-project sink with its IAM grant and a linked dataset.

### Phase 47: IAM enforcement for the other services

Built: with `iam.enforce` on, the APIs of Cloud Run (Admin API), Cloud Run functions, Cloud Scheduler,
Workflows, Eventarc, Memorystore for Redis, AlloyDB, Dataproc, GKE, Cloud Logging, Cloud Monitoring,
Artifact Registry, Compute Engine, Cloud DNS, BigQuery, Firestore, Datastore, Spanner and Bigtable
check callers, the last four also on their data planes. `pkg/gcp/iamcheck/derive.go` derives a method's
permission from its name as Google does (service prefix, the collection from the noun, the verb:
`Services.GetService` is `run.services.get`, `RunJob` is `run.jobs.run`), `apis.go` lists the services
and the exceptions (`over`: a permission, a Compute action, or "-" for a caller only), and
`dataplane.go` maps the data methods by hand (documents and entities by what a commit writes, Spanner
sessions and statements, Bigtable rows). Pub/Sub, Secret Manager, KMS, Tasks and IAM keep their
tables, with derivation for the methods they leave out. `roles.json` now has the roles of every
checked service (`genroles` fetches 26 reference pages; its `keep` list names the permission prefixes).
`catalog_test.go` opens each service, lists the methods it registers (`rest.Served`, or the
descriptors for the gRPC-only ones) and fails for a derived permission that no predefined role has, or
for a method with none. Where each handler is guarded: proto services with `Guard.Wrap` (gRPC by the
first message, REST by the `rest.Authorizer` hook); ports that also serve other traffic (Cloud Run,
functions, Eventarc, Artifact Registry) use `WrapAPI` for Admin API traffic. Artifact Registry
checks repository download, upload and delete permissions on format paths. The emulators' proxies
(`WrapRoutes`) match a REST
request to its method with the proto annotations (`rest.Handler.Match`) and check it as the gRPC call;
Cloud DNS and BigQuery map paths by hand (`routes.go`). A query job needs `bigquery.tables.getData` on
the tables read after `FROM` and `JOIN` (a pattern, not a SQL parser).

Identity checks: `actas.go` lists, per method, where a request carries the service account
(`actAsFields`, paths walked through the proto; a test checks them) and `Guard.ActAs` needs
`iam.serviceAccounts.actAs` on it. Pub/Sub forwards dead letters only when the project's Pub/Sub service
agent holds `pubsub.topics.publish` on the dead-letter topic and `pubsub.subscriptions.consume` on the
subscription (`SetDeadLetterCheck`); otherwise the messages stay in the subscription and are redelivered.
Workflows connector calls carry a token for the workflow's service account (`ConnectorToken`,
`iamcheck.Tokens`), so the services they call check it. `http.*` steps still carry the internal admin
token.

Tests: the derivation, routes and data-plane permissions as pure tests; the catalog; real handlers
(Docker ones with their fake runtime, the emulators' proxies in front of a stand-in server) with
Google's predefined roles: denied without a role, allowed with one; actAs denied then allowed for Cloud
Run, Cloud Scheduler and Pub/Sub; dead letters forwarded only after the agent is granted; a workflow
connector denied for its account until it has the role. Not tested here: the emulators themselves
(Firestore, Datastore, Spanner, Bigtable, BigQuery need Docker), so the data planes are tested with a
stand-in that answers after the guard.

Not checked: the Cloud SQL Admin API, Cloud Run's v1 endpoints (domain mappings, Knative) and source
builds, the Firestore emulator's rules and event endpoints, BigQuery dataset access
lists and uploads' destination tables, the gateway's other APIs (Billing, VPC Access,
Network Connectivity, Certificate Manager), Vertex AI. A Bigtable `CheckAndMutateRow` and
`ReadModifyWriteRow` need `mutateRows` only, not also `readRows`.

### Phase 45: Cloud Storage encryption, recovery, and namespace

Built:

- New object generations use AES-256-GCM with a supplied key or a data key wrapped by the
  emulator's Cloud KMS. Reads, rewrite and compose use the requested keys. CMEK location is
  checked against the bucket location.
- Soft-deleted bucket generations retain metadata and objects through expiry. Bucket restore
  makes the bucket live. Bulk object restore runs on the service clock and offers glob and
  time filters, overwrite and ACL options, and a persistent operation resource.
- Autoclass derives storage classes from the service clock and records data access.
  HNS folders are available over Storage Control gRPC and REST, with automatic parent creation
  and transactional subtree rename.
- Storage Insights report configurations write CSV inventory shards to destination buckets.
  Anywhere caches persist configuration and state, with reads served from the local object
  store. Parquet and report-details resources are outside this implementation.
- Eventarc matches Storage object names using the Firestore path pattern matcher. Object ACL
  changes publish metadata-update notifications.
- The Storage Terraform example includes a CMEK Autoclass bucket, soft delete, an HNS folder,
  and a CSV inventory config. Client tests exercise lifecycle, encryption, recovery and delivery.

### Phase 48: Cloud Run jobs, worker pools and functions

Built:

- **Jobs** share the service container startup and volume code for sidecars and in-memory, Cloud
  Storage, Secret Manager and Cloud SQL mounts. `start_execution_token` starts a named execution
  on create or update. `run_execution_token` waits for that execution and reports its result in
  the job operation.
- **Worker pools** expose Cloud Run Admin v2 APIs, run without an HTTP port and reconcile the
  manual instance count. Templates create revisions and instance splits distribute replicas
  over the selected revisions. A service tick replaces exited instances.
- **Second-generation functions** apply memory and CPU limits through Docker, warm minimum
  instances, and queue to the shared runtime's capacity deadline before returning HTTP 429.
  Invocation applies internal ingress and signed invoker IAM checks. The Functions and Run
  ports route the local `FUNCTION-HASH-REGION.a.run.app` host. New function deployments manage
  an Eventarc trigger for Pub/Sub, Cloud Storage, Firestore or Datastore, including document
  and entity path filters and the configured retry policy.
- **IaC** exercises job execution tokens and sidecars, function limits and filters, and worker
  pools with apply, a clean second plan, import and destroy.

Custom build worker pool and VPC connector settings are stored. GPU jobs and builds from source
repositories are unsupported.

### Phase 49: Spanner and Bigtable admin and data protection

Built: Spanner serves common regional and multi-region instance configs, stores custom configs
and completes instance moves as operations. Instance lists use the shared filter parser. Backup
creation captures schema and rows through the Spanner emulator, and restore recreates the database
and writes mutation batches. Backup copies are independent, expiration uses the service clock,
and UTC backup schedules make full backups when due.

Built: Bigtable serves backups, snapshots and restores using its emulator's table admin and
row APIs. Automated backup policies schedule copies on the service clock. Authorized views
enforce subset definitions on data calls. Change streams retain successful proxy mutations
in commit order with one partition and resumable tokens. Logical and materialized views,
schema bundles and row key schemas are stored definitions. Bigtable SQL and materialization
require execution support from the emulator.

Spanner instance, database and backup policies and Bigtable instance, table, authorized-view
and backup policies use project IAM storage. Resource bindings participate in enforcement when
enabled. Docker tests exercise backup restore in both emulators, Spanner database-level grants,
and Bigtable authorized views and change streams. The Terraform examples exercise the new
admin resources and check a clean plan after apply.

### Phase 50: BigQuery cross-project reads and APIs

Built:
- **Cross-project queries** read direct table references from the owning emulator and embed
  typed snapshots in the query. This keeps the pinned emulator and per-project SQLite databases
  intact. The emulator CLI loads projects at startup, so snapshots avoid restarting the emulator
  when projects change or merging their database files. Expanded cross-project SQL is limited to
  1 MB.
- **Routines and row access policies** list through REST. gcp-local stores policy predicates and
  grantees, returns policy IAM, and rewrites direct table reads using the OR of the caller's
  predicates. Policies also apply to Storage Read. Projects using IAM enforcement use the token
  principal. The rewrite cannot expand views, routines, wildcard tables, dynamic SQL or
  cross-project write targets. Policy DDL is unsupported by the pinned emulator.
- **BigQuery Storage** serves Arrow and Avro snapshots with projections, restrictions, offsets
  and split streams on the BigQuery port. Storage Write accepts proto rows with default,
  committed, pending and buffered streams. Pending rows become visible on commit and buffered
  rows on flush. Session and stream bookkeeping is in memory.
- **Data Transfer** persists configs and runs. UTC schedules use the service clock and scheduled
  query destinations support append and replacement with a compatible schema. Other data
  sources record failed runs. Transfer notification settings are stored.
- **Reservation and Connection** persist reservations, capacity commitments, assignments and
  Cloud SQL, Cloud Resource and Spark connections. Slot accounting, reservation failover and
  external connections are outside this phase.
- **IAM and IaC** cover the new APIs. The BigQuery Terraform example adds a routine, a row access
  policy, a scheduled query, a reservation and a connection.

### Phase 51: Firebase Authentication

So a Firebase app's local stack can run on gcp-local alone: the Realtime Database was there, and
the Auth emulator was the piece missing.

Built (`pkg/gcp/firebaseauth`, the `auth` service, port base + 29):
- **The Firebase CLI's emulator**, proxied, started by the first request. It lives inside
  firebase-tools (Node.js), and Google's standalone CLI binaries are x64 only, so gcp-local installs
  the npm package into its cache and runs it in `node:22.23.5-slim`, native on arm64.
  firebase-tools publishes no lockfile; gcp-local embeds one made for 15.38.1 and installs with
  `npm ci --ignore-scripts`, so every one of the 626 packages is pinned and checked against its
  integrity hash. A changed lockfile reinstalls.
- **Accounts that survive restarts**, per project: saved a few seconds after a write and on stop,
  loaded on start, in the files `firebase emulators:export` writes (`accounts.json` from
  `accounts:batchGet`, `config.json` from the emulator config; loaded with `accounts:batchCreate`
  and a config PATCH, as `--import` does). Requests with no project use the default project, as the
  emulator's `--project`.
- **Wiring**: `FIREBASE_AUTH_EMULATOR_HOST` in `stackyard gcp env`, `GCP_LOCAL_AUTH_IMAGE`, and
  `stackyard gcp pull`.

Not built: tenants' accounts aren't saved; blocking functions don't run (the emulator finds them
through the CLI's functions emulator); the console shows the service under its plain name.

Tests: a fake emulator for routing, saving and loading; a fake runtime for the install; and, with
`STACKYARD_DOCKER_TESTS=1`, the real emulator through sign-up, a restart and sign-in in two
projects. Checked by hand with the Firebase Admin SDK 13.10.0: create a user, set custom claims,
`verifyIdToken` and `listUsers`, and the claims after a restart of gcp-local.

## Key Design Decisions
1. **Per-service ports**: Each service on its own port for clean routing and isolation
2. **Real REST endpoints**: Match GCP's actual URL patterns so clients need minimal config. For
   gRPC APIs, the REST paths come from the same annotations Google's front ends use
3. **Local endpoints with opt-in IAM enforcement**: Credential and permission checks are off by
   default. IAM policies persist for IaC. Enable IAM enforcement to check calls against policies
   on supported APIs (Phases 31 and 47).
4. **SQLite + filesystem**: Simple, zero-config persistence that mirrors real storage semantics
5. **Per-project isolation**: State directory per project matches GCP's multi-project workflows
6. **IaC without edits**: Terraform configs reach gcp-local through override files and endpoint
   settings, never through a fork of the provider or changes to the user's `.tf` files
7. **Functions are really built**: buildpacks in Docker, as Cloud Run functions does, rather than
   running source with a local runtime. Slower to deploy, but what runs locally is what would run in
   Google Cloud, dependencies and all
8. **One binary, prebuilt**: `stackyard` holds all three clouds as subcommands (`cmd/stackyard`),
   each running as its own process with its own home, env vars and run state. `stackyard start`
   starts the clouds turned on in `~/.stackyard/config.json` (only gcp by default), each as a child
   process, and serves every cloud's console on one address, `localhost:9500`
   (`console.Front`, also `stackyard console`): it serves the app's files and forwards
   `/_gcp-local/`, `/_aws-local/` and `/_github-local/` to the running clouds, which list each
   other's URLs on that address (`X-Stackyard-Console`). The console lists a cloud when it's running
   or turned on. A `v*` tag builds it for macOS
   and Linux on arm64 and amd64 (`scripts/release.sh`, `.github/workflows/release.yml`) and updates
   `6cclab/homebrew-tap`; `install.sh` puts it in a directory already on PATH. v0.1.0 shipped the
   three clouds as separate binaries; v0.2.0 replaced them. Not built: Windows builds, signed or
   notarized macOS binaries (curl and Homebrew formulas don't quarantine, so Gatekeeper doesn't
   ask).

## Future (Post-MVP)
- [x] **Vertex AI** (Phase 35).
- [x] **Compute Engine VMs** (Phase 36).
- [x] **GKE**: k3s clusters and node pools in Docker, with kubeconfig support (Phase 37).
- [x] **Dataproc**: Spark clusters, jobs and serverless batches (Phase 38).

## Notes
- This is a **development tool**, not meant for production use or high availability
- GCP REST API contracts are the source of truth — endpoints must match real patterns
- All data persists to disk; `stackyard gcp reset` wipes everything
- No real charges, no quota enforcement, no rate limiting
