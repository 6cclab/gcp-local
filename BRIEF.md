# local-stack: LocalStack for Google Cloud Platform

## What It Is
A local emulator stack for GCP (Google Cloud Platform) services, modeled after LocalStack's approach for AWS. Enables developers to use real GCP client SDKs locally with zero configuration changes — just point at `localhost` and get working responses.

## The Problem
Developers need to test GCP-dependent code locally:
- Real GCP calls incur costs (even at $0 tiers, quotas apply)
- Integration testing against production is slow/risky
- Mocking the full GCP API surface is tedious
- Local development workflows require real-ish service behavior

## The Solution
`local-stack` runs lightweight emulated services on localhost that implement real GCP REST API contracts. Use real `google-cloud-go` client libraries pointing at `localhost:9001` instead of production endpoints.

## Target User
Backend developers building applications on Google Cloud who need local testing capabilities, CI/CD pipeline emulation, or just want to iterate faster without hitting the cloud.

## Core Services (Phase 1)
1. **Cloud Storage** - Bucket/object CRUD, presigned URLs, ACLs (High fidelity)
2. **Pub/Sub** - Topics/subscriptions, publish/subscribe, ack/nack, push/pull (Medium-High)
3. **Secret Manager** - Secret CRUD, versioning, encrypted at rest (High)
4. **IAM** - Service accounts, role assignments (Medium)
5. **Functions/Cloud Run** - Deploy/invoke serverless functions (Medium)

## Infrastructure as Code
Teams bootstrap GCP with IaC, so local-stack must accept the same code. The goal: the Terraform (or
OpenTofu) config that builds a real project builds the local stack too, with no edits to it.

- **Terraform / OpenTofu (primary).** `local-stack terraform <args>` and `local-stack tofu <args>` wrap
  the tool. For the length of one command they add `local_stack_override.tf` (Terraform merges
  `*_override.tf` files into the config), then remove it. The override:
  - forces a `local` backend (`local-stack.tfstate`), so a local run never reads or writes the team's
    real remote state;
  - sets the provider's placeholder `access_token` and every `*_custom_endpoint` the installed provider
    version has (read from `providers schema -json`, so the list always matches the version).
    Emulated APIs point at their service; every other API points at the **gateway** (base port, 9000).

  The wrapper also keeps its own `TF_DATA_DIR` (`.terraform-local-stack/`), so the real `.terraform/`
  is never reconfigured, and (outside `init`, which downloads providers) routes all other traffic
  through the gateway as an HTTP proxy, which refuses it. A call the override can't redirect (an aliased provider block, a token exchange, a
  remote state read) fails with "local-stack blocked a call to <host>" instead of reaching Google.
- **Gateway.** Answers the project lookups most configs make through `data "google_project"`
  (Resource Manager `projects.get`, Cloud Billing `billingInfo`), stores project IAM policies
  (Resource Manager `getIamPolicy`/`setIamPolicy`, behind `google_project_iam_*`), and answers every
  API local-stack doesn't emulate with 501 naming the API.
- **Fields local-stack doesn't model** (bucket `lifecycle`, `cors`, `website`, `logging`; object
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
(`cmd/local-stack/terraform_test.go`).

## Tech Stack
- **Language**: Go 1.23+
- **CLI Framework**: `github.com/spf13/cobra`
- **Database**: SQLite (via `mattn/go-sqlite3`)
- **HTTP Server**: Standard library `net/http`, custom middleware. Unencrypted HTTP/2 is on, so gRPC
  clients connect to the same ports as REST clients
- **gRPC**: `google.golang.org/grpc`, for APIs whose client libraries use gRPC (Pub/Sub). Their REST
  API is transcoded from the `google.api.http` annotations in the API's protos (`pkg/rest`), so one
  implementation answers both
- **Serialization**: `encoding/json`, `golang.org/x/net/html/charset` for text

## Architecture
Single binary with embedded per-service HTTP servers on dedicated ports:
```
localhost:9000 → Gateway          (project lookups, "not emulated" answers, network guard)
localhost:9001 → Cloud Storage (REST API)
localhost:9002 → Pub/Sub          (gRPC for client libraries and REST, on one port)
localhost:9003 → Functions        (REST + handler proxy)
localhost:9004 → IAM              (service accounts; gRPC and REST, on one port)
localhost:9005 → Secret Manager   (gRPC and REST, on one port)
```

Each service shares a persistent state directory (`~/.local-stack/projects/<project>/`).

## Data Model
- **Metadata**: SQLite per-project databases for topics, buckets, secrets, policies
- **Blob data**: One file per object generation under `projects/<p>/storage/<bucket>/`. Not a gsutil-style
  tree: GCS allows names a filesystem can't hold (`a` next to `a/b`, names ending in `/`)
- **Pub/Sub messages**: SQLite too, one row per message per subscription, holding its lease, deadline
  and delivery attempts. Retention and deadlines run on the service's clock, so tests can step it
- **Secret values**: encrypted with AES-256-GCM, with a key generated on first start and kept in the
  state directory (`secretmanager.key`, mode 0600). It keeps values out of the database file, not away
  from anyone who can read your home directory. `reset` leaves the key in place
- **IAM policies**: one table per project database (`pkg/iampolicy`), shared by every service that has
  resources with policies: buckets, topics, subscriptions, secrets, service accounts, projects
- **Persistence**: Every change is written through to SQLite, so nothing is lost on a crash or
  restart; `local-stack reset` clears all

## Auth Model
No real GCP credentials needed. A local config file (`~/.local-stack/config.json`) defines projects and endpoints. All endpoints bypass auth checks — purely for development/testing.

CLI commands:
```bash
local-stack start    # Start all services (foreground)
local-stack stop     # Graceful shutdown
local-stack status   # Show running state + project info
local-stack config PROJECT  # Set default project
local-stack reset [--project]  # Wipe state
```

## Directory Structure
```
local-stack/
├── cmd/local-stack/       # CLI entry point
│   ├── main.go            # Program entry
│   ├── root.go            # Root command
│   ├── start.go           # Start stack
│   ├── stop.go            # Stop all services
│   ├── config.go          # Config management
│   ├── reset.go           # State wipe
│   └── terraform.go       # terraform/tofu wrappers (override, local state, network guard)
├── pkg/gateway/           # Project lookups + "not emulated" for every other API
├── pkg/iac/               # Renders the Terraform override from the provider schema
├── pkg/localstack/        # Shared library
│   ├── config.go          # Configuration loader
│   ├── models.go          # All GCP resource types
│   ├── server.go          # HTTP server lifecycle manager
│   └── store.go           # SQLite persistence helpers
├── pkg/storage/           # Cloud Storage emulator
│   ├── bucket.go          # Bucket CRUD
│   └── object.go          # Object CRUD + presigned URLs
├── pkg/pubsub/            # Pub/Sub emulator
│   ├── service.go         # Topics and subscriptions
│   ├── delivery.go        # Publish, pull, streaming pull, push, ack/nack, dead letters
│   ├── rules.go           # Pure rules: names, filters, update masks, backoff, ordering
│   └── server.go          # gRPC and REST on one port
├── pkg/rest/              # REST → gRPC transcoding from google.api.http annotations
├── pkg/functions/         # Functions emulator
│   ├── handler.go         # REST endpoint handlers
│   └── deployer.go        # Deploy/list/invoke logic
├── pkg/iam/               # IAM emulator
│   ├── service.go         # Service accounts and their IAM policies
│   ├── keys.go            # Service account keys
│   └── rules.go           # Pure rules: account IDs, names
├── pkg/iampolicy/         # IAM policies for every service's resources (etags, masks, validation)
├── pkg/secretmanager/     # Secret Manager emulator
│   ├── service.go         # Secrets, versions, IAM policies
│   └── rules.go           # Pure rules: names, version references, checksums, encryption
├── tests/                 # Tests per service
│   ├── storage_test.go
│   ├── pubsub_test.go
│   ├── secretmanager_test.go
│   ├── functions_test.go
│   └── iam_test.go
├── examples/hello_app/    # Example apps
├── examples/terraform/    # Terraform configs used by the IaC acceptance tests
├── BRIEF.md               # This document
└── go.mod                 # Module definition
```

## Phase Plan
### Phase 1: Foundation + Cloud Storage
- Project scaffold, cobra CLI, package structure
- Server lifecycle manager (`pkg/localstack/server.go`)
- Config loader (`~/.local-stack/config.json`)
- **Cloud Storage** — full bucket CRUD, object CRUD, presigned URLs, ACLs

### Phase 1b: IaC foundation (done after Phase 1, before Phase 2)
- `local-stack terraform` / `local-stack tofu` wrappers, and the gateway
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

Not emulated: seek and snapshots, schemas, topic and subscription IAM (Phase 3), exactly-once
delivery, BigQuery and Cloud Storage subscriptions. Calls to them fail with 501 (UNIMPLEMENTED).
Stored and returned but without effect: subscription expiration (subscriptions never expire), topic
retention, `retain_acked_messages`, message storage policy, KMS keys, and push authentication (no
OIDC token is sent).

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

Not emulated: custom roles, service account undelete (deletes are immediate), key upload, signBlob
and signJwt, workload identity, regional secrets, secret rotation, and filters on list calls. These
fail with 501. Stored but without effect: secret expiry (secrets don't expire) and
`version_destroy_ttl` (destroy is immediate). Secret names use the project ID; real Secret Manager
returns the project number.

The Terraform provider waits on its own after creating a service account (10s), a key (10s) and each
IAM member (3s; 6s for project members), so the IAM example takes about 30s to apply even though
every call returns at once.

### Phase 4: Functions + Polish
- **Functions** — deploy/list/invoke/delete via HTTP handlers
- IaC acceptance bar for functions
- Client injection helper (`SetEndpoints(project string)` for google-cloud-go)
- Dashboard for inspection/debugging
- Documentation, examples, README

## Key Design Decisions
1. **Per-service ports**: Each service on its own port for clean routing and isolation
2. **Real REST endpoints**: Match GCP's actual URL patterns so clients need minimal config. For
   gRPC APIs, the REST paths come from the same annotations Google's front ends use
3. **No auth bypass needed**: All endpoints are local-only; skip credential validation entirely.
   IAM policies are stored and returned so IaC can manage them, but nothing checks them
4. **SQLite + filesystem**: Simple, zero-config persistence that mirrors real storage semantics
5. **Per-project isolation**: State directory per project matches GCP's multi-project workflows
6. **IaC without edits**: Terraform configs reach local-stack through override files and endpoint
   settings, never through a fork of the provider or changes to the user's `.tf` files

## Future (Post-MVP)
- BigQuery emulation
- Cloud SQL / Spanner emulation
- Firestore emulation
- Compute Engine (minimal VM/instance management)
- Vertex AI model serving proxy
- Logging/Monitoring aggregation
- Dashboard UI for inspecting state/logs
- Web UI for manual testing endpoints

## Notes
- This is a **development tool**, not meant for production use or high availability
- GCP REST API contracts are the source of truth — endpoints must match real patterns
- All data persists to disk; `local-stack reset` wipes everything
- No billing integration, no quota enforcement, no rate limiting
