# stackyard

Cloud services on your machine, for development and tests. One command, `stackyard`, runs three
clouds, each under its own name:

- **gcp-local** (`stackyard gcp`): Google Cloud. Cloud Storage, Pub/Sub, Cloud Run functions, IAM,
  Secret Manager, Cloud Run services, jobs and worker pools, Firestore, Datastore, Cloud Spanner,
  Cloud Bigtable, BigQuery, Cloud SQL (PostgreSQL, MySQL and SQL Server), AlloyDB, Dataproc,
  Memorystore for Redis, Cloud Tasks, Cloud Scheduler, Cloud KMS, Artifact Registry, Eventarc
  triggers, Cloud Workflows, Cloud Logging, Cloud Monitoring, Cloud DNS, external Application Load
  Balancers, VPC networks, and Firebase's Realtime Database and Authentication. Each service has
  its own port, and state is kept under `~/.gcp-local`. Google's own client libraries,
  `gcloud`-style REST calls and Terraform work against it. This README covers it.
- **aws-local** (`stackyard aws`): AWS. S3, SQS, SNS, DynamoDB, Lambda, Kinesis and more on one
  port, for the AWS SDKs, the CLI and Terraform. See [docs/aws-local.md](docs/aws-local.md).
- **github-local** (`stackyard github`): runs a repository's GitHub Actions workflows on your
  machine, each job on GitHub's own runner in Docker, `actions/checkout` and other actions
  included. It's early: caching and artifacts don't work yet. See
  [docs/github-local.md](docs/github-local.md).

All three serve the same console, with a picker to switch between them.

It's a development tool: by default there's no authentication, and IAM policies are stored but not
checked. [Enforcing IAM](#enforcing-iam) turns checking on for most services.

## Install

On macOS or Linux:

```sh
curl -fsSL https://raw.githubusercontent.com/6cclab/stackyard/main/install.sh | sh
```

It installs stackyard from the latest release into a directory already on your PATH
(`~/.local/bin`, Homebrew's `bin`, or `/usr/local/bin`, asking for sudo only there). It checks the
download against the release's checksums, and tells you if your shell would run a different copy.
`--version v0.2.0` picks a release, and `--dir DIR` picks the directory. Run it again to upgrade;
it replaces the copy the shell finds.

Or with Homebrew, or Go 1.26 or later:

```sh
brew install 6cclab/tap/stackyard
go install github.com/6cclab/stackyard/cmd/stackyard@latest   # into $(go env GOPATH)/bin
```

Functions, Cloud Run services and jobs, Firestore, Datastore, Realtime Database, Firebase
Authentication, Spanner, Bigtable, BigQuery, Cloud SQL, AlloyDB, Dataproc and Memorystore for Redis
need Docker, as do aws-local's DynamoDB, Lambda, RDS and EKS, and every github-local job. The other
services don't.

To build from a checkout (no C compiler needed; SQLite is pure Go):

```sh
git clone https://github.com/6cclab/stackyard.git && cd stackyard
go install ./cmd/stackyard
```

## Choose your clouds

Only Google Cloud is turned on at first. Turn on the others you use:

```sh
stackyard config clouds gcp,aws,github
```

`stackyard start`, `stop` and `status` act on the clouds that are turned on, and the console at
`http://localhost:9500/` lists them. Each cloud's own commands are under its name, whether it's
turned on or not: `stackyard aws start` starts AWS by itself, and `stackyard gcp env` prints
gcp-local's variables.

## Start

```sh
stackyard start
```

```
gcp-local is running (pid 4242). Press Ctrl+C to stop.

  gateway        http://localhost:9000
  storage        http://localhost:9001    export STORAGE_EMULATOR_HOST=http://localhost:9001
  pubsub         http://localhost:9002    export PUBSUB_EMULATOR_HOST=localhost:9002
  functions      http://localhost:9003
  iam            http://localhost:9004
  secretmanager  http://localhost:9005
  run            http://localhost:9006
  firestore      http://localhost:9007    export FIRESTORE_EMULATOR_HOST=localhost:9007
  compute        http://localhost:9008
  tasks          http://localhost:9009
  scheduler      http://localhost:9010
  kms            http://localhost:9011
  artifactregistry http://localhost:9012
  eventarc       http://localhost:9013
  logging        http://localhost:9014
  monitoring     http://localhost:9015
  dns            http://localhost:9016
  redis          http://localhost:9017
  sql            http://localhost:9018
  spanner        http://localhost:9019    export SPANNER_EMULATOR_HOST=localhost:9019
  bigtable       http://localhost:9020    export BIGTABLE_EMULATOR_HOST=localhost:9020
  datastore      http://localhost:9021    export DATASTORE_EMULATOR_HOST=localhost:9021
  bigquery       http://localhost:9022    export BIGQUERY_EMULATOR_HOST=http://localhost:9022
  workflows      http://localhost:9023
  alloydb        http://localhost:9024
  vertexai       http://localhost:9025
  gke            http://localhost:9026
  dataproc       http://localhost:9027
  database       http://localhost:9028    export FIREBASE_DATABASE_EMULATOR_HOST=localhost:9028
  auth           http://localhost:9029    export FIREBASE_AUTH_EMULATOR_HOST=localhost:9029

Console: http://localhost:9000/_gcp-local/

State: /Users/you/.gcp-local
```

| Port | Service | Clients find it through |
|------|---------|-------------------------|
| 9000 | Gateway: Resource Manager projects and project IAM, Service Usage, Certificate Manager, Serverless VPC Access, Network Connectivity, API Keys, Memorystore for Valkey, OS Config patch deployments, Service Networking connections, Datastream, Firebase web apps, Cloud Billing and Billing Budgets, the console, and a 501 for every API gcp-local doesn't emulate | Terraform override |
| 9001 | Cloud Storage (JSON API, XML object paths, signed URLs) | `STORAGE_EMULATOR_HOST` |
| 9002 | Pub/Sub (gRPC and REST) | `PUBSUB_EMULATOR_HOST` |
| 9003 | Cloud Run functions (Cloud Functions v2 API, and the functions themselves) | endpoint option |
| 9004 | IAM service accounts and keys (gRPC and REST) | endpoint option |
| 9005 | Secret Manager (gRPC and REST) | endpoint option |
| 9006 | Cloud Run services (Cloud Run Admin API v2, and the services themselves) | endpoint option |
| 9007 | Firestore (Google's emulator, and the Firestore Admin API) | `FIRESTORE_EMULATOR_HOST` |
| 9008 | Compute API: VMs, disks, images, instance groups, load balancers and VPC networking | endpoint option |
| 9009 | Cloud Tasks (gRPC and REST) | endpoint option |
| 9010 | Cloud Scheduler (gRPC and REST) | endpoint option |
| 9011 | Cloud KMS (gRPC and REST) | endpoint option |
| 9012 | Artifact Registry (gRPC and REST), its Docker registry and its npm, Maven, Python, apt, yum, Go, generic and KFP repositories | endpoint option; `docker push localhost:9012/...` |
| 9013 | Eventarc triggers (gRPC and REST) | endpoint option |
| 9014 | Cloud Logging (gRPC and REST) | endpoint option |
| 9015 | Cloud Monitoring (gRPC and REST) | endpoint option |
| 9016 | Cloud DNS (REST), and a DNS server on the same port over UDP and TCP | endpoint option; `dig @localhost -p 9016 www.example.com` |
| 9017 | Memorystore for Redis (gRPC and REST); each instance listens on its own port | endpoint option; the instance's `host` and `port` |
| 9018 | Cloud SQL Admin API (v1beta4). Public instances publish their database ports, shown in the console | endpoint option |
| 3307 | Cloud SQL connector TLS tunnel | Cloud SQL connectors and Auth Proxy v2 |
| 9019 | Cloud Spanner (Google's emulator, with instance updates and IAM added; gRPC and REST) | `SPANNER_EMULATOR_HOST` |
| 9020 | Cloud Bigtable (Google's emulator for data and tables, and the Instance Admin API) | `BIGTABLE_EMULATOR_HOST` |
| 9021 | Datastore (Google's Firestore emulator in Datastore mode) | `DATASTORE_EMULATOR_HOST` |
| 9022 | BigQuery (the open-source bigquery-emulator, with dataset access lists, IAM and Cloud Storage loads added) | `BIGQUERY_EMULATOR_HOST` (Python, Node.js); endpoint option (Go) |
| 9023 | Cloud Workflows: the Workflows API and the Workflow Executions API (gRPC and REST) | endpoint option |
| 9024 | AlloyDB Admin API (v1, gRPC and REST). The connector listens on 5433, and direct PostgreSQL addresses are in each instance's `ipAddress` | endpoint option |
| 9025 | Vertex AI generative inference (REST and gRPC) | `GOOGLE_VERTEX_BASE_URL` (Go Gen AI SDK) |
| 9026 | Kubernetes Engine API (v1 gRPC, v1 and v1beta1 REST). Each Kubernetes API server publishes its own localhost port | endpoint option |
| 9027 | Dataproc v1 REST and gRPC | endpoint option |
| 9028 | Firebase Realtime Database (Firebase's emulator, REST and WebSocket) | `FIREBASE_DATABASE_EMULATOR_HOST` |
| 9029 | Firebase Authentication (the Firebase CLI's emulator) | `FIREBASE_AUTH_EMULATOR_HOST` |
| 9100+ | One port for each load balancer's forwarding rule | `stackyard gcp status` |

### The console

`stackyard start` serves the console for every cloud on one address, `http://localhost:9500/`
(`STACKYARD_CONSOLE_PORT` moves it). It opens on gcp-local's console, and AWS accounts and GitHub
repositories open on the same address. When you start clouds by name (`stackyard gcp start`), run
`stackyard console` for that address, or use each cloud's own: `http://localhost:9000/_gcp-local/`
for gcp-local.

gcp-local's console is a management UI for everything it holds:

- **Projects and accounts**: the page the console opens on, and where the logo goes. It lists every
  project of gcp-local and every account of aws-local (each opens in that console's default region),
  with a search box. A cloud that isn't running shows the command that starts it, with a copy button,
  and the page looks again when you return to the window. A cloud that isn't running and isn't
  turned on ([Choose your clouds](#choose-your-clouds)) isn't listed. The Cloud menu in the top bar opens the
  other cloud's console at its default project or account, or shows the start command if it isn't
  running, and links back to this page.
- **Overview**: errors in the logs, the containers gcp-local started with their memory, and the
  state directory's size, over 15 minutes, an hour or since start; every service with its port,
  status, resource count and how many of those Terraform manages; recent log entries.
- **Resources**: every resource type gcp-local serves, listed per project, opened, edited in
  place or as JSON (checked against the API's schema, with each field's docs beside it), created and
  deleted. Changes go through the services' own APIs, as Terraform's do. That includes workflows
  with their executions, AlloyDB clusters, instances, users and backups, and Pub/Sub snapshots and
  schemas. Long lists load a page at a time, with Load more.
- **Terraform**: resources Terraform manages are marked `tf`. Saving a change to one first shows
  what the next `terraform apply` puts back, nested blocks and maps included, and the HCL that would
  keep the change. Values Terraform marks sensitive are never read.
  `stackyard gcp terraform` and `tofu` record each configuration they run in
  (`~/.gcp-local/terraform-dirs.json`); the console reads their `gcp-local.tfstate`.
- **Actions**: upload, download and delete objects; publish to a topic; pull and ack a
  subscription's messages; add a secret version and read one; run a Cloud Run job and read each
  task's output; read a function's build log; edit Firestore documents; see an alert policy's
  incidents.
- **Firestore import and download**: in a collection, Import JSON writes the documents of a file (an
  object keyed by document ID, or an array whose documents get new IDs; a document with the same ID is
  replaced) and Download JSON saves the collection's documents, without subcollections, as
  `<collection>.json`. Timestamps and references import as strings.
- **Realtime Database**: Browse a node's children (the first 300 keys) and open nested nodes. Edit a
  child's value as JSON, then Save or Revert, or Delete it after a confirmation. Import JSON writes a
  file's top-level keys as children of the node: each replaces the child of the same key and the
  others stay. Download JSON saves the node and everything under it as `<database>-<path>.json`. Rules
  opens the database's security rules. The console reads and writes as the database's owner, so the
  rules don't apply to it.
- **Invoke** a function or a Cloud Run service: an HTTP request, or the Pub/Sub or Cloud Storage
  event Eventarc would deliver (nothing is published), with the call's log entries.
- **Logs**: entries filtered with the Logging query language.

Like every gcp-local API, the console has no sign-in: anyone who can reach the gateway can change
resources. Services listen on `localhost` unless the config sets another address.

The console is a React app in `web/`, built into `pkg/console/dist` and embedded in the binary, so
`go build` needs no Node. After changing it, run `npm run build` in `web/` and commit the result.
`npm test` runs its unit tests and `npm run e2e` its browser tests against a real `gcp-local
start`.

## Use it from code

The Cloud Storage, Pub/Sub, Firestore, Spanner, Bigtable and Datastore libraries look for an emulator
variable, and so do BigQuery's Python and Node.js libraries. `eval "$(stackyard gcp env)"` sets them all (`start` prints them too). The other services
have no such variable, so point the client at the port, without credentials:

```go
sm, err := secretmanager.NewRESTClient(ctx,
	option.WithEndpoint("http://localhost:9005"),
	option.WithoutAuthentication())
```

In Go, `pkg/gcp/client` does both. It finds the running gcp-local, sets the emulator variables in
your process and gives you the options for the rest:

```go
ep, err := client.SetEndpoints("my-project")
gcs, _ := storage.NewClient(ctx)                                // uses STORAGE_EMULATOR_HOST
sm, _ := secretmanager.NewClient(ctx, ep.GRPC("secretmanager")...) // gRPC, no TLS
fns, _ := functions.NewFunctionRESTClient(ctx, ep.REST("functions")...)
bq, _ := bigquery.NewClient(ctx, "my-project", ep.REST("bigquery")...)
```

The module path is `gcp-local`, so another module needs a `replace` directive pointing at a clone
of this repo to import it.

`stackyard gcp env` and `client.SetEndpoints` refuse to run when the run state puts a service anywhere
but this machine: an empty URL, an `https` URL or a LAN address. A damaged run state or a `listen`
setting can't point a client at Google Cloud that way. `stackyard gcp env` also warns, on stderr, when
your shell already sets an emulator variable (`STORAGE_EMULATOR_HOST` and the like) to something
other than gcp-local's address, such as a stale port from an earlier run.

### gcloud

`eval "$(stackyard gcp env)"` also points gcloud at gcp-local: an endpoint for each API it serves,
the default project, and a placeholder access token, so gcloud never sends your own credentials.
Checked with gcloud 594, a create or list command or two in each group: `gcloud storage`, `pubsub`,
`secrets`, `iam`, `kms`, `tasks`, `scheduler`, `logging`, `monitoring`, `dns`, `redis`, `sql`,
`spanner`, `bigtable`, `firestore`, `artifacts`, `eventarc`, `workflows`, `alloydb`, `compute`, `projects`
and `services`. Cloud Run functions need `--v2` (`gcloud functions list --v2`).
`gcloud run` doesn't work: it uses Cloud Run's older v1 API, and gcp-local serves v2.
`eval "$(stackyard gcp env --unset)"` puts gcloud back.

## Cloud Billing

Cloud Billing and Billing Budgets use the gateway port (9000 by default). Set a Go REST client's
endpoint to `http://localhost:9000`. The Terraform wrapper routes the Cloud Billing and Billing Budgets
provider endpoints there automatically. The [billing example](examples/gcp/terraform/billing)
shows a project billing link, a subaccount, an IAM member, a separate project billing association
and a budget with a Pub/Sub topic.

The default open USD account is `000000-000000-000000` (`gcp-local billing account`).
Linking a project to an unknown account creates an open account named `Billing account <ID>`.
IDs must have three groups of six uppercase hexadecimal digits separated by hyphens. A malformed
resource name returns `400 INVALID_ARGUMENT`. An unlinked project reports billing disabled.

### Estimated spend and local test charges

The Cloud Billing console page shows recorded gross USD spend by project and service. While the
stack is running, billing samples linked projects on the service clock every minute and records
usage intervals and estimated costs in SQLite. Estimates use fixed USD list prices from the
local Billing Catalog and differ from Google's billing. They cover Compute Engine vCPU and
memory hours by machine type, Cloud Storage stored GiB-months by sampled storage class
(730 hours per month), Cloud Run CPU and memory seconds for sampled service instances, and
Cloud SQL runnable instance hours at one fixed rate. Sampling can miss short-lived resources,
capacity changes between samples and time while the emulator is stopped. Cloud Run jobs and
worker pools, VM disks, network traffic, Storage operations and other services have no estimates.

`POST /_gcp-local/billing/usage` is a gcp-local-only endpoint for tests and demos. It returns
204 and adds a charge. Use the catalog IDs or your own service and SKU identifiers.

```sh
curl -X POST http://localhost:9000/_gcp-local/billing/usage \
  -H 'Content-Type: application/json' \
  -d '{"project":"my-project","service":"6F81-5844-456A","sku":"0000-0000-0001","cost":51}'
```

Optional fields include `amount`, `labels`, `credits` (a map from credit type to negative USD
amount), and RFC 3339 `start` and `end`. Omitted times record a point charge at the current
service time. Charges use the project's linked billing account or the default account if
unlinked. Set `billingAccount` to charge a different existing account.
`GET /_gcp-local/billing/spend` returns the same all-time gross totals as the console.

### Budget updates

Budgets filter by projects, services, subaccounts, labels, credit treatment and known resource
ancestors. The local REST extension `budgetFilter.skus` accepts SKU IDs or
`services/SERVICE/skus/SKU` names. Usage that spans period boundaries is prorated by time.
Month, quarter, year and custom-date boundaries use Pacific time. A previous-period budget uses
that full period's filtered spend. The forecast projects spend linearly by multiplying accrued
spend by the ratio of total period time to elapsed period time.

Budget updates publish at the first service tick after each six-hour UTC boundary. Each update
contains the current cost and the highest configured actual and forecast thresholds reached, when
applicable. Under IAM enforcement, grant `roles/pubsub.publisher` on the destination topic to
`serviceAccount:billing-budget-alert@system.gserviceaccount.com`. Default IAM recipient settings
and Monitoring channels are stored. Email delivery is out of scope.
[Notification format](https://docs.cloud.google.com/billing/docs/how-to/budgets-programmatic-notifications) ·
[Publisher identity](https://docs.cloud.google.com/organization-policy/restrict-domains)

### BigQuery billing export

Enable BigQuery, create a dataset in the emulator, and set the following in the gcp-local JSON
config. This setting is local to gcp-local.

```json
{"billing":{"export_dataset":"projects/my-project/datasets/billing"}}
```

On service ticks, billing publishes recorded usage in batches to
`gcp_billing_export_v1_<ACCOUNT>`, replacing account ID hyphens with underscores. The first export
to a dataset includes existing records. The schema includes `billing_account_id`, `project`
(ID and number), `service` and `sku` (ID and description), `usage` (amount and unit in usage and
pricing units), `cost`, `cost_type`, `currency`, `currency_conversion_rate`, `invoice.month`,
`labels` (key and value), `credits` (type and amount), and usage start, usage end and export
timestamps. Export retries use stable insert IDs. [Standard usage cost schema](https://docs.cloud.google.com/billing/docs/how-to/export-data-bigquery-tables/standard-usage)

## Terraform and OpenTofu

Run your own config against gcp-local, unchanged:

```sh
stackyard gcp terraform init
stackyard gcp terraform apply
```

`stackyard gcp tofu …` does the same with OpenTofu. The Google provider works from 6.x (the
[6.x example](examples/gcp/terraform/provider-6) pins it). For each command, gcp-local adds an override
file that points every Google API at gcp-local and keeps state in `gcp-local.tfstate`, and
removes the file afterwards. The override also turns off the provider's request batching, which
otherwise holds project IAM and Service Usage calls for 3 seconds each time. Calls to other hosts
are blocked, except during `init`.

[`examples/gcp/terraform`](examples/gcp/terraform) has configs for each service:
[Cloud Storage](examples/gcp/terraform/storage), [Pub/Sub](examples/gcp/terraform/pubsub),
[IAM and Secret Manager](examples/gcp/terraform/iam), [secret rotation, expiry and regional secrets](examples/gcp/terraform/secretmanager), [workload identity federation](examples/gcp/terraform/iam-federation), [functions](examples/gcp/terraform/functions),
[Cloud Run](examples/gcp/terraform/run), [Firestore](examples/gcp/terraform/firestore), a
[load balancer](examples/gcp/terraform/loadbalancer), an [internal load balancer](examples/gcp/terraform/internal-lb),
a [VPC network](examples/gcp/terraform/network), [Certificate Manager, VPC Access and Network Connectivity](examples/gcp/terraform/network-apis), a
[Cloud Tasks queue](examples/gcp/terraform/tasks), [Cloud Scheduler jobs](examples/gcp/terraform/scheduler),
[Cloud KMS keys](examples/gcp/terraform/kms), [Artifact Registry repositories](examples/gcp/terraform/artifactregistry) and [package formats](examples/gcp/terraform/artifactregistry-formats),
a [Cloud Run job](examples/gcp/terraform/runjob), [Eventarc triggers](examples/gcp/terraform/eventarc),
[Cloud Logging sinks, buckets and metrics](examples/gcp/terraform/logging),
[Cloud Monitoring alerts, uptime checks, SLOs and a dashboard](examples/gcp/terraform/monitoring),
[Cloud Monitoring alerts that fire](examples/gcp/terraform/monitoring-alerts),
[Cloud DNS zones, records and policies](examples/gcp/terraform/dns),
[Memorystore for Redis instances](examples/gcp/terraform/redis) and
[Cloud SQL instances](examples/gcp/terraform/sql) (PostgreSQL and MySQL, with databases and users),
[Spanner instances and databases](examples/gcp/terraform/spanner) and
[Bigtable instances, tables and app profiles](examples/gcp/terraform/bigtable),
[Pub/Sub schemas](examples/gcp/terraform/pubsub-schema),
[Pub/Sub across projects](examples/gcp/terraform/pubsub-cross-project),
[Pub/Sub BigQuery and Cloud Storage subscriptions](examples/gcp/terraform/pubsub-export),
[Cloud Storage data protection](examples/gcp/terraform/storage-protect),
[workflows, one waiting on a callback](examples/gcp/terraform/workflows) and
[an AlloyDB cluster](examples/gcp/terraform/alloydb), and
[Dataproc clusters, jobs and batches](examples/gcp/terraform/dataproc).

## Firebase

Use your installed Firebase CLI with a running gcp-local stack:

```sh
stackyard gcp firebase deploy --only firestore:rules,firestore:indexes,storage,database,hosting,functions
```

Firestore rules are applied by the emulator and restored after restart. Firestore composite indexes
and field overrides use the local Firestore Admin API. Firebase Storage rulesets and releases are
stored without enforcement. Realtime Database rules are stored without a Realtime Database data
service.

Hosting serves the live release at `http://SITE.web.app.localhost:9000` using the gateway port.
Preview channels use `http://SITE--CHANNEL.web.app.localhost:9000`. Releases serve uploaded files
and apply redirects, headers, static URL options, and rewrites to files, functions and Cloud Run.
Hosting rewrites preserve the original request path and query.

First- and second-generation functions build and run in Docker. First-generation HTTP, Pub/Sub,
Storage, and Firestore functions use the v1 API. First-generation deployments snapshot Runtime Config
into `CLOUD_RUNTIME_CONFIG`. Use `stackyard gcp firebase functions:config:set` and `functions:config:get`
to manage it. Firebase CLI versions that gate these commands require
`FIREBASE_CLI_EXPERIMENTS=legacyRuntimeConfigCommands`.

`stackyard gcp firebase ext:install publisher/extension@version` stores an instance without consulting the
publisher registry. A local directory with an `extension.yaml` also works. Use `stackyard gcp firebase
ext:list` to list the instances. Extensions do not run.

Web apps (`projects/P/webApps`, what `google_firebase_web_app` manages) are stored on the gateway:
create, get, list, update, remove (30 days to undelete, or `immediate`) and undelete, and the app's
`config`. An app gets an ID shaped like Google's (`1:NUMBER:web:HEX`). One created without an
`apiKeyId` gets a made-up key ID: no key is added to the API Keys service.

The wrapper uses isolated CLI settings and local API endpoints. With IAM enforcement enabled it
deploys as `gcp-local:admin`. See the [Firebase example](examples/gcp/firebase) for setup and requests.

## Cloud Storage data protection

Buckets and objects can be protected as they are in Cloud Storage. Point Google's client or Terraform
at the storage port as for any other bucket. Only encryption with a Cloud KMS key needs setup: the key
must exist in gcp-local's Cloud KMS.

- **Retention policy.** `retentionPolicy.retentionPeriod` on a bucket. Objects can't be deleted or
  overwritten until their `retentionExpirationTime`, which is the created time plus the period.
  `lockRetentionPolicy` (the Go client's `LockRetentionPolicy`, Terraform's `is_locked`) makes the
  policy permanent: it can be extended, not shortened or removed. The call needs
  `ifMetagenerationMatch`.
- **Holds.** `temporaryHold` and `eventBasedHold` on objects, `defaultEventBasedHold` on the bucket. A
  held object can't be deleted or overwritten. Releasing an event-based hold starts the retention
  period from that moment.
- **Object retention.** Create the bucket with object retention on (`enable_object_retention` in
  Terraform, `SetObjectRetention(true)` in Go), then give objects a `retention` with a mode and a
  `retainUntilTime`. An unlocked retention can be removed, shortened or locked by an update with
  `overrideUnlockedRetention=true`. A locked one can only be extended. Deleting a retained object
  before its time fails, but in a versioned bucket you can still make it noncurrent.
- **Soft delete.** On by default, for 7 days. A deleted or overwritten object stays hidden until its
  hard delete time. List such objects with `softDeleted=true` and restore one with
  `POST /b/BUCKET/o/OBJECT/restore?generation=N` (the Go client's `Restore`); the restored object is a
  new generation. A bucket's `softDeletePolicy.retentionDurationSeconds` is 0 (off) or 7 to 90 days,
  and a change only affects objects deleted afterwards. Expiry follows gcp-local's clock, and an
  expired object is removed the next time its bucket is used. Until then it stays on disk. Cloud
  Logging's file writes to a bucket keep no soft-deleted copies.
- **Bucket recovery.** Soft-deleted buckets keep their metadata and soft-deleted objects until
  expiry. List them with `buckets.list?softDeleted=true` or fetch and restore one by generation.
  To recover objects after restoring a bucket, use object restore or submit an `objects.bulkRestore`
  job. Jobs support name globs, creation and deletion time ranges, overwrite control, and source
  ACL copying. Use `/b/BUCKET/operations` to list, get, or cancel jobs.
- **Cloud KMS keys.** Set `encryption.defaultKmsKeyName` on a bucket or `kmsKeyName` on an object
  write. The key must be in the bucket's region or a multi-region that contains it. The project's
  Cloud Storage service agent needs `roles/cloudkms.cryptoKeyEncrypterDecrypter` on the key. Each
  new generation uses an AES-256-GCM data key wrapped with the chosen KMS version. Disabling or
  destroying that version prevents data reads.
- **Customer-supplied keys.** Send the `x-goog-encryption-*` headers to encrypt a generation with
  AES-256-GCM. Media reads require the key and metadata exposes `customerEncryption.keySha256`.
  Rewrite can use separate source and destination keys. Compose takes a single CSEK shared by
  its source components and destination. Generations written before at-rest encryption was
  implemented keep their original on-disk format until rewritten.
- **Autoclass.** The service clock moves inactive objects to Nearline after 30 days. With Archive
  as the terminal class they move to Coldline after 90 days and Archive after 365 days. Reading
  the data returns the object to Standard.
- **Hierarchical namespace.** Create an HNS bucket with uniform bucket-level access. Object
  writes create parent folders. The Storage Control v2 gRPC and REST APIs create, get, list,
  delete, and rename folders. Rename moves the subtree and its objects atomically. The JSON
  API also exposes folders on the storage port for Terraform.
- **Storage Insights.** The storage port serves `/v1/projects/PROJECT/locations/LOCATION/reportConfigs`.
  Daily and weekly schedules write CSV inventory shards to the configured bucket on the service
  clock. Parquet reports and the report-details API are outside this implementation.
- **Anywhere caches.** Create, get, list, update, pause, resume, and disable persist cache
  configuration and state. All reads come directly from the emulator's single local store.

The [Terraform Storage example](examples/gcp/terraform/storage) includes CMEK, Autoclass, soft
delete, an HNS folder, and an inventory configuration.

## Pub/Sub

Publishers and subscribers use gRPC (`PUBSUB_EMULATOR_HOST`) or REST on one port. Pull, streaming pull
and push work, with ack deadlines, retry backoff, dead-letter topics, subscription filters and
ordering keys. Push subscriptions with an `oidc_token` send a locally signed bearer token for
the configured service account. The audience defaults to the push endpoint, and the gateway serves
the verification keys at `/oauth2/v3/certs`.

Subscriptions expire after 31 days without activity by default. Set `expiration_policy.ttl` to
change that interval, or send an empty expiration policy to keep a subscription indefinitely.
Open streaming pulls keep a subscription active. Pulls, acknowledgments, successful deliveries,
seeks and subscription updates reset the timer on the service clock.

A topic's `kms_key_name` must refer to an existing Cloud KMS encryption key with an enabled
primary version. Publishes fail with `FAILED_PRECONDITION` if that primary version is unavailable.
This checks key usability. Message bytes use the emulator's usual storage.
With `message_storage_policy.enforce_in_transit`, publishes through a recognized regional or
locational endpoint host outside `allowed_persistence_regions` fail with `FAILED_PRECONDITION`.
The emulator treats global and local endpoint hosts as having an unknown region and allows them.

- **Snapshots and seek.** `CreateSnapshot`, `GetSnapshot`, `ListSnapshots`, `UpdateSnapshot` (labels and
  expire time), `DeleteSnapshot`, `ListTopicSnapshots` and `Seek`. A snapshot keeps the messages the
  subscription hadn't acknowledged when you took it, and every message published after. It expires 7
  days after you take it, less the age of its oldest unacknowledged message, on gcp-local's clock.
  Seeking to a snapshot or a time puts the backlog back as it was: messages published at or after the
  time (or kept by the snapshot) are unacknowledged again, and earlier ones are acknowledged. Seeking
  drops every lease, so messages out for delivery come back at once. To seek back to messages that
  were already acknowledged, set `retain_acked_messages` on the subscription (they're kept for its
  `message_retention_duration`), or `message_retention_duration` on the topic, which also lets a
  subscription seek to before it existed.
- **Schemas.** The Schema service: create, get, list, delete, validate a schema or a message, and
  revisions (commit, rollback, list, delete a revision). A schema is Avro or Protocol Buffers
  (`definition` as `.proto` text without imports, or a compiled `FileDescriptorSet`), with JSON or
  binary encoding. A topic with `schema_settings` checks each message when it's published, and answers
  `INVALID_ARGUMENT` ("Invalid data in message: Message failed schema validation: ...") for one that
  doesn't fit, naming where. Delivered messages carry `googclient_schemaname`,
  `googclient_schemaencoding` and `googclient_schemarevisionid`. `first_revision_id` and
  `last_revision_id` limit the revisions a topic accepts. Deleting a schema sets its topics' schema to
  `_deleted-schema_`, and their publishes aren't checked. Terraform: `google_pubsub_schema` and a
  topic's `schema_settings`.
- **Exactly-once delivery.** A subscription with `enable_exactly_once_delivery` hands out ack IDs that
  work once, until their ack deadline. `Acknowledge` and `ModifyAckDeadline` answer
  `FAILED_PRECONDITION` with an `ErrorInfo` detail naming each failed ack ID
  (`PERMANENT_FAILURE_INVALID_ACK_ID`), which is how a client library's `AckWithResult` learns an ack
  didn't count. It works with pull subscriptions only, as in Google Cloud: a push endpoint is refused.
  Acks and deadline changes sent over streaming pull get per-ID confirmations on the same stream.
  The Go client uses the unary calls.

Topics and subscriptions can be in different projects, as when `shop-dev` publishes and `shop-prod`
subscribes: a subscription names a topic in any project, and so can its dead-letter policy. The
topic lists the subscription; each project lists only its own. Pull, streaming pull, push, dead
letters, snapshots and seek work across projects, and deleting the topic detaches the other
project's subscriptions. IAM grants on either side (such as the subscriber's service account on the
publisher's topic) are checked when [IAM is enforced](#enforcing-iam), and only stored otherwise. [`examples/gcp/terraform/pubsub-cross-project`](examples/gcp/terraform/pubsub-cross-project)
sets one up.

**Export subscriptions.** A subscription with `bigquery_config`, `cloud_storage_config` or
`bigtable_config` writes its messages to the configured destination.

- **BigQuery** needs the `bigquery` service (Docker), and the table must exist. Without a schema option
  each row has a `data` column (STRING, BYTES or JSON); `write_metadata` adds `subscription_name`,
  `message_id`, `publish_time` and `attributes` (a JSON string). `use_table_schema` maps the message's
  JSON fields to columns, and `use_topic_schema` takes them from the topic's schema.
  `drop_unknown_fields` leaves out top-level fields the table lacks; without it, such a message stays in
  the subscription and `bigquery_config.state` turns `SCHEMA_MISMATCH`.
- **Cloud Storage** writes to a bucket in gcp-local's Cloud Storage, one object per `max_duration`
  (5 minutes by default), `max_bytes` or `max_messages`, whichever comes first; an open batch is
  written when gcp-local stops. Objects are named `<filename_prefix><datetime>_<random><filename_suffix>`,
  with `filename_datetime_format` (default `YYYY-MM-DDThh:mm:ss+00:00`). Text files hold one message per
  line. Avro files hold Pub/Sub message records or, with `use_topic_schema`, records from the topic's
  Avro or Protocol Buffers schema. `write_metadata` adds the subscription, message ID, publish time
  and attributes to the output record. For protobuf, nested messages become records, repeated fields
  become arrays, maps use string keys, and unsigned 64-bit integers use decimal strings.
- **Bigtable** needs the `bigtable` service (Docker) and an existing table with a `data` column
  family. Each row uses the message ID as its key. The payload uses an empty qualifier in `data`,
  and cells use the publish timestamp at Bigtable's millisecond precision. Enable `write_metadata`
  to add the subscription name, message ID, publish time and attributes under `pubsub_metadata`.
  A named app profile must use single-cluster routing.
- With IAM enforcement on, an explicit BigQuery or Cloud Storage `service_account_email` needs
  `bigquery.tables.updateData` on the table or `storage.objects.create` on the bucket. A denied write
  leaves messages queued and reports `PERMISSION_DENIED` until delivery succeeds.
- A message is acknowledged once it's written. If the table or bucket is missing, or the table can't
  take it, it stays in the subscription and is retried with the retry policy's backoff, and the
  config's `state` says why (`NOT_FOUND`, `SCHEMA_MISMATCH`) until a write works again. If gcp-local is
  killed mid-batch, that batch is delivered again, so an object can hold duplicates.
- Pull, streaming pull and push on an export subscription are refused with `FAILED_PRECONDITION`.

[`examples/gcp/terraform/pubsub-export`](examples/gcp/terraform/pubsub-export) configures BigQuery
and Cloud Storage subscriptions. [`examples/gcp/terraform/pubsub`](examples/gcp/terraform/pubsub)
includes a Bigtable subscription, authenticated push, expiration and topic policies. The emulator
stores Bigtable's custom service account setting. Change data capture, custom Bigtable column family
mappings and location-restriction states are outside the implemented export behavior.

Guesses, not checked against Google: the refusal code for pulling an export subscription, the
`attributes` column being a JSON string, the default datetime format, the
`ErrorInfo` reason (`EXACTLY_ONCE_ACKID_FAILURE`), the wording of schema errors after the prefix above,
the 7-day cap on a snapshot's expire time, and that a topic whose schema was deleted isn't validated.
[BRIEF.md](BRIEF.md) has the rest.

## Functions

Deploying a second-generation function builds its Cloud Storage source with Google's buildpacks in
Docker. The runtime applies `available_memory` and `available_cpu` to each container. gcp-local
keeps the configured minimum instances warm, starts more up to the maximum, and limits concurrent
requests per instance. Requests that time out waiting for capacity receive HTTP 429.

Use `http://localhost:9003/PROJECT/REGION/FUNCTION` to invoke a function. The local Functions and
Run ports also route the Host header `FUNCTION-HASH-REGION.a.run.app` to the function, with the full
request path. `FUNCTION` is the lowercased Cloud Run service name with underscores replaced by
hyphens. `HASH` is the first ten hex digits of the project ID's SHA-256 digest. Clients connect to
a local port when using this host.

Internal ingress accepts calls from gcp-local's delivery services. Managed containers can call
`GCP_LOCAL_FUNCTIONS_INTERNAL_URL/PROJECT/REGION/FUNCTION`.
`ALLOW_INTERNAL_AND_GCLB` also accepts the local load balancer. With IAM enforcement enabled,
a caller needs a signed local ID token and `run.routes.invoke` for a second-generation function.
An `allUsers` binding with that permission allows public invocation.

Functions with an event trigger create a managed Eventarc trigger. Pub/Sub messages, Cloud Storage
object changes, Firestore document changes and Datastore entity changes arrive as CloudEvents.
Firestore document and Datastore entity filters support `match-path-pattern`. Eventarc applies
the function's retry policy. With IAM enforcement enabled, its delivery identity needs
`run.routes.invoke` on the function's backing service.

gcp-local stores custom build worker pool and VPC connector settings. Builds from source
repositories are unsupported. The [Terraform example](examples/gcp/terraform/functions) includes
HTTP, Pub/Sub, Cloud Storage and filtered Firestore functions.

## Cloud Run services

Deploying a service pulls its images into Docker or uses images already present locally. Changing
its template creates a revision. Each instance runs the ingress container and its sidecars in a
shared network namespace. The containers can reach one another over `localhost`. Startup runs in
`depends_on` order and waits for configured HTTP, TCP, or gRPC startup probes before routing requests.
A failed startup probe fails the deploy. Repeated liveness probe failures replace the instance.

Each service has two URLs in `urls`:

- `http://localhost:9006/PROJECT/REGION/SERVICE/…` strips the service prefix before proxying.
- `http://SERVICE.REGION.PROJECT.localhost:9006/…` sends the entire path to the container.

Cloud Run distributes untagged requests by the configured revision percentages. A tag reaches its
revision even at 0%. Use `TAG---SERVICE` in either URL form. A domain mapping serves requests whose
`Host` is the mapped domain or `DOMAIN.localhost`. The v1 API returns the DNS records in the mapping's
status. Domain verification and certificate provisioning are outside the emulator.

Set revision concurrency, minimum instances, and maximum instances in `template`. Minimum instances
start during deployment. Spare instances stop after 15 minutes idle. At capacity, requests queue for
at least 10 seconds or 3.5 times the average startup time, whichever is longer. A saturated revision
returns 429 when its queue times out. A request that times out waiting for an instance to start can
return 500.

Volume support includes per-instance in-memory `emptyDir` with an optional size limit, Secret
Manager files with version paths and modes, and Cloud SQL sockets. Cloud Storage mounts expose the
bucket's local generation files and respect read-only mode. Writes go straight to the emulator's files
and bypass Storage API metadata and notifications. gcp-local stores the NFS configuration and fails
the deploy with a mount error. VPC access and Direct VPC egress are stored without a network data plane.

When IAM enforcement is enabled, a local identity token must have the service URL or a configured
custom audience and identify a principal with `run.routes.invoke`. Public `allUsers` bindings and
`invoker_iam_disabled` allow unauthenticated calls. Internal ingress accepts requests from the local
delivery services. Managed containers can use `GCP_LOCAL_RUN_INTERNAL_URL/PROJECT/REGION/SERVICE/…`
as their internal address. The internal-and-load-balancing setting also accepts gcp-local's load
balancers.

With the gcloud endpoints set by `eval "$(stackyard gcp env)"`, run
`gcloud run deploy SERVICE --source . --region REGION` from a directory containing a Dockerfile.
gcloud uploads the source to local Cloud Storage, submits the build, and polls its Cloud Build
operation. The emulator builds with Docker and pushes the image to local Artifact Registry.
The v2 service API also accepts `buildConfig.sourceLocation` for a staged ZIP or tar.gz containing
a Dockerfile. Buildpack builds depend on the local Docker buildpack runtime and builder image.

The [Terraform example](examples/gcp/terraform/run) creates a service and a domain mapping. After
the initial apply, run `stackyard gcp terraform apply -var=revision=web-next -var=previous_revision=web-initial`
to deploy a second revision and split traffic evenly. Pass the same variables to the next plan.

## Firestore

Firestore is Google's own emulator, run in Docker, so documents, queries, transactions and real-time
listeners behave as they do in Firestore. It starts with the first request for data; that first
start pulls a 1.5 GB image. gcp-local adds what the emulator lacks:

- Data that lasts. Each database is saved under `~/.gcp-local/projects/PROJECT/firestore` a few
  seconds after a write and when gcp-local stops, and loaded when the emulator starts. If
  gcp-local is killed, the last few seconds of writes are lost.
- The Firestore Admin API manages default and named databases, composite indexes, and field
  settings. A newly created index becomes `READY` after one second on the service clock.
  `RunQuery` and `RunAggregationQuery` return `FAILED_PRECONDITION` with a creation link
  when the required index is missing or still building. Single-field index overrides apply to
  queries. Set `"firestore": {"require_indexes": false}` in `config.json` to opt out of these
  checks on both Firestore and Datastore. They are enabled by default. [Firestore index types](https://firebase.google.com/docs/firestore/query-data/index-overview)
- Daily and weekly backup schedules run on the service clock at midnight UTC, with weekly schedules
  running on the selected weekday. Backups expire after their configured retention period. Restore
  creates a database with the backup's documents and index settings. Reapply TTL policies and
  security rules to the restored database as needed. [Firestore backups](https://docs.cloud.google.com/firestore/native/docs/backups)
- `ExportDocuments` and `ImportDocuments` run as long-running operations against local
  `gs://bucket/prefix` paths and accept collection IDs. Imports accept the prefix or its
  `.overall_export_metadata` object. Exports use the pinned emulator's file format. Use them for
  transfers between local databases. Importing an export made by Google Cloud is tested with one
  Datastore-mode export (50 entities, from Google's public BigQuery sample), imported into another
  project. Whether Google Cloud accepts an export from gcp-local has not been verified.
- Point-in-time recovery and CMEK settings round-trip through the Admin API. Local data uses the
  emulator's current state and storage.
- TTL policies delete. A field with a TTL policy (`google_firestore_field` with `ttl_config`) marks
  its documents for deletion once the field's timestamp has passed. gcp-local sweeps every minute
  (Google takes up to 24 hours) and deletes them through the emulator, so delete triggers fire.
  Subcollections of a deleted document stay, as in Google Cloud.
- Triggers for functions and Eventarc, as in Google Cloud. See below.

Server client libraries, gcloud and Terraform get admin access. A request with a Firebase ID token
(from the Firebase Auth emulator, say), or with none, is checked against security rules once you load
them with `PUT http://localhost:9007/emulator/v1/projects/PROJECT/databases/DATABASE:securityRules`
and the body `{"rules": {"files": [{"name": "firestore.rules", "content": "…"}]}}`. The
project-level endpoint also works for `(default)`. The `firebaserules` API on the gateway accepts
rulesets and `cloud.firestore` releases, with `cloud.firestore/DATABASE` for a named database.
gcp-local persists accepted rules and reloads them when the emulator starts.

### Triggers

A document change runs functions and Eventarc triggers. Every write is seen, whoever makes it (client
libraries, REST, Terraform's `google_firestore_document`, a function), because the events come from
the emulator.

- **Functions**: `google_cloudfunctions2_function` with an `event_trigger` of type
  `google.cloud.firestore.document.v1.created`, `updated`, `deleted` or `written` (or the same with
  `.withAuthContext`). The filters are `database` and `document`, both required, and `namespace`.
  `document` is an exact path, or a pattern with `operator = "match-path-pattern"`: `users/{userId}`,
  `users/*/posts/**` or `users/{path=**}`. `retry_policy = "RETRY_POLICY_RETRY"` retries a failed
  event.
- **Eventarc**: `google_eventarc_trigger` with `matching_criteria` for `type`, `database`, `namespace`
  and `document` (operator `match-path-pattern`), delivering to a Cloud Run service or an HTTP
  endpoint. A failed event is retried unless `retry_policy.max_attempts` is 1.
- The event is a CloudEvent whose data is a protobuf `google.events.cloud.firestore.v1.DocumentEventData`
  (`value`, `oldValue`, `updateMask`), with `content-type: application/protobuf` and `ce-*` headers
  such as `ce-document`, `ce-subject`, `ce-database`, `ce-namespace` and `ce-project`.
- Retries wait 10 seconds, then longer each time up to 10 minutes, for up to 24 hours. They're kept in
  memory, so a restart of gcp-local drops events still waiting.

`.withAuthContext` events include `authtype` and, when known, `authid` from the write.
gcp-local recognizes its service account credentials and unsigned Firebase Auth emulator ID tokens
for the event's project. Events without a matching credential use `authtype=unknown`. Firestore
registers triggers for each database by name. A trigger removed from a running emulator stays
registered there until it restarts, and gcp-local drops its events. MongoDB compatibility is out
of scope.

## Spanner

Spanner is Google's own emulator, run in Docker, so queries, mutations, transactions and the
database admin API (DDL included) behave as the emulator does. It starts with the first request; that
first start pulls a 250 MB image. Clients reach it through the one port, gRPC and REST:
`export SPANNER_EMULATOR_HOST=localhost:9019` for the client libraries, `spanner_custom_endpoint` for
Terraform (`stackyard gcp terraform` sets it). gcp-local adds what the emulator lacks:

- Instances, databases, their DDL and their rows, all of which last. The emulator keeps everything
  in memory, so gcp-local records instances and databases after each admin call and creates them
  again when the emulator starts. Rows are saved to the project's state a few seconds after a write
  and when gcp-local stops, then loaded back once the databases exist again, in both SQL dialects.
  If gcp-local is killed instead of stopped, the last few seconds of writes are lost. Saving 10,000
  rows took about 0.1 s and loading them 0.4 s (5 columns, 1.5 MB). Snapshots include the rows.
- Common regional and multi-region instance configs, plus stored custom configs. Instance
  updates and moves preserve the selected config while the emulator uses a single local
  placement. Instance lists support `name:`, `labels.KEY:` and `state:` filters.
- IAM policies on instances, databases and backups over gRPC and REST. Resource-level grants
  count when [IAM is enforced](#enforcing-iam).
- Backups capture the database DDL and rows. You can copy a backup, change its expiration, and
  restore it to a new database. Backup schedules run in UTC and expired backups are removed
  according to the local service clock.

[BRIEF.md](BRIEF.md) lists the remaining emulator limits.

## Bigtable

Bigtable is Google's own emulator, run in Docker, so reads, writes, filters and mutations behave as
the emulator does. It starts with the first data or table call; that first start pulls a 1.5 GB
image (the one Firestore uses). The emulator has no instance administration, so gcp-local serves
the Instance Admin API itself:

- Instances, clusters (with autoscaling settings), app profiles and instance IAM policies, for
  Terraform and the client libraries. They're stored and returned, and checked when
  [IAM is enforced](#enforcing-iam). A cluster doesn't copy rows, an app profile doesn't route.
- Tables and rows last. gcp-local records each table's column families, garbage-collection rules
  and deletion protection, and creates the tables again when the emulator starts. Rows, every cell
  with its timestamp, are saved a few seconds after a write and when gcp-local stops, and loaded back
  once the tables exist. A kill instead of a stop loses the last few seconds of writes. Saving or
  loading 10,000 rows took under 0.1 s. Snapshots include the rows.
- Tables need an instance, as in Bigtable: create it with Terraform or `InstanceAdminClient` first.

- Backups and snapshots capture schema and cells with their timestamps. Restore creates a
  new table. Automated backup policies and expiration use the local service clock.
- Authorized views restrict rows by prefix and cells by family and qualifier. Requests for
  rows or mutations outside the subset return `PERMISSION_DENIED`. Table, authorized-view
  and backup IAM policies count when [IAM is enforced](#enforcing-iam).
- Change streams expose one partition per table and retain writes received by the proxy for the
  configured duration. Logical-view SQL, materialized-view SQL, schema bundles and row key
  schemas are stored definitions. The emulator does not execute Bigtable SQL or materialize views.

Point clients at it with `BIGTABLE_EMULATOR_HOST=localhost:9020`. `stackyard gcp terraform` sets it for
Terraform, since the provider reaches instances and tables over gRPC.

## Realtime Database

The Realtime Database is Firebase's own emulator, run in Docker, so reads, writes, queries, listeners
and security rules behave as the emulator does. The emulator is a jar that Google publishes for the
Firebase CLI. The first request downloads it (34 MB) into `~/.gcp-local/cache`, checks its SHA-256,
and runs it in the image Firestore uses, so that first start needs network access and pulls the image.
Later starts use the saved jar.

Point the Firebase Admin SDK at it with `FIREBASE_DATABASE_EMULATOR_HOST=localhost:9028`
(`stackyard gcp env` sets it). The JavaScript SDK takes `connectDatabaseEmulator(db, "localhost", 9028)`.
REST works on the same port: `curl 'localhost:9028/messages.json?ns=my-project'`, and a request with
`Accept: text/event-stream` streams changes. The WebSocket the SDKs use is `/.ws`.

- A database is named by the `ns` query parameter or the first label of the host
  (`my-project.localhost`, `my-project.firebaseio.com`). A request that names none uses the default
  project's database.
- Each database is saved as one JSON file, `~/.gcp-local/projects/PROJECT/database/NAME.json`, a few
  seconds after a write and when gcp-local stops, and loaded back when the emulator starts. A database
  belongs to the project whose instance it is, else the project it's named for, else the default project.
  If gcp-local is killed, the last few seconds of writes are lost. Priorities (`.priority`) aren't saved.
  While a WebSocket is open the database is saved every few seconds, since writes over it
  can't be told from reads.
- `stackyard gcp firebase deploy --only database` applies the rules to the emulator, and gcp-local gives
  them again whenever the emulator starts. The rules are checked as the emulator checks them: a
  request with no auth, or a client SDK's, follows them. The console, and any request with
  `Authorization: Bearer owner` (what the Admin SDK sends to an emulator), skips them.
- IAM isn't enforced on this port, as in Firebase. Cloud Functions triggers for database events
  aren't supported.
- The console browses and edits the data, and imports and downloads JSON; see [the console](#the-console).

## Firebase Authentication

Firebase Authentication is the Firebase CLI's own emulator, run in Docker, so sign-up, sign-in, ID tokens,
custom claims and the Admin SDKs' account calls behave as the emulator does. The emulator is part of
firebase-tools, not a separate download, so the first request installs firebase-tools 15.38.1 into
`~/.gcp-local/cache` with `npm ci`, from a lockfile built into gcp-local: every package is checked against
its integrity hash, and install scripts are skipped. That runs in the `node:22.23.5-slim` image, which is
native on arm64. The first start needs network access and takes about a minute. Later starts take a few
seconds, or longer the first time after a while on a Docker runtime in a VM, which reads the install from
your disk.

Point the Admin SDKs at it with `FIREBASE_AUTH_EMULATOR_HOST=localhost:9029` (`stackyard gcp env` sets it). The
JavaScript SDK takes `connectAuthEmulator(auth, "http://localhost:9029")`. The emulator's own REST
endpoints (`/emulator/v1/projects/PROJECT/accounts` and the rest) work on the same port.

- A request that names a project (`/identitytoolkit.googleapis.com/v1/projects/PROJECT/…`, what the Admin
  SDKs send) acts on that project. One that names none, what the client SDKs send, uses the default
  project, as it would with the emulator's `--project`.
- Each project's accounts and emulator config are saved in `~/.gcp-local/projects/PROJECT/auth/` a few
  seconds after a write and when gcp-local stops, and loaded back when the emulator starts. The files are
  the ones `firebase emulators:export` writes for Auth (`accounts.json`, `config.json`). Accounts in
  tenants aren't saved.
- ID tokens are the emulator's unsigned ones, which gcp-local's services accept as Firebase identities.
- Blocking functions (`beforeUserCreated`, `beforeUserSignedIn`) don't run: the emulator finds them through
  the Firebase CLI's functions emulator, which gcp-local doesn't run.
- IAM isn't enforced on this port, as in Firebase.

## Datastore

Datastore is Google's Firestore emulator in Datastore mode, run in Docker, so entities, queries and
transactions behave as the emulator does. It starts with the first request. Use
`DATASTORE_EMULATOR_HOST=localhost:9021` with Google's client libraries; REST works on the same port.
The default and named databases are saved separately under
`~/.gcp-local/projects/PROJECT/datastore` a few seconds after a write and when gcp-local stops.
If gcp-local is killed, the last few seconds of writes are lost.

- The Datastore Admin API manages composite indexes and exports or imports entities to local
  Cloud Storage. Entity filters select kinds and namespaces. The project-level Admin methods
  address the default database.
- The Firestore Admin API manages named `DATASTORE_MODE` databases, their indexes, backups,
  schedules, and managed exports and imports. Query and aggregation checks use ready composite
  indexes from the relevant Admin API. [Datastore indexes](https://docs.cloud.google.com/datastore/docs/concepts/indexes)
- Functions and Eventarc accept `google.cloud.datastore.entity.v1.created`, `updated`, `deleted`,
  and `written` with a `database` filter. Add an optional `namespace` or `entity` filter
  such as `Order/{id}` with `match-path-pattern`. Events for successful commits carry protobuf
  `EntityEventData` with the old and new values and the changed property names, when applicable.
  [Datastore entity triggers](https://docs.cloud.google.com/datastore/docs/extend-with-functions-2nd-gen)

## BigQuery

BigQuery is [bigquery-emulator](https://github.com/goccy/bigquery-emulator), run in Docker: datasets,
tables, views, streaming inserts, queries (GoogleSQL) and jobs behave as it does. Each project gets
its own emulator, started by the project's first request; the first start pulls a 460 MB image. Data
lasts: each project's tables and rows are kept under `~/.gcp-local/projects/PROJECT/bigquery`.
gcp-local adds what the emulator lacks:

- A dataset's access list, creation and modification times, and etag, which Terraform reads. A new
  dataset gets BigQuery's default access list (owners, writers and readers of the project).
- Table and routine IAM policies, checked when [IAM is enforced](#enforcing-iam). Dataset IAM
  uses the dataset's access list for storing and returning bindings.
- Cross-project GoogleSQL reads and joins. gcp-local snapshots each referenced remote table in
  its owning project and includes the snapshot in the query. Existing project databases stay
  in place. Expanded cross-project queries have a 1 MB SQL limit.
- SQL routines and row access policy management. In direct GoogleSQL reads, the predicates
  from policies that grant the caller access are OR'd together. A table with policies requires a
  matching grant even for a project owner. With IAM enforcement off, the local caller is
  `user:gcp-local@localhost`. Use the REST API to manage row access policies.
- BigQuery Storage Read and Write over gRPC on the BigQuery port. Read sessions take a
  snapshot, accept a top-level field projection and row restriction, and stream Arrow or
  Avro with offsets and stream splitting. Proto rows can be appended to default, committed,
  pending or buffered streams. Read sessions and uncommitted stream state live in memory.
- Data Transfer, Reservation and Connection over REST and gRPC. Transfer configs and runs,
  reservations, capacity commitments, assignments, and Cloud SQL, Cloud Resource, and Spark
  connections persist. Cloud SQL credentials are encrypted at rest. Reservation resources
  have no effect on query capacity or pricing. Connections store configuration without
  opening external connections.
- Scheduled queries run on the service clock, using UTC. The schedule supports intervals
  such as `every 5 minutes`, weekday and monthly schedules, and daily time windows.
  `WRITE_APPEND` adds rows. `WRITE_TRUNCATE` replaces the rows of an existing table with a
  compatible schema. Other data sources store their configurations and record a failed run
  when due. Transfer notification settings are stored.
- Load jobs from gcp-local's Cloud Storage (`gs://bucket/file.csv`), and from a file the client
  uploads.
- `projects.getServiceAccount`, for `google_bigquery_default_service_account`.

Point the client at it:

```sh
export BIGQUERY_EMULATOR_HOST=http://localhost:9022   # Python and Node.js; include http://
```

```python
from google.auth.credentials import AnonymousCredentials
from google.cloud import bigquery
bq = bigquery.Client(project="my-project", credentials=AnonymousCredentials())
```

```js
import { BigQuery } from "@google-cloud/bigquery";
import { OAuth2Client } from "google-auth-library";
// Any token: the Node.js client fails to upload a local file without one.
const authClient = new OAuth2Client();
authClient.setCredentials({ access_token: "local", expiry_date: Date.now() + 3600e3 });
const bq = new BigQuery({ projectId: "my-project", authClient });
```

```go
bq, err := bigquery.NewClient(ctx, "my-project",
	option.WithEndpoint("http://localhost:9022/bigquery/v2/"),
	option.WithoutAuthentication())
```

To use the Storage Read API from Go, enable it on the REST client above with a separate gRPC
endpoint, using the same BigQuery port:

```go
err = bq.EnableStorageReadClient(ctx,
    option.WithEndpoint("localhost:9022"),
    option.WithoutAuthentication(),
    option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())))
```

In Python, pass a Storage client with an insecure local channel to `to_dataframe`:

```python
import grpc
from google.cloud import bigquery_storage_v1
from google.cloud.bigquery_storage_v1.services.big_query_read.transports import BigQueryReadGrpcTransport

with grpc.insecure_channel("localhost:9022") as channel:
    transport = BigQueryReadGrpcTransport(channel=channel)
    reader = bigquery_storage_v1.BigQueryReadClient(transport=transport)
    table = bq.get_table("my-project.analytics.orders")
    frame = bq.list_rows(table).to_dataframe(bqstorage_client=reader)
```

`stackyard gcp terraform` sets the BigQuery, Data Transfer, Reservation and Connection custom
endpoints. The [BigQuery example](examples/gcp/terraform/bigquery) creates resources in all
four APIs.

The GoogleSQL rewrite handles direct table references in `FROM` and `JOIN`, including nested
queries. It cannot resolve tables hidden behind views, routines, wildcard tables or dynamic SQL,
or rewrite cross-project write targets. Row access policies are applied on direct GoogleSQL
reads and Storage Read. Policy predicates and Storage Read restrictions support scalar
expressions. Writes to each emulator run one at a time.

## Cloud Tasks

Each HTTP task is sent to its URL when it's due, from your machine, so it can reach a Cloud Run
service or function in gcp-local, or any app you run locally. Queues apply their rate limits,
concurrency and retry policy as Cloud Tasks does: a task that doesn't get a 2xx answer is retried
with backoff, and dropped once it's out of attempts. Requests carry Cloud Tasks' headers
(`X-CloudTasks-TaskName`, `X-CloudTasks-TaskRetryCount` and the rest). A task with an OIDC token gets
a token with Google's claims, signed with a key gcp-local keeps (`oidc.key` in the state directory).
Its public key is a JWKS at `http://localhost:9000/oauth2/v3/certs` on the gateway port, the path
Google's libraries read from `www.googleapis.com`; point your verifier's certs URL or HTTP client at
it. Google's Go `idtoken` validator has no certs-URL option, so give it an HTTP client that sends
`www.googleapis.com` to the gateway. A queue's
URI override can send every task to a local URL, so a task created for a `*.run.app` URL reaches
your local service. Waiting tasks survive a restart.

Point the client at `localhost:9009`, over gRPC without TLS (Go:
`option.WithEndpoint("localhost:9009")`, `option.WithoutAuthentication()` and insecure transport
credentials) or REST at `http://localhost:9009/v2/`. App Engine tasks aren't emulated.

Also built: `BatchCreateTasks` and `BatchDeleteTasks` (each request is tried on its own, and the
operation's metadata lists the ones that failed); a deleted queue's name stays taken for seven days,
as in Cloud Tasks; a queue with `stackdriver_logging_config.sampling_ratio` writes its attempts to
Cloud Logging (`cloudtasks.googleapis.com/task_operations_log`); and `UpdateCmekConfig` checks that
its Cloud KMS key exists and can encrypt. The CMEK key is stored and checked, but stored tasks aren't
encrypted with it.

## Cloud Scheduler

Jobs run on their schedule in their time zone, while gcp-local runs. Schedules are unix-cron, or
the App Engine cron.yaml syntax: `every 5 minutes`, `every 1 hours from 08:00 to 16:00`,
`every 2 hours synchronized`, `every day 02:00`, `every monday,friday 09:00`,
`2nd,third wednesday of month 09:00`, `1st mon,wed of sep,oct,nov 17:00` and `1,8,15,22 of month 09:00`
(intervals count from the start of the day, or from their `from` time). A Pub/Sub job
publishes to the topic in gcp-local; an HTTP job calls its URL from your machine, with Cloud
Scheduler's headers and, if it has one, an OIDC token signed with gcp-local's key (see Cloud Tasks
for where to read its public key).
Failed attempts are retried as the job's retry policy says, never past its next run. Runs missed
while gcp-local was stopped are skipped, as Google skips them. To run a job now, use `RunJob`
(`POST http://localhost:9010/v1/projects/P/locations/L/jobs/J:run`).

## Cloud Run jobs

Running a job (`gcloud run jobs execute`, or `POST .../jobs/JOB:run` on port 9006) starts an
execution: each task runs the job's image in Docker until it exits, with `CLOUD_RUN_TASK_INDEX`,
`CLOUD_RUN_TASK_COUNT` and the rest of Cloud Run's variables, the job's environment and secrets.
Tasks run with the job's parallelism; a task that exits non-zero or outlives its timeout is retried
up to `max_retries` times. The operation `RunJob` returns finishes when the execution does, so
`--wait` works. Cancelling an execution stops its running containers. Each task's output is in the
console. An execution gcp-local stops in the middle of is marked failed.

Each task attempt can run sidecars in the same network namespace as the task container. Use
`depends_on` to order startup. Tasks and sidecars can share in-memory, Cloud Storage, Secret
Manager and Cloud SQL volumes. Each attempt gets a fresh in-memory volume. Cloud Storage mounts
expose the emulator's generation files and honor read-only mode.

Set `start_execution_token` to start a named execution when creating or updating a job.
`run_execution_token` keeps the job operation open until the execution finishes. Tokens serve as
execution name suffixes. Updating a job with the same token does not start another execution.
The [Terraform example](examples/gcp/terraform/runjob) runs tasks with a sidecar and shared memory volume.
GPU jobs are unsupported.

## Cloud Run worker pools

Worker pools run background containers without an HTTP endpoint. Set `scaling.manual_instance_count`
to the number of instances to keep running, or zero to stop them. A template change creates a
revision. Instance splits divide the fixed count across revisions and default to the latest revision.
gcp-local reconciles the count on its service tick, replacing exited instances and restoring the pool
after a restart. Worker pools use the Cloud Run Admin API on port 9006.
The [Terraform example](examples/gcp/terraform/workerpool) keeps two workers running.

## Eventarc

Eventarc routes Pub/Sub messages, Cloud Storage object events, [Firestore document changes](#triggers),
Admin Activity audit logs, and events published to channels. Targets can be Cloud Run services,
HTTP endpoints, Workflows, GKE services, or Cloud Functions. Workflows receive the CloudEvent as
their execution argument. GKE delivery uses the cluster's Kubernetes service proxy. HTTP endpoint
network attachments are stored, and the emulator sends requests directly to the configured URL.

- Direct Pub/Sub triggers filter on event type and use `transport.pubsub.topic` to select the topic.
  Eventarc creates a topic if the field is omitted. Pub/Sub retries failed push deliveries with
  backoff, subject to the trigger's retry policy.
- Administrative mutations in the local IAM method map generate `cloudaudit.googleapis.com/activity`
  entries over REST and unary gRPC. Audit triggers filter on `serviceName`, `methodName`, and
  optionally `resourceName`, which supports `match-path-pattern`.
- Create a channel and optionally use its activation token to create a channel connection. Send
  CloudEvents through the Eventarc Publishing API's `publishEvents` or
  `publishChannelConnectionEvents` methods on the Eventarc port. The publishing API reports delivery
  failures to its caller. Audit log delivery is attempted when the log is written.
- The console shows delivery counts since startup and the latest response. The
  [Terraform example](examples/gcp/terraform/eventarc) includes a channel and an audit trigger that
  starts a workflow.

Cloud Storage triggers can limit delivery to object names that match a `name` Eventarc path
pattern, such as `incoming/**/*.json`. Object ACL changes publish `OBJECT_METADATA_UPDATE`
and reach matching `google.cloud.storage.object.v1.metadataUpdated` triggers.

## Workflows

Deploy a workflow, start an execution, read its result. One port serves the Workflows API and the
Workflow Executions API, over gRPC and REST. Use Google's `cloud.google.com/go/workflows` clients
with `ep.GRPC("workflows")` or `ep.REST("workflows")` from `pkg/gcp/client`, or Terraform:
`workflows_custom_endpoint` is set for you by `stackyard gcp terraform`, and
[`examples/gcp/terraform/workflows`](examples/gcp/terraform/workflows) deploys a workflow that archives an
order over HTTP and publishes it to Pub/Sub. `eval "$(stackyard gcp env)"` sets gcloud's endpoints for
both APIs, and `gcloud workflows deploy`, `run`, `executions list` and `executions describe` work
(gcloud 594).

- **Deploy.** YAML or JSON, checked when you deploy: syntax, step names, `next` targets and function
  names. A bad source fails the operation with `INVALID_ARGUMENT` and says what's wrong. Each change
  to a workflow except its labels makes a new revision (`000002-abc`). `listRevisions` and
  `getWorkflow` with a `revisionId` work.
- **Executions** run in the background, on gcp-local's clock. `getExecution` shows `state`,
  `result`, `error` (payload, context and stack trace), `status.currentSteps`, `workflowRevisionId`
  and `duration`. `cancelExecution` stops one. An execution that was running when gcp-local stopped
  comes back `FAILED`. Workflow and execution lists accept `filter` expressions for state,
  timestamps and labels with `NOT`, `AND` and `OR`. Executions are listed newest first.
- **The language**: `assign`, `call` (`args`, `result`), `switch`, `next`, `return`, `raise`, `try`
  with `except` and `retry` (`${http.default_retry}`, `${http.default_retry_non_idempotent}`, your own
  predicate subworkflow, backoff), `for` (`in`, `range`, `index`, `break`, `continue`), `parallel`
  (`branches` or `for`, `shared`, `concurrency_limit`), subworkflows with `params` and defaults, and
  nested `steps`. Expressions `${...}` take arithmetic, comparisons, `and`, `or`, `not`, `in`,
  `default()`, list and map literals, and indexing.
- **The standard library**: `sys.log`, `sys.sleep`, `sys.now`, `sys.get_env` (the `GOOGLE_CLOUD_*`
  variables and the workflow's `userEnvVars`), `http.get`, `post`, `put`, `patch`, `delete` and
  `request` (real HTTP; `auth` is accepted and ignored), `json.*`, `text.*`, `map.*`, `list.*`,
  `base64.*`, `time.format`, `time.parse`, `math.abs`, `floor`, `max` and `min`, `uuid.generate`,
  `len`, `keys`, `int`, `double`, `string`, `bool` and `get_type`, `sys.sleep_until`,
  `hash.compute_checksum` and `compute_hmac`, `retry.always`, `never` and `default_backoff`, and
  `experimental.executions.run` and `map` (`map` runs its arguments one after another).
  `http.default_retry` backs off by 1.25 each time, as Google documents.
- **Callbacks.** `events.create_callback_endpoint` (`http_callback_method`, POST by default) returns a
  `url` on the Workflows port. `events.await_callback` waits for a request to it, up to `timeout`
  seconds (12 hours by default, on gcp-local's clock; then `TimeoutError`), and returns `http_request`
  (`body`, `headers`, `method`, `query`, `url`), `received_time` and `type`. A JSON or text body is
  decoded. A request that arrives before the workflow waits is kept for the next wait. The execution is
  `ACTIVE` while it waits. With IAM enforcement enabled, callers need a bearer token with
  `workflows.callbacks.send` on the workflow. In permissive mode any caller can send a callback.
  The Executions REST API lists an execution's
  callbacks (`GET .../executions/E/callbacks`); the Go gRPC client has no method for it, so use
  `google.golang.org/api/workflowexecutions/v1`.
- **Execution history.** `GET .../executions/E/stepEntries` and `.../stepEntries/ID`: entries for
  named steps and generated entries such as `check.condition1`, with navigation to parents,
  children and adjacent entries. Basic history is the default. Detailed history includes in-scope
  variables and iteration progress. Set `executionHistoryLevel` on the workflow or override it
  when creating an execution over REST. History is kept after completion and across restarts.
- **Parallel failures** raise `ParallelNestedError`, with each failed branch's error in `errors`, in
  branch order.
- **Connectors** to gcp-local's own services: `googleapis.pubsub.v1...` (publish, topics,
  subscriptions, pull, acknowledge), `googleapis.secretmanager.v1...` (secrets, `addVersion`,
  `versions.access`), `googleapis.storage.v1...` (buckets, and `objects.insert`, `get`, `list` and
  `delete`), `googleapis.firestore.v1...documents` (get, list, `createDocument`, `patch`, `delete`,
  `commit`, `batchGet`, `runQuery`), `googleapis.cloudtasks.v2...` (queues, tasks) and the Executions
  API (`create`, `get`, `list`, `cancel`, `run`). Any other connector raises a `NotImplementedError`.
- **Logs.** `sys.log` writes to Cloud Logging as `workflows.googleapis.com/executions`. With
  `callLogLevel` set to `LOG_ALL_CALLS` or `LOG_ERRORS_ONLY`, calls go to
  `workflows.googleapis.com/executions_system`.

Not emulated: keyword arguments in expressions, customer-managed encryption keys (accepted, not
used), custom list ordering, callbacks
across a restart (a running execution comes back `FAILED` anyway), and quotas. Guesses, not checked
against Google: the shape of `ParallelNestedError`, the argument names of `experimental.executions.*`,
and what `hash.compute_hmac` and `retry.default_backoff` return.

## Cloud Logging

Entries written with Google's logging libraries or `entries:write` are read back with the Logging
query language through `ListLogEntries` or the console. `TailLogEntries` streams new entries.
Projects, folders, organizations and billing accounts have their own logs, buckets, views, sinks,
exclusions and settings.

Cloud Run services, functions and job tasks log what they print. Each line goes to
`run.googleapis.com/stdout` or `stderr`. A JSON line becomes a structured entry with fields such as
`severity`, `message`, `logging.googleapis.com/labels` and `logging.googleapis.com/trace`. Each
request also gets an entry in `run.googleapis.com/requests`.

- Folder and organization sinks with `includeChildren` route logs from descendant projects. A
  matching intercepting sink forwards to its destination project and suppresses descendant sinks
  while preserving the originating resource's `_Required` sink. The REST API exposes
  `interceptChildren`. Logging snapshots inherited default bucket location and default sink
  configuration when it first provisions a resource's built-in buckets and sinks.
  [Aggregated sinks](https://docs.cloud.google.com/logging/docs/export/aggregated_sinks_overview)
- Sinks can deliver across projects to log buckets, Pub/Sub topics, Cloud Storage buckets and
  BigQuery datasets. With IAM enforcement enabled, grant the sink's `writerIdentity` write access
  on the destination. Denied deliveries write a `logging.googleapis.com/sink_error` entry.
- `CopyLogEntries` returns an operation with the number of matched entries copied. It uses the same
  newline-delimited JSON files as Cloud Storage sinks, grouped by log ID and UTC hour under
  `LOG_ID/YYYY/MM/DD/HH:00:00_HH:59:59_S0.json`. A deleted log bucket reserves its name in
  `DELETE_REQUESTED` for seven days on the service clock and can be undeleted during that window. Sinks continue to deliver during the window.
  Remove the link before deleting a linked bucket. [Log bucket lifecycle](https://docs.cloud.google.com/logging/docs/buckets#delete_bucket)
- Bucket CMEK (`cmekSettings.kmsKeyName`) and Logging CMEK settings validate that the named Cloud KMS key is usable. A disabled
  bucket key blocks new deliveries to that bucket. Log entries remain plaintext.
- For an analytics-enabled project bucket, create a link to expose a read-only `_AllLogs` view.
  Query it in BigQuery as `PROJECT.DATASET._AllLogs` with the full name in backticks. With BigQuery
  enabled, `POST /v2/projects/PROJECT:queryData` accepts a JSON `query` containing a GoogleSQL
  `SELECT`. Reference a bucket or view by its full Logging resource name in backticks, or use
  `PROJECT.LOCATION.BUCKET.VIEW`. The response uses the BigQuery query result format. Both paths
  expand a snapshot into the query text, with a 1 MB expanded SQL limit and the BigQuery emulator's
  SQL support. Linked datasets expose `_AllLogs` only. Query the Logging view directly via
  `queryData` to apply its filter.
- BigQuery sink exports use one table per log and day, or one partitioned table with
  `use_partitioned_tables`. Sink exports omit `protoPayload`, use FLOAT for numbers and skip
  entries whose fields change type. Cloud Monitoring reads the log-based metrics.

## Cloud Monitoring

Custom metrics written with `CreateTimeSeries` are kept for six weeks. Use `ListTimeSeries` to
filter on metric and resource labels, align points and reduce across series. GAUGE, CUMULATIVE and
DELTA points are supported. Each DELTA point has a start and end time and can abut the previous
point. A MONEY descriptor can be stored and read back. Monitoring v3's `TypedValue` has no
money field, so there is no MONEY point encoding. [Monitoring TypedValue](https://docs.cloud.google.com/monitoring/api/ref_v3/rest/v3/TypedValue)

Cloud Logging metrics are read as `logging.googleapis.com/user/NAME`, with label and value
extractors applied. gcp-local also records these read-only Google service metrics.

| Service | Metrics |
| --- | --- |
| Cloud Run | `request_count`, `request_latencies`, `container/instance_count` |
| Cloud Functions | `function/execution_count`, `function/execution_times` |
| Pub/Sub | `topic/send_message_operation_count`, `subscription/num_undelivered_messages`, `subscription/oldest_unacked_message_age` |
| Cloud Tasks | `queue/depth` |
| Cloud Storage | `api/request_count` for bucket requests |
| Load Balancing | `https/request_count` |

Service metrics become visible when the request finishes or at the next Monitoring pass for
queue and subscription snapshots. Cloud Run instance counts are sampled at request completion.
A project's metrics scope includes its own series and those of projects added through
`locations/global/metricsScopes/PROJECT/projects`. Terraform manages these memberships with
`google_monitoring_monitored_project`. [Google Cloud metric catalog](https://docs.cloud.google.com/monitoring/api/metrics_gcp), [Metrics scopes API](https://docs.cloud.google.com/monitoring/settings/manage-api)

SLOs compute request ratios, distribution cuts, and windows based on boolean success, metric
means and sums, or request ratios. A window without observations is omitted. Distribution cuts
estimate partial buckets from their overlap. Basic availability and latency SLIs use the Cloud
Run revision's service metrics. `ListTimeSeries` accepts `select_slo_health`,
`select_slo_compliance`, `select_slo_budget_fraction` and `select_slo_burn_rate`. Burn-rate
threshold alerts use a lookback supplied as the selector's second argument. [SLO time series selectors](https://docs.cloud.google.com/stackdriver/docs/solutions/slo-monitoring/api/timeseries-selectors)

PromQL uses the upstream Apache-2.0 Prometheus engine over stored numeric samples and distributions.
Under `/v1/projects/PROJECT/location/global/prometheus/api/v1/`, the API serves `query`,
`query_range`, `series`, `labels` and `label/NAME/values`. The adapter maps
`custom.googleapis.com/foo` to `custom_googleapis_com:foo` and
`prometheus.googleapis.com/NAME/gauge` to `NAME`. It exposes resource and metric labels and
uses the `metric_` prefix when they collide. DELTA samples retain their stored interval
values. Stored distributions are exposed as native histograms with custom bucket boundaries.
Series computed from logs are available through `ListTimeSeries`.
`QueryTimeSeries` returns `UNIMPLEMENTED` for MQL. MQL alert conditions are stored and reported
as unsupported during evaluation. [Google Cloud PromQL mapping](https://docs.cloud.google.com/monitoring/promql), [MQL deprecation](https://docs.cloud.google.com/stackdriver/docs/deprecations/mql)

About every 10 seconds, gcp-local evaluates enabled alert policies and runs due uptime checks.

- **Conditions** support thresholds, ratios, metric absence, log match and PromQL. Thresholds
  support aggregations, trigger counts or percentages, and missing-data settings. Forecast
  options fit a straight line to the timestamped samples in the condition's duration window
  and compare the value at the forecast horizon. PromQL conditions alert while the expression
  returns a series for the configured duration.
- **Incidents** and notifications are recorded in the `gcp-local-alerts` log. Open incidents
  survive restarts. Disabling or deleting a policy closes its incidents. Snoozes suppress
  notifications.
- **Notifications** use incident JSON 1.2 for webhook and Pub/Sub channels. Email, SMS, Slack,
  PagerDuty and Google Chat payloads are stored in the local notification outbox, visible on
  the alert policy's console page. Slack and Google Chat also POST to a local webhook when the
  channel has a local `url` label. Provider credentials stay out of outbox payloads.
- **Uptime checks** probe local HTTP(S) and TCP endpoints and write `check_passed` and
  `request_latency`. A resource group probes each locally resolvable member. Checks can use a
  Cloud Run service URL or a load balancer listener URL directly, or select the corresponding
  monitored resource. Private Service Directory checks resolve endpoint URLs from
  `service-directory.json` in gcp-local's state directory. Keys are full Service Directory
  service names, and values are lists of local URLs. For example,
  `{"projects/my-project/locations/us-central1/namespaces/internal/services/checkout":["http://localhost:8080"]}`.
  Uptime checks and webhook redirects stay on this machine.

The Service Directory management API, synthetic monitors, Prometheus collection, Application
Monitoring and App Hub are outside this emulation. Alerting stores
`notificationChannelStrategy`, log-match label extractors, and absence aggregations without
applying them. Uptime JSON path matchers are also stored without evaluation.
`AND_WITH_MATCHING_RESOURCE` is evaluated as `AND`.

The [Monitoring Terraform example](examples/gcp/terraform/monitoring) includes an SLO, a
burn-rate alert, a PromQL alert and a monitored project. The
[Monitoring alerts example](examples/gcp/terraform/monitoring-alerts) delivers to Pub/Sub and
a local webhook.

## Cloud DNS

The REST API and DNS server share port 9016. DNS queries work over UDP and TCP. Managed zones get
apex SOA and NS records. A delegated child returns its NS records and in-zone glue as a referral.
Cloud DNS does not support zone transfers, so gcp-local refuses AXFR and IXFR.
[Google Cloud DNS best practices](https://docs.cloud.google.com/dns/docs/best-practices)

```sh
dig @localhost -p 9016 www.example.com A
dig @localhost -p 9016 +tcp +dnssec www.example.com A
```

Weighted record sets choose by weight. Geolocation uses `dns.client_location` in `config.json`,
which defaults to `us-central1`. If that region has no usable targets, gcp-local checks the remaining
regions in configured order, subject to geo fencing. Primary/backup policies and health-checked
internal load balancer targets use Compute's local backend health, including trickle traffic.

Zones with DNSSEC enabled persist an RSA/SHA-256 or ECDSA P-256/SHA-256 key for each signing role.
Query the zone apex for DNSKEY records and use the `dnsKeys` API for key metadata and DS digests.
Queries with the DO bit receive signatures and NSEC or NSEC3 denial records.

A private zone, DNS policy, or response policy checks that its networks exist in Compute when
saved. With Compute disabled, the networks are kept as sent.
When gcp-local can identify a Compute VM's source address, it uses that VM's VPC for private zone
and policy visibility. Host clients and clients whose network cannot be identified see every private
zone. Docker Desktop or network address translation can hide the original VM address.

Forwarding zones send queries to their target servers over UDP and retry over TCP on truncation or
failure. Local targets can use an explicit IP and port, such as `127.0.0.1:5353`. Peering zones resolve
through the target network. Alternative name servers take precedence over response policies and zone
lookup. Response rules can return local records, bypass the policy, or return NXDOMAIN with empty
local data. If an eligible DNS policy enables inbound forwarding, recursive queries outside the
local zones use the host resolver. Otherwise, the server refuses those queries.
[Google Cloud DNS resolution order](https://docs.cloud.google.com/dns/docs/vpc-name-res-order)

`projects.get` reports local quota limits. DNS query logging, Service Directory zones, GKE bindings,
and external endpoint health-check settings are stored and have no effect on answers.

## Memorystore for Valkey

The Memorystore API (`memorystore.googleapis.com` v1, what `google_memorystore_instance` manages) is
served on the gateway at `/memorystore/v1/`. Unlike Memorystore for Redis below, **no server runs**:
instances are stored, `ACTIVE` at once, with Google's defaults for what a create leaves out. Each
auto-created endpoint gets PSC connections with made-up `10.x` addresses on port 6379: a discovery
endpoint in Cluster Mode, and a primary (plus a reader with replicas) with Cluster Mode Disabled. An
instance with `SERVER_AUTHENTICATION` gets a self-signed server CA, returned by
`getCertificateAuthority` (the provider's `managed_server_ca`). Deletion protection blocks a delete.
ACL policies and backups answer 501.

## Memorystore for Redis

Each instance is a real Redis server in a Docker container (`redis:7.2` for `REDIS_7_2`, and so on
down to `REDIS_3_2`; an instance without `redis_version` gets the latest). The instance's `host` and
`port` are where it listens: `gcp-local.localhost`, and a dedicated port (Basic Tier tries 6379 first),
which the instance keeps across restarts. That name works on
your machine, which resolves every `*.localhost` name to itself, and in the containers gcp-local
runs (Cloud Run services, functions, jobs), which map it to your machine. So Terraform outputs work
as they are, wherever the client runs:

```
resource "google_compute_network" "redis" {
  name = "redis-net"
}

resource "google_redis_instance" "sessions" {
  name               = "sessions"
  memory_size_gb     = 1
  auth_enabled       = true
  authorized_network = google_compute_network.redis.id
}
# redis-cli -h gcp-local.localhost -p <google_redis_instance.sessions.port> -a <auth_string>
```

With `auth_enabled`, use the password returned by `GetInstanceAuthString`.
`transit_encryption_mode = "SERVER_AUTHENTICATION"` enables TLS on Redis 6.0 and later.
Trust the PEM in `server_ca_certs` when connecting. Each instance keeps its CA and server
certificate in the state directory. The same CA verifies connections to both endpoints.

Standard Tier runs a primary and at least one replica. When read replicas are enabled,
`read_endpoint` and `read_endpoint_port` distribute connections across up to five read-only
replicas. Replication is asynchronous. Failover promotes a replica and drops existing
connections. Reconnect to the same primary endpoint after failover. The default
`LIMITED_DATA_LOSS` mode checks that replication lag is below 30 MB. `FORCE_DATA_LOSS` skips
that check. Replica traffic uses the instance's TLS and AUTH settings.

Supported `redis_configs` are applied with `CONFIG SET`. Basic Tier uses the configured
capacity by default. Standard Tier reserves 10% for replication. `maxmemory-gb` can
lower the limit further. Read the applied limit in bytes with `CONFIG GET maxmemory`.
[Memorystore memory management](https://docs.cloud.google.com/memorystore/docs/redis/memory-management-best-practices)

`ExportInstance` takes a background RDB snapshot and writes it to an existing local Cloud
Storage bucket. `ImportInstance` takes the server offline and replaces its contents with
the RDB from a `gs://` URI. Use an RDB from the same or an older Redis release.
An upgrade keeps the dataset. By default, an instance starts empty when gcp-local
starts again. With RDB persistence, Redis snapshots at the configured period, and gcp-local
takes a final snapshot when it stops. Instances keep their ports across restarts.

Set one weekly UTC maintenance window to schedule local maintenance. The API reports the
next one-hour window and a local maintenance version. You can apply it immediately, move
it to the next weekly window, or specify an eligible time. At the scheduled time, gcp-local
saves an RDB snapshot, restarts the server and its replicas on the current image, and
advances the local maintenance version. Clients reconnect after the restart.

With Compute enabled, the authorized network must exist and Private Service Access
requires a matching reserved peering range. Network fields are stored as sent with
Compute disabled. Data connections use local endpoints. A CMEK reference must point to
an enabled encryption key in the instance's region. With IAM enforcement, grant
`roles/cloudkms.cryptoKeyEncrypterDecrypter` to the Memorystore service agent on the key
or its key ring. Local Redis data is stored without CMEK encryption. CA and server
certificate rotation are outside the local lifecycle.

A container gcp-local didn't start needs `--add-host gcp-local.localhost:host-gateway`
to use the instance's reported host.

## Cloud SQL

`google_sql_database_instance`, `google_sql_database` and `google_sql_user` (or the Cloud SQL Admin
API, v1beta4) create databases and logins on real servers in Docker. Available versions are
`POSTGRES_12` through `POSTGRES_17`, `MYSQL_5_7`, `MYSQL_8_0`, `MYSQL_8_4`, and the
`SQLSERVER_2019_*` and `SQLSERVER_2022_*` editions. Each version uses a pinned official image.
MySQL 5.7 and SQL Server need a Docker runtime that can run Linux amd64 images. On arm64 that
requires working emulation. SQL Server also needs at least 2 GiB of memory. It runs the Microsoft
Developer edition locally and exposes a `sqlserver` login when you set `root_password`.
For PostgreSQL or MySQL, `root_password` configures `postgres` or `root`, respectively.
Data lives under the state directory and survives gcp-local restarts.

For a public instance, connect to `127.0.0.1` and the instance port. A new server takes its engine's usual
port (5432, 3306 or 1433) if that's free, and any free port if not, and keeps the port it got. The port is
in the console and in the instance's `gcpLocalPort` field (`GET
/sql/v1beta4/projects/PROJECT/instances/NAME`).

```
psql "host=127.0.0.1 port=5432 user=app dbname=orders"
```

Cloud SQL Auth Proxy v2 uses the Admin API and opens an authenticated TLS tunnel on port 3307.
For a local stack using the default ports, run:

```sh
cloud-sql-proxy --sqladmin-api-endpoint http://localhost:9018/ \
  --token gcp-local:admin --port 15432 my-project:europe-west1:orders-db
psql "host=127.0.0.1 port=15432 user=orders-app dbname=orders"
```

For Go, pass `cloudsqlconn.WithAdminAPIEndpoint("http://localhost:9018/")` and a local OAuth
token source via `cloudsqlconn.WithTokenSource`. Set `sqladmin_api_endpoint` in Python,
`sqlAdminAPIEndpoint` in Node.js, or `cloudSqlAdminRootUrl` in Java to the Admin API root.
The Terraform provider uses `sql_custom_endpoint` with the `/sql/v1beta4/` suffix. The Terraform
wrapper also exports `CSQL_PROXY_SQLADMIN_API_ENDPOINT` for Auth Proxy subprocesses.
Use local credentials and disable any connector telemetry exports to Google Cloud.

Set `cloud_sql.connector_port` in `config.json` or `GCP_LOCAL_SQL_CONNECTOR_PORT` to change the
tunnel port. Clients default to 3307.
With a different port, use Go's `WithDialFunc` to redirect the connection or forward port 3307
in the client's network namespace. For a proxy in Docker Desktop, set `cloud_sql.connector_address`
to `host.docker.internal` and point its Admin API endpoint at that host. The SQL service's `listen`
setting controls the bind address of both listeners.

Set `settings.ipConfiguration.sslMode` to `ENCRYPTED_ONLY` to require native TLS on the database's
published port, or `TRUSTED_CLIENT_CERTIFICATE_REQUIRED` to also require a certificate signed by the
instance CA. Create a client certificate via `sslCerts.insert` or `google_sql_ssl_cert`. Save its key
from the creation response. Fetch the current CA from `listServerCas`. Rotating the CA restarts the
server and clients must fetch the new CA and obtain replacement client certificates.

Enable `cloudsql.iam_authentication=on` (or `cloudsql_iam_authentication=on` for MySQL) and create a
`CLOUD_IAM_USER` or `CLOUD_IAM_SERVICE_ACCOUNT` database user for IAM login through the TLS tunnel.
PostgreSQL uses the
full user email or the service account email without `.gserviceaccount.com`. For MySQL, create the
account with its full email and connect with the part before `@`. Use `--auto-iam-authn` with `--token` and `--login-token` in the proxy, or use Go's
`WithIAMAuthN` and `WithIAMAuthNTokenSources`. For example, use
`gcp-local:user:orders-dev@example.com` as the login token for the example's IAM user.
With IAM enforcement enabled, the caller needs `cloudsql.instances.connect` and the login identity
needs both `cloudsql.instances.connect` and `cloudsql.instances.login`. IAM group users are stored
without group membership or login support.

When a private network is set, the instance gets a private IP from that network's global
`VPC_PEERING` allocation. With `ipv4Enabled: false`, Docker publishes no database port. Standalone
private instances use loopback networking. Replicas and their primaries share a local Docker bridge
for replication. The
allocated IP appears in the instance API as metadata. The local host does not route packets to that
VPC address. Select `--private-ip` in the proxy or `WithPrivateIP()` in Go. The connector API returns
the local tunnel address as the `PRIVATE` endpoint. The Cloud Run socket remains available on
private-only instances. Private Service Connect settings are stored.

Cloud Run services and jobs connect as they do in Google Cloud: declare a `cloud_sql_instance`
volume, mount it (usually at `/cloudsql`), and connect to the instance's socket under it,
`/cloudsql/PROJECT:REGION:INSTANCE` (a directory holding `.s.PGSQL.5432` for PostgreSQL, the socket
itself for MySQL). Unlike Cloud Run, the mount holds the sockets of every instance in the stack, not
only the ones the volume names. A container mounts the sockets at one path.

```hcl
volumes {
  name = "cloudsql"
  cloud_sql_instance {
    instances = [google_sql_database_instance.orders.connection_name]
  }
}
containers {
  image = "…"
  volume_mounts {
    name       = "cloudsql"
    mount_path = "/cloudsql"
  }
}
```

### Cloud SQL operations

- Set `master_instance_name` in Terraform or `masterInstanceName` in the Admin API to create a
  read replica in the same project and at the same database version. PostgreSQL streams WAL and
  MySQL uses GTID replication. Replicas reject writes and use the same connector and Auth Proxy
  entry points as a primary. The primary reports `replicaNames`. Use `promoteReplica` to make a
  replica writable and independent. Replication stays on the local Docker host.
- `REGIONAL` instances support `failover`. Locally this restarts the one instance container,
  swaps `gceZone` and `secondaryGceZone`, and records the operation. Connections drop during
  the restart.
- `instances.clone` creates a new PostgreSQL or MySQL instance from a current logical dump.
  Requests for `pointInTime` or binary log coordinates return an error because gcp-local has
  no point-in-time recovery archive.
- `backupRuns.insert` creates an on-demand logical dump under the state directory.
  `backupRuns.list`, `get` and `delete` manage those dumps. With
  `settings.backupConfiguration.enabled`, gcp-local takes one automated backup per day
  at `startTime` (UTC) while the service runs. Configure the retention count in
  `backupRetentionSettings.retainedBackups`. The default retains seven successful automated
  backups. `instances.restoreBackup` replaces the data of a same-version primary from a
  successful backup, including backups from another instance.
- `instances.export` and `instances.import` transfer SQL dumps and CSV files through local
  Cloud Storage at `gs://BUCKET/OBJECT`. Use `.gz` for compressed files. For CSV, specify a
  SELECT query for export and an existing destination table for import. CSV operations use
  the default comma-separated format. PostgreSQL SQL imports run as `postgres` by default
  and honor `importUser`.
- `flags.list` shows the curated flags and valid values for each engine. PostgreSQL supports
  `max_connections`, `log_min_duration_statement` and `work_mem`. MySQL supports
  `max_connections`, `slow_query_log` and `character_set_server`. Both support their IAM
  authentication flag. Changing `settings.databaseFlags` restarts the database container.
- Patching `databaseVersion` upgrades PostgreSQL to a newer supported major and MySQL from
  5.7 to 8.0 or from 8.0 to 8.4. The operation dumps the data and restores it into a new
  volume. Pause application writes before starting an upgrade and remove any replica
  relationships first. The upgrade keeps the original data if the restore fails.

SQL Server supports instance lifecycle, SQL logins, database creation and deletion, and the
Auth Proxy tunnel. SQL Server uses its own native TLS settings. The logical backup, clone,
replication, upgrade and file transfer operations above apply to PostgreSQL and MySQL.

Tiers, disk size, maintenance windows, Insights and CMEK are stored as instance settings.
Changes to a database's charset or collation are unsupported. `settingsVersion` goes up with
each settings change, and updates with a stale version fail.

Deleting an instance removes its data and reserves its name for seven days. To allow immediate
name reuse, set `"cloud_sql": {"allow_deleted_name_reuse": true}` in the gcp-local configuration.
The [Cloud SQL Terraform example](examples/gcp/terraform/sql) includes a PostgreSQL replica,
automated backups, flags and a MySQL 8.4 instance.

## Dataproc

Port 9027 serves the Dataproc v1 REST and gRPC APIs. The Terraform wrapper sets
`dataproc_custom_endpoint`. The
[Terraform example](examples/gcp/terraform/dataproc) creates a single-node cluster,
runs a PySpark word count against Cloud Storage and a serverless Spark SQL batch,
and registers a workflow template with two dependent steps.
The acceptance test imports the autoscaling policy and workflow template. Cluster import is unavailable in the
[Google Terraform provider](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/dataproc_cluster#import).

Clusters run a Spark standalone master and one container per worker. Set
`dataproc.max_workers` in `config.json` to change the default limit of two workers.
Set `dataproc:dataproc.allow.zero.workers=true` to run a worker in the master container.
Spark properties with the `spark:` prefix go into `spark-defaults.conf`, and nodes
run initialization scripts staged from local Cloud Storage when created.

PySpark, Spark JAR, Spark SQL and Hive jobs run against the cluster. Hive queries use
Spark SQL with Hive support. Serverless PySpark, Spark JAR and Spark SQL batches run
in separate local-mode containers. The Docker image is
`apache/spark:4.0.2-scala2.13-java17-python3-ubuntu`. gcp-local downloads the shaded
Hadoop 3 Cloud Storage connector `3.1.10` into the user cache on first use and
mounts it into Spark containers. The connector reads and writes `gs://` paths
through gcp-local's Storage endpoint at `host.docker.internal`. On Docker hosts
where the bridge cannot reach loopback listeners, set `services.storage.listen`
to an address reachable from Docker.

Job output is readable while Spark runs at the job's `driverOutputResourceUri`
with `.000000000` appended. A batch's `runtimeInfo.outputUri` is the full object
URI. Cancel a batch through its long-running operation. Diagnose Cluster writes
a short cluster report to the staging bucket.

Machine types, disk settings, requested image and runtime versions, GCE configuration,
non-Spark software properties, graceful decommission timeouts, retry scheduling,
and autoscaling policies are stored for readback. Workflow instantiation accepts stored
templates and inline definitions. It starts a managed Spark cluster or selects a running
cluster matching all specified labels, runs steps in dependency order, and deletes a
managed cluster at the end. The operation metadata shows cluster operations, job IDs,
and step states. Template parameter substitution and DAG timeouts are not applied.

Hadoop MapReduce (`hadoopJob`), Pig, SparkR, Presto, Trino and Flink requests return
an error naming the job type. gcp-local uses the existing pinned Spark image for
Hive and Spark SQL. The other job types require additional runtime images and startup
time beyond this Spark setup.

## AlloyDB

Each AlloyDB cluster runs PostgreSQL in Docker. Set `database_version` to `POSTGRES_13` through
`POSTGRES_18`. New clusters default to PostgreSQL 16. `stackyard gcp pull alloydb` fetches the images.
Cluster data persists across emulator restarts. Deleting a primary instance keeps its data for the
next primary. Deleting the cluster removes its data.

The Admin API serves v1 over gRPC and REST. Terraform uses `alloydb_custom_endpoint`. The
[AlloyDB example](examples/gcp/terraform/alloydb) creates a primary, read pool, cross-region
secondary, built-in and IAM users, and backup policies. In Go, use
`alloydb.NewAlloyDBAdminRESTClient(ctx, ep.REST("alloydb")...)` or
`alloydb.NewAlloyDBAdminClient(ctx, ep.GRPC("alloydb")...)`.

**Direct PostgreSQL.** Read the local `host:port` from the instance's `ipAddress` or the v1
`GetConnectionInfo` response. Use `sslmode=disable` on this loopback connection. A built-in user
logs in with its PostgreSQL password. An `ALLOYDB_IAM_USER` logs in with a local OAuth token as its
password. With IAM enforcement enabled, the token's principal needs `alloydb.users.login`.

```go
info, _ := client.GetConnectionInfo(ctx, &alloydbpb.GetConnectionInfoRequest{Parent: instanceName})
db, _ := sql.Open("pgx", "postgres://app:secret@"+info.IpAddress+"/postgres?sslmode=disable")
```

**Auth Proxy and connectors.** The v1alpha and v1beta connector methods return a
`<instance-uid>.alloydb.localhost` hostname, also available as `pscDnsName`. Point the connector
at the local Admin API and make sure the hostname resolves to loopback. The listener on port 5433
uses mTLS with a per-cluster CA and checks `alloydb.instances.connect` when IAM enforcement is enabled.
For a Go connector with a custom TCP dialer, route the socket to `127.0.0.1:5433` and let the connector
use the reported hostname for TLS. Set `GCP_LOCAL_ALLOYDB_CONNECTOR_PORT` to change the listener port.

```sh
alloydb-auth-proxy --alloydbadmin-api-endpoint http://127.0.0.1:9024 \
  --disable-built-in-telemetry --token gcp-local:user:dev@example.com --port 5544 \
  projects/my-project/locations/europe-west1/clusters/orders/instances/orders-primary
```

- **Replicas.** Each read-pool node streams WAL from PostgreSQL. Its instance address distributes
  connections across the nodes. A secondary cluster in the same project streams from its primary.
  Promote makes it writable. Switchover fences the old primary, waits for WAL replay, then promotes the
  secondary and seeds the old primary as its standby.
- **Backups.** On-demand and scheduled backups use PostgreSQL dumps. Enabled weekly schedules run in UTC
  on the service clock and honor time-based or quantity-based retention. Continuous backups use a
  physical base copy and archived WAL. Restore a cluster at a timestamp within its recovery window,
  then create its primary instance. The recovery window limits eligible timestamps. WAL files for
  the current base copy are kept on disk with the cluster.
- **Data operations.** Export and import SQL or CSV through local Cloud Storage, including gzip.
  `executeSql` authenticates as the supplied database user and returns statement results.
  Major-version upgrades use dump and restore and require the primary to have no replicas.
- **Instance settings.** `ListSupportedDatabaseFlags` lists `max_connections`,
  `log_min_duration_statement`, and `work_mem`. Flag changes reload or restart PostgreSQL according
  to the setting. Docker applies the CPU quota and an 8 GiB-per-vCPU memory limit from
  `machine_config.cpu_count`.

Network and maintenance settings are stored for API round trips. HA failover, fault injection, actual
PSC endpoints, AlloyDB Omni, the columnar engine, AI features, and query insights are outside the
emulation.

## Vertex AI

Port 9025 serves the Vertex AI v1 and v1beta1 publisher model inference APIs.
It supports text generation, SSE and JSON-array streaming, token counting and
computation, text embeddings through `embedContent` and publisher-model
`predict`, and publisher model discovery. The prediction and token RPCs also
work over plaintext gRPC on the same port.

Use the Go Gen AI SDK with the Vertex backend and an HTTP client without Google
authentication:

```go
client, err := genai.NewClient(ctx, &genai.ClientConfig{
    Backend:    genai.BackendVertexAI,
    Project:    "my-project",
    Location:   "us-central1",
    HTTPClient: &http.Client{},
    HTTPOptions: genai.HTTPOptions{
        BaseURL:    "http://localhost:9025",
        APIVersion: "v1",
    },
})
```

The Go SDK also reads `GOOGLE_VERTEX_BASE_URL=http://localhost:9025` when
`HTTPOptions.BaseURL` is omitted. For Google's PredictionService client, use
`apiv1beta1.NewPredictionRESTClient` with
`option.WithEndpoint("http://localhost:9025")` and
`option.WithoutAuthentication()`. The Go `apiv1` PredictionService client
uses gRPC. Connect it to `localhost:9025` with insecure transport credentials.
`stackyard gcp terraform` sets the Google provider's `vertex_ai_custom_endpoint`
to this port.

OpenAI-compatible chat clients can use
`http://localhost:9025/v1/projects/my-project/locations/us-central1/endpoints/openapi`
as their base URL and `google/gemini-2.5-flash` as the model. Supply a
placeholder API key if the client requires one.

Set `vertex_ai` in `config.json` to select a backend:

- `stub` is the default. It echoes the first 200 Unicode characters of the last user
  turn with a fixed prefix, generates minimal JSON values from response schemas, and
  selects the first allowed function in `ANY` mode. Stub embeddings are deterministic
  unit vectors. They default to 768 dimensions, or 3072 for Gemini embedding models,
  and accept `outputDimensionality`. The stub returns an error if it cannot
  generate a value that satisfies a schema.
- `ollama` uses `ollama_url` (default `http://localhost:11434`) and calls
  `/api/chat` and `/api/embed`. Install the models you configure in Ollama.
  Unmapped models use `llama3.2` for chat and `nomic-embed-text` for embeddings.
- `openai` uses `openai_url` (with or without a trailing `/v1`) and calls
  `/v1/chat/completions` and `/v1/embeddings`. Set `api_key_env` to the name
  of the environment variable containing the bearer token if the upstream
  requires authentication. Unmapped model names pass through to the API.

For example, this maps a Gemini name to an installed Ollama model:

```json
{
  "vertex_ai": {
    "backend": "ollama",
    "models": {
      "gemini-2.5-flash": "llama3.2",
      "text-embedding-005": "nomic-embed-text"
    }
  }
}
```

`models` also supplies the names returned by publisher model discovery.
`default_model` optionally supplies a backend model for unmapped names.
Both upstream adapters forward function declarations, function results,
JSON output settings, and image input supported by the selected API. The
stub accepts media parts without reading them. Safety settings are accepted
without enforcement, and inference requests are transient. Token utilities use
one token per four Unicode characters, rounded up per content, for every
backend. Generation usage comes from the upstream model when available.

## Kubernetes Engine (GKE)

GKE runs each cluster in Docker using pinned k3s images. A Standard cluster has one server
and one agent container per local pool node. Autopilot runs workloads on the server node.
Clusters are ready when the Kubernetes API and nodes are ready. The server data lives in a
named Docker volume and retains its Kubernetes API port across `stackyard gcp stop` and `start`.
Deleting the cluster or running `stackyard gcp reset` removes its containers and volume. Snapshot
files do not include the volume.

Start gcp-local, then point gcloud at the local GKE endpoint and use a separate kubeconfig:

```sh
eval "$(stackyard gcp env)"
export KUBECONFIG="$PWD/kubeconfig.local"
gcloud container clusters create demo --location=europe-west1-b --num-nodes=1
gcloud container clusters get-credentials demo --location=europe-west1-b
kubectl get nodes
```

`get-credentials` reads the cluster's endpoint and CA and writes a kubeconfig that invokes
`gke-gcloud-auth-plugin`. With IAM enforcement off, Kubernetes accepts any nonempty bearer token.
For an entirely local workflow without the plugin or Google credentials, disable gcloud
credentials for the API calls and write the kubeconfig with a local token:

```sh
CLOUDSDK_AUTH_DISABLE_CREDENTIALS=true gcloud container clusters create demo --location=europe-west1-b --num-nodes=1
(umask 077; stackyard gcp gke kubeconfig demo --location=europe-west1-b > "$KUBECONFIG")
kubectl get nodes
```

With `GCP_LOCAL_IAM_ENFORCE=1`, the Kubernetes webhook accepts gcp-local tokens whose principal
has `container.clusters.get` on the cluster project. Accepted tokens are assigned to
`system:masters`. The kubeconfig command defaults to the local admin token and can use a token
from `GCP_LOCAL_GKE_TOKEN`.

The [Terraform GKE example](examples/gcp/terraform/gke) creates a cluster, a labeled and tainted
autoscaling node pool, a Workload Identity service account binding, and a namespace and ConfigMap in Kubernetes. Run `stackyard gcp terraform init` and
`stackyard gcp terraform apply` from the example directory. The wrapper sets
`container_custom_endpoint` for both the Google and Google Beta providers. Configure the
`kubernetes` or `helm` provider with `https://` plus the cluster endpoint, its decoded
`master_auth[0].cluster_ca_certificate`, and `data.google_client_config.current.access_token`.

Set `"gke": {"max_nodes_per_pool": 3}` in `config.json` to change the local node cap. Pools keep their
requested size and report any cap in `statusMessage`. The Kubernetes nodes carry their GKE pool
and machine-type labels, configured labels, and taints. k3s ServiceLB exposes LoadBalancer Services.
Read the published loopback addresses by service port and protocol with
`kubectl get service NAME -o jsonpath='{.metadata.annotations.gcp-local\.dev/host-ports}'`.

Autoscaling pools add one agent at a time when Kubernetes reports a matching pod as
unschedulable. A pool removes its last agent after 10 minutes without workload pods on
that node. The configured minimum, maximum and local node cap bound each pool. Node
machine types remain labels and do not set Docker capacity.

For Workload Identity, set the cluster workload pool to `PROJECT.svc.id.goog` and annotate
the Kubernetes service account with `iam.gke.io/gcp-service-account=GOOGLE_SERVICE_ACCOUNT_EMAIL`.
Grant `roles/iam.workloadIdentityUser` on that Google service account to
`serviceAccount:PROJECT.svc.id.goog[NAMESPACE/KSA]`. Pods can then request a local token at
`http://metadata.google.internal/computeMetadata/v1/instance/service-accounts/default/token`
with `Metadata-Flavor: Google`. A pinned Python relay runs in the cluster; the gcp-local
server identifies the pod by its cluster IP, checks the service account binding, and issues
a local IAM token directly. SDKs that need an explicit metadata endpoint can use
`GCE_METADATA_HOST=gcp-local-metadata.kube-system.svc.cluster.local`. Host-network pods
and conditional bindings are outside this setup.

Set an Ingress's `ingressClassName` to `gce` and point each backend to a Service with a
TCP NodePort. The controller creates a Compute URL map, backend services, target HTTP
proxy and forwarding rule. It publishes the load balancer address in Ingress status
and the full URL in `gcp-local.dev/ingress-url`. Send the rule's host in the HTTP Host
header when using that URL. GCE Ingress serves HTTP. TLS and Google-managed certificates
are outside this controller.

Authorized networks, private networking, IP allocation, GKE add-ons, logging, monitoring,
maintenance, release channels and node auto-provisioning settings are stored for readback.
GKE Enterprise and fleet features are outside the emulator.

## Artifact Registry

Docker repositories have a registry that `docker push` and `docker pull` work with, at
`localhost:9012/PROJECT/REPOSITORY/IMAGE`: the path that follows `LOCATION-docker.pkg.dev/` in Google
Cloud. Docker trusts plain HTTP on localhost. With IAM enforcement on, use
`docker login localhost:9012 -u oauth2accesstoken --password-stdin` with a local bearer token.

```
docker tag my-app localhost:9012/my-project/containers/my-app:1
docker push localhost:9012/my-project/containers/my-app:1
```

Repositories report Google Cloud's `registry_uri` (`europe-west1-docker.pkg.dev/my-project/containers`),
so configs that build image names from it don't change. A Cloud Run service or job whose image is
`europe-west1-docker.pkg.dev/my-project/containers/my-app:1` runs the image pushed above. Images in
repositories gcp-local doesn't have, like Google's public `us-docker.pkg.dev/cloudrun/...`, are
pulled from Google as usual. gcp-local fetches a service's or job's image from the local registry
itself, for the Docker daemon's platform, and loads it into Docker (`docker load`), so it runs when the
daemon is in a VM whose `localhost` isn't this machine's (Colima). Pushing goes through the daemon, so
there `docker push localhost:9012/...` can't reach gcp-local: push from this machine with
[crane](https://github.com/google/go-containerregistry/tree/main/cmd/crane) instead
(`crane push --insecure image.tar localhost:9012/...`). Immutable
tags are enforced. Since the location isn't in the local address, two repositories with the same ID
in different locations of one project can't be told apart by the registry.

### Other formats

Each format has a host of its own in Google Cloud (`LOCATION-npm.pkg.dev`, `LOCATION-maven.pkg.dev`,
and so on). Locally they share port 9012 under a prefix, and the API reports Google's URLs
(`registry_uri`, file and package names). What a tool uploads is listed by the API as packages,
versions, files and tags, and what the API deletes is gone for the tool.

| Format | Address | Tool |
| --- | --- | --- |
| npm | `http://localhost:9012/npm/PROJECT/REPOSITORY/` | `npm publish`, `npm install`, `npm dist-tag` (registry URL; add an `_authToken` line to `.npmrc` for publish, any value works) |
| Maven | `http://localhost:9012/maven/PROJECT/REPOSITORY` | `mvn deploy`, and builds that resolve from it; `maven-metadata.xml` and checksums are generated |
| Python | `http://localhost:9012/python/PROJECT/REPOSITORY/` | `pip install --index-url .../simple/` (HTML and PEP 691 JSON), `twine upload --repository-url` |
| apt | `deb [signed-by=/etc/apt/keyrings/registry.gpg] http://localhost:9012/apt/projects/PROJECT REPOSITORY main` | `apt-get update`, `apt-get install` |
| yum | `baseurl=http://localhost:9012/yum/projects/PROJECT/REPOSITORY` | `dnf`, `yum` |
| Go | `GOPROXY=http://localhost:9012/go/PROJECT/REPOSITORY` | `go get`, `go mod download` |

Upload apt, yum and Go artifacts with `POST /upload/v1/REPOSITORY_NAME/aptArtifacts:create`
(the `.deb` as the body), `yumArtifacts:create` (the `.rpm`), or `goModules:create` (the module
zip with `modulePath` and `version`). `ImportAptArtifacts` and `ImportYumArtifacts` import from
local Cloud Storage `gs://` URLs, including wildcards, and return per-file errors in the operation
response. With IAM enforcement on, the caller also needs `storage.objects.get` on the source
objects and `storage.objects.list` on buckets used with wildcards. A `.deb` with an xz-compressed
control archive is indexed from its file name (`NAME_VERSION_ARCH.deb`) without dependency metadata.

Standard and virtual apt repositories sign `InRelease` and `Release.gpg` with their own persisted
keys. Fetch the armored public key from `/apt/doc/repo-signing-key.gpg?repository=REPOSITORY_NAME`
and dearmor it into the file used by `signed-by`. The endpoint also accepts a `location` filter.
[Google’s apt key documentation](https://docs.cloud.google.com/artifact-registry/docs/os-packages/debian/configure)

**Remote repositories** fetch from Docker Hub, npmjs, Maven Central, PyPI, Debian or Ubuntu presets,
or a custom upstream URL. Remote yum uses a custom URI. Docker manifests and blobs are cached on
first pull. Remote apt clients use `http://localhost:9012/apt/remote/PROJECT/REPOSITORY` followed in
the APT source line by the upstream distribution and components. Remote apt keeps the upstream's
metadata and signatures, so use the upstream signing key. Remote pulls need network access to the
upstream for cache misses. The registry reads configured upstream passwords from local Secret
Manager and uses them with the configured username. Under IAM enforcement, grant
`secretmanager.versions.access` on the secret to
`service-PROJECT_NUMBER@gcp-sa-artifactregistry.iam.gserviceaccount.com`.
[Google’s upstream authentication documentation](https://docs.cloud.google.com/artifact-registry/docs/repositories/configure-remote-authentication)

**Virtual repositories** read members by descending priority. Docker serves a manifest or blob from
the first member that has it. npm, Maven, Python, apt, yum and Go merge indexes. Virtual apt and yum
read standard members. Remote and virtual repositories are read-only. With IAM enforcement on,
repository clients need `artifactregistry.repositories.downloadArtifacts` for reads and
`artifactregistry.repositories.uploadArtifacts` for uploads.

**Generic artifacts** use `POST /upload/v1/REPOSITORY_NAME/genericArtifacts:create` with
`packageId`, `versionId` and `filename`. Download the file named by ListFiles at
`GET /download/v1/FILE_NAME:download?alt=media`.
**KFP templates** use multipart `POST /v1/REPOSITORY_NAME` with `content` and optional
comma-separated `tags`. Download with `GET /v1/REPOSITORY_NAME/PACKAGE/VERSION_OR_TAG`.
The KFP host path is also available at `http://localhost:9012/kfp/PROJECT/REPOSITORY`.

**Cleanup policies** run once a day per repository on the service clock. A matching `KEEP` policy
overrides deletion. Conditions match tag state, tag, version and package prefixes, and age. A
`most_recent_versions` rule keeps the newest versions of each matching package. A dry run records the
versions it would delete in Cloud Logging's Data Access audit log with `validateOnly=true`.
Artifact Registry rule resources and attachments are stored and served. Evaluation of rule-resource
CEL expressions, remote Go repositories and vulnerability scanning are outside the emulation.

## Cloud KMS

Keys do real cryptography with material generated on your machine: symmetric encryption, signing
(RSA, EC P-256 and P-384, Ed25519), RSA decryption and HMAC. Material is stored encrypted, under a key
gcp-local makes on first use and keeps as `kms.key` in the state directory; keep that file with
the state.
Ciphertexts and signatures don't work with Google's keys, and Google's don't work here. As in
Cloud KMS, key rings and keys can't be deleted: destroying a version schedules it, and its material
is erased when the key's `destroy_scheduled_duration` (30 days unless set) has passed. Keys with a
`rotation_period` rotate on schedule.

- **Raw encryption**: `RAW_ENCRYPT_DECRYPT` keys with `AES_128_GCM`, `AES_256_GCM`, `AES_128_CBC`,
  `AES_256_CBC`, `AES_128_CTR` and `AES_256_CTR`. `RawEncrypt` returns the bare AES output and the
  IV, so any AES library decrypts it with the key.
- **Post-quantum signing**: `PQ_SIGN_ML_DSA_44`, `_65`, `_87` and `PQ_SIGN_SLH_DSA_SHA2_128S`.
  `AsymmetricSign` takes the data, and `GetPublicKey` returns the raw NIST encoding (`NIST_PQC`),
  not PEM. The `_EXTERNAL_MU` and hash SLH-DSA variants aren't built.
- **Import jobs**: the RSA methods (`RSA_OAEP_3072_SHA1_AES_256` and the other RSA-AES forms, and
  direct `RSA_OAEP_3072_SHA256` and `RSA_OAEP_4096_SHA256`). Wrap your key material with the job's
  public key, then `ImportCryptoKeyVersion` adds it as a version; the job expires three days after
  it's made. The HPKE methods (ML-KEM, X-Wing) aren't built.
- **Autokey**: `AutokeyConfig` on folders and projects, and key handles. `CreateKeyHandle` makes
  the key ring `autokey` in the key project and an HSM key named after the handle. A project in a
  folder uses the folder's config unless it has its own. gcp-local doesn't give the resource's
  service agent access to the key: grant it yourself.
- **EXTERNAL and EXTERNAL_VPC protection levels** aren't emulated (they need an external key
  manager): creating such a key fails.

## Compute Engine VMs

The Compute API on port 9008 serves instances, zonal and regional persistent disks, images,
snapshots, machine types, global and regional instance templates, and managed and unmanaged
instance groups. The machine-type catalog covers E2, N2, N2D, C3, T2D, F1 and G1 and accepts
`custom-N-M` names. The public image catalog includes Debian 11 and 12, Ubuntu 22.04 and 24.04,
Rocky Linux 9 and COS stable. The example in `examples/gcp/terraform/compute-vms` creates a VM
with a startup script, service account and second disk, a managed group with an
autoscaler, and a disk restored from a snapshot.

In the default `auto` mode, Compute starts a container for each running VM when Docker is
reachable at stack startup. Set `compute.vm_containers` to `off` in `config.json` to run the
same API and state transitions without containers. Compute also runs in this mode when
Docker is unavailable.

The container uses the public image's mapped distribution image. COS stable uses Debian 12
as a container substitute. The boot disk is a named Docker volume at `/mnt/disks/boot` and
keeps its contents across stops and resets of the instance. Data disks attached at boot
mount under `/mnt/disks/DEVICE_NAME`. Snapshots capture a point-in-time tar of the disk
volume under the state directory. Disks restored from a snapshot, and disks created from
an image made from a snapshot or disk, inherit the source files. Disk capacity is stored
for readback.

Compute runs `startup-script` and a `startup-script-url` pointing to a local Cloud Storage
`gs://` object as root at boot. Output goes to serial port 1 and to Cloud Logging under
`gce_instance` when Logging is enabled. The container gets `GCE_METADATA_HOST` for its metadata
server. Requests with `Metadata-Flavor: Google` can read instance and project information,
metadata attributes, network interfaces and the attached service account's email, scopes and
local access token. Set instance metadata `enable-guest-attributes=TRUE` to write guest attributes
from inside the container and read them through Compute's API.

Set instance metadata `gcp-local-enable-ssh=true,block-project-ssh-keys=true` before
starting a VM with an external access config. Debian, Ubuntu and Alpine images can install OpenSSH on first boot if
needed. SSH authorizes users from instance `ssh-keys` metadata and listens on a Docker
loopback port. Discover the port and pass it to gcloud.

```sh
eval "$(stackyard gcp env)"
VM=local-vm
ZONE=europe-west1-b
container=$(docker ps -q --filter label=gcp-local.kind=compute-vm \
  --filter "label=gcp-local.compute-instance=$VM" --filter "label=gcp-local.compute-zone=$ZONE")
address=$(docker port "$container" 22/tcp)
CLOUDSDK_AUTH_DISABLE_CREDENTIALS=true gcloud compute ssh "gcpuser@$VM" --zone="$ZONE" --ssh-flag="-p ${address##*:}"
```

Ports 80, 443, 8080 and 8443 are published for VM backends. Use
`gcp-local-publish-ports` instance metadata for other workload ports.
OS Login, project-wide SSH keys, GPUs, live migration, sole tenancy and spot preemption
are outside the emulation.

Zonal and regional managed groups resize from Docker CPU samples, Cloud Monitoring
custom metrics and cron scaling schedules. The controller applies replica bounds,
cooldown, scale-in controls and autoscaler mode. Load balancing utilization and
predictive CPU settings are stored for readback. Proactive template updates roll
the group within the surge and unavailability budgets. Opportunistic updates apply
the new template to newly created instances. Scheduling and shielded-instance
settings are stored for readback.

## Load balancers

An Application Load Balancer is a set of Compute resources: a forwarding rule, a target HTTP or
HTTPS proxy, a URL map, and backend services and buckets. They're global for an external one, and
regional for an internal one (`INTERNAL_MANAGED`) or a regional external one (`EXTERNAL_MANAGED`).
gcp-local stores them, along with SSL certificates, SSL policies and health checks, and each
forwarding rule with a proxy gets a port of its own on localhost, from 9100 upwards, kept across
restarts. `stackyard gcp status` and the console list them.

The URL map supports host rules, longest-match path rules, and priority-ordered route rules.
Matches can use headers, query parameters and path templates such as `/{shop=*}/items/{item=**}`.
Actions include weighted splits, redirects, host and path rewrites, header changes, retries, CORS,
fault injection and request mirroring.

- Serverless network endpoint groups route to Cloud Run and Cloud Functions. A URL mask such as
  `/<service>` or `<service>.example.com` extracts the service name from the request.
- Backend buckets serve Cloud Storage objects with their website index and 404 pages.
- Global and regional backend services can send traffic to named ports on managed and unmanaged VM instance
  groups, and to endpoints in zonal `GCE_VM_IP_PORT` network endpoint groups. VM containers publish
  ports 80, 443, 8080 and 8443 on the host loopback. To publish other ports when a VM starts, set
  its `gcp-local-publish-ports` metadata to a comma-separated list. Use `PORT/udp` for UDP.
- HTTP, HTTPS, HTTP/2, TCP, SSL and gRPC health checks run on the Compute clock.
  The backend service's `getHealth` reports the state after the configured thresholds. Traffic goes
  to healthy endpoints when available and spreads across reachable endpoints when all are unhealthy.
  Serverless NEGs do not use health checks.
- Capacity scalers weight endpoint selection. A scaler of zero drains the backend.
  `ROUND_ROBIN`, `LEAST_REQUEST` and `RANDOM` control selection. Client IP, `GCLB` cookies,
  request headers and configured cookies support affinity with ring hash or Maglev. Backend
  limits use request counts per second and concurrent requests or connections. Utilization is
  estimated from in-flight work and healthy endpoint count. Traffic spills to groups with capacity.
  An HTTP request gets 503 when every candidate is full.

HTTPS proxies terminate TLS on their forwarding rule's listed port. They select
self-managed certificates or Certificate Manager map entries using SNI and apply the SSL policy's
minimum TLS version and configurable TLS 1.2 cipher suites. Managed certificates include their
configured DNS names and the corresponding `.localhost` names. To trust managed certificates,
add `lb-ca.pem` from the gcp-local state directory to your client's trust store. The file is created
on the first managed TLS handshake. For example, if your DNS name is `shop.example.com`, use
`curl --cacert <state-dir>/lb-ca.pem https://shop.example.com.localhost:9101/` once the CA is available.
Self-managed certificates use their own trust chain. Recreate self-managed certificates added
before TLS support so gcp-local can store their private keys. HTTP-to-HTTPS redirects for local hostnames
use the listed TLS port when the matching HTTPS forwarding rule can be identified.

Regional external and internal Application Load Balancers use the same URL map routing as global
ones. Regional managed forwarding rules require an active `REGIONAL_MANAGED_PROXY` subnet in the
rule's VPC and region. Regional internal rules also keep their subnet IP in the Compute API.
`stackyard gcp status` lists a host URL and a `host.docker.internal` URL on the same allocated port
for callers in VM, Cloud Run and GKE containers.

TCP and SSL target proxies forward streams to healthy backends. SSL proxies terminate frontend
TLS, and TCP and SSL proxies support the PROXY v1 header. Regional internal and external
passthrough rules forward TCP and UDP to instance groups or legacy target pools. The assigned
listener port maps to the first configured backend port if it falls outside the rule's port list
or range. `all_ports` preserves the listener port as the backend port. Passthrough uses local
sockets, so the backend sees the proxy's source address. Client IP, protocol and port affinity
use the connection's original client tuple. Traffic Director gRPC proxies store their URL map
references. An xDS server is outside the local implementation.

Internet IP and FQDN NEGs and hybrid IP NEGs reach origins from the host. Hybrid endpoints use
configured health checks. Cloud Armor enforces priority-ordered source IP and CEL rules on backend
services and edge policies on backend buckets, including redirect, throttle and rate-based ban.
The local region code is empty. Preconfigured WAF expressions evaluate false. Adaptive Protection
and threat intelligence are outside the local implementation.

IAP validates local Google identity tokens against the OAuth client ID, or against the IAP
resource audience when a client ID is omitted. Backend service IAM grants for
`roles/iap.httpsResourceAccessor` control access. The origin receives the authenticated user
headers and a locally signed IAP JWT. A missing or invalid token gets a 401 sign-in response.

Cloud CDN caches eligible backend service and bucket responses in memory. It applies cache key
settings, cache modes, TTLs, negative caching and signed URL and cookie keys. Hits include
`Age` and `Cache-Status`. URL map invalidations evict matching entries. Cache coalescing and
serve-while-stale settings are stored without enforcement. App Engine backends and Media CDN
are outside the local implementation.

The [Application Load Balancer example](examples/gcp/terraform/loadbalancer) includes Armor,
CDN and an IAP IAM grant. The [VM example](examples/gcp/terraform/loadbalancer-vm) configures
global HTTPS, regional internal HTTP, TCP proxy and passthrough listeners.

## Networks

Compute stores VPC networks, routes, addresses, peerings, firewalls and Cloud Routers with
NAT and BGP configuration. A new auto-mode network gets one subnetwork per available region
using [Google's published ranges](https://cloud.google.com/vpc/docs/subnets#ip-ranges).
Switching to custom mode keeps the subnetworks. Legacy networks use a single IPv4 range.
Subnetwork creation, updates and range expansion check primary and secondary ranges against
the local VPC and exchanged peering ranges. REST PATCH accepts empty arrays and null to clear
fields.

Google's Compute clients can read effective firewall rules for a network or VM interface.
Hierarchical firewall policies are evaluated from the organization down through folders.
Global and regional network policies follow the VPC's classic firewall enforcement setting.
Firewall rule evaluation here determines the rules and their order for the API response.

HA VPN, classic and external gateways, tunnels, Interconnects and VLAN attachments are
stored. HA VPN gateways get two interface addresses. A tunnel reports `ESTABLISHED` when a
matching local HA VPN tunnel peers back. Interconnect attachments expose their provisioning state
and partner pairing key. VPN, Interconnect, VPC routes, NAT and firewall settings do not
configure packet routing or filtering between containers.

A Shared VPC service project can create VMs on its host project's subnetworks.
With IAM enforcement enabled, VM creation requires `compute.subnetworks.use` on the host
subnetwork. Private Service Connect stores service attachments and endpoints, including Google
APIs bundles. Accepted service-attachment endpoints can relay TCP connections to the producer's
local internal load-balancer listener. Google APIs bundles and UDP PSC endpoints store their
configuration only. The [network Terraform example](examples/gcp/terraform/network) exercises
these control-plane resources alongside the existing VPC and peering configuration.

### Service Usage

The gateway serves Service Usage at `/service_usage/v1/` and consumer quotas at
`/service_usage/v1beta1/`. Service lists include the local API catalog, common Google APIs,
and each project's recorded service states. Projects start with Google's documented default
services. Enabling a service also enables its modeled dependencies. Disabling a service with
enabled dependents requires `disableDependentServices` and disables those dependents as well.
The API accepts `checkIfServiceHasUsage` without checking recent activity.

Consumer quota overrides are persisted and reflected in the quota metrics and limits API.
They do not rate-limit local requests. The [IAM Terraform example](examples/gcp/terraform/iam)
includes service enablement and a consumer quota override.

Set `"service_usage": {"enforce": true}` in the config to check project API state on supported
REST and gRPC request paths. Requests to a disabled service return `403 SERVICE_DISABLED`
with Google-style `ErrorInfo`. The setting defaults to false and is independent of IAM enforcement.

### Certificates, VPC Access connectors and service connection policies

The gateway serves three more networking APIs, with what's set on them stored and returned so
Terraform sees no drift:

- **Certificate Manager**: DNS authorizations, certificates, certificate maps and map entries. A DNS
  authorization's `dnsResourceRecord` is the CNAME Google would ask for (`_acme-challenge.DOMAIN.`).
  A Google-managed certificate is `ACTIVE` at once, as long as its DNS authorizations cover its
  domains; a self-managed one needs a private key that matches the certificate, and the key is never
  returned. Something in use (an authorization a certificate names, a certificate a map entry names,
  a map with entries) can't be deleted. Trust configs and issuance configs answer 501.
- **Serverless VPC Access**: connectors, with Google's rules for the name, a `/28` range or a
  subnetwork, machine types and scaling (instances 2 to 10, or the matching throughput), and two
  connectors can't share a range. They're `READY` at once and carry no traffic.
- **Network Connectivity**: service connection policies, one per network, service class and region.
  Other Network Connectivity resources answer 501.

`stackyard gcp terraform` points `certificate_manager_custom_endpoint`, `vpc_access_custom_endpoint`
and `network_connectivity_custom_endpoint` at them. Certificate maps aren't connected to load
balancers: a target HTTPS proxy still serves plain HTTP.

### API Keys

The gateway serves the API Keys API (v2) at `/apikeys/v2/`, where `gcp-local terraform` points
`apikeys_custom_endpoint`. Keys have restrictions, annotations and a key string shaped like Google's
(`AIza` and 35 characters), which only `GetKeyString` returns. Names carry the project number, as
Google's do. A deleted key can be undeleted and is listed with `show_deleted`; it isn't purged.
Keys aren't checked: requests to gcp-local's other APIs don't need one. `LookupKey` answers 501.

### Service Networking connections

Private services access connections (`google_service_networking_connection`) are served on the
gateway at `/service_networking/v1/`: create, list by network, update of the reserved ranges and
`deleteConnection`, each done at once. A network has one connection per service. No peering is added
to the VPC network, and Cloud SQL doesn't need one to start.

### Datastream

The gateway serves Datastream (v1) at `/datastream/v1/`, where `gcp-local terraform` points
`datastream_custom_endpoint`: private connections (`CREATED` at once), connection profiles and
streams. A stream is created `NOT_STARTED` (or `RUNNING` when asked) and moves between `RUNNING` and
`PAUSED` through an update of its state. Profiles and streams must name resources that exist, and a
profile or private connection something uses can't be deleted. Passwords in profiles are input-only,
as in Datastream. Nothing is replicated: a running stream moves no data. Routes, stream objects and
backfill jobs answer 501.

### OS Config patch deployments

The gateway serves OS Config patch deployments (v1) at `/os_config/v1/`, where `gcp-local terraform`
points `os_config_custom_endpoint`: create, get, list, update, delete, pause and resume. A deployment
needs an instance filter and a schedule. Nothing is patched: deployments never run, and patch jobs
answer 501.

## Secret Manager

Secrets and versions work as in Secret Manager, over gRPC and REST on port 9005. Beyond the basics:

- **Regional secrets** (`projects/P/locations/L/secrets/S`) are served by the same port, so a client or
  Terraform's `secret_manager_regional_custom_endpoint` pointed at it works. A regional secret has no
  replication policy; its ID is a separate namespace from global secrets'.
- **Project numbers**: names the API returns carry the project number
  (`projects/123456789012/secrets/s`), as Google's do. Requests take the ID or the number. To get IDs
  back, set `"secret_manager": {"project_ids": true}` in the config file. With `iam.enforce`, policies are
  matched on either form.
- **Notifications**: a secret with `topics` publishes to them in gcp-local's Pub/Sub (when it runs):
  `SECRET_CREATE`, `SECRET_UPDATE`, `SECRET_DELETE` (with `deleteType` `REQUESTED` or `EXPIRATION`),
  `SECRET_VERSION_ADD`, `_ENABLE`, `_DISABLE`, `_DESTROY` and `_DESTROY_SCHEDULED`, and `SECRET_ROTATE`.
  Attributes are Google's: `eventType`, `dataFormat` (`JSON_API_V1`), `secretId`, `timestamp`, and
  `versionId` on version events. The data is the JSON of the secret or version. A topic that doesn't
  exist is skipped without an error.
- **Rotation**: at `rotation.next_rotation_time` the secret publishes `SECRET_ROTATE`, then
  `next_rotation_time` moves to the next whole `rotation_period` after now. With no period the rotation
  happens once and `rotation` is cleared. Rotation needs a topic, and a period of at least an hour.
- **Expiry**: a secret is deleted at `expire_time` (or `ttl` after creation or update).
- **Delayed destruction**: with `version_destroy_ttl` (at least 24 hours), destroying a version
  disables it and sets `scheduled_destroy_time`; the version is destroyed then. Enabling it first
  cancels the destruction. (Google's API has no `DESTROY_SCHEDULED` state: the version reads `DISABLED`.)
- **List filters** on secrets and versions use Google's syntax: `name:`, `labels.k=v`, `create_time>`,
  `state:(ENABLED OR DISABLED)`, `NOT`, `-`, `AND`, `OR` (binding tighter than `AND`), parentheses, and
  `field:*` for "is set". There are no regular expressions, as in the REST API. With a filter,
  `total_size` is 0, as in Google's.

Everything timed runs on the service clock once a second (`Tick` in tests). Secret CMEK is stored
without checking the key.

## Service account keys, signing and workload identity federation

- **Google-managed keys**: each service account has an RSA key pair gcp-local keeps, listed by
  `keys.list` as `SYSTEM_MANAGED` (it can't be deleted or disabled and never rotates). Its public half
  is served by the gateway where Google serves it, so verifiers work with a certs URL pointed at the
  gateway: `/service_accounts/v1/jwk/EMAIL`, `/service_accounts/v1/metadata/x509/EMAIL` and
  `/robot/v1/metadata/x509/EMAIL`. Keys uploaded or made by `keys.create` are served too, until disabled.
- **IAM Credentials** on the gateway (`/iam_credentials/v1/projects/-/serviceAccounts/EMAIL:VERB`, also
  without enforcement): `generateAccessToken`, `signBlob` and `signJwt`. The last two sign with the
  account's system-managed key (RS256), so `signJwt` output checks out against the JWK above. They need
  `iam.serviceAccounts.signBlob` and `signJwt` when IAM is enforced (the Token Creator role). Delegation
  chains (`delegates`) answer 501.
- **Key upload** (`keys.upload`) takes an RSA public key in a PEM X.509 certificate. A JWT signed with the
  private half is accepted as the account.
- **Undelete**: deleting a service account keeps it for 30 days on the IAM clock. `serviceAccounts.undelete`
  takes its unique ID and restores the email and ID, not its keys or policy. The email can be reused
  meanwhile; then undelete fails with `ALREADY_EXISTS`.
- **Workload identity federation**: workload identity pools and providers
  (`projects/N/locations/global/workloadIdentityPools/...`, on the IAM port, so Terraform's
  `iam_beta_custom_endpoint` reaches them). OIDC providers (issuer and allowed audiences, with the issuer's
  keys from `jwks_json` or fetched from its `/.well-known/openid-configuration` over HTTP, local and private
  addresses included) and AWS providers (account ID) exchange tokens. SAML and X.509 providers are stored
  without evaluation. Attribute mappings and attribute conditions are CEL on `assertion`, `google` and
  `attribute`, with `extract` and the string functions. Deleted pools and providers can be undeleted for
  30 days. Pool and provider calls aren't permission-checked.
- **Token exchange**: the gateway serves `POST /sts/v1/token` (RFC 8693). Point a credential
  configuration's `token_url` at it. An OIDC token is verified against the provider, mapped, checked
  against the condition and exchanged for an access token that is the principal
  `principal://iam.googleapis.com/projects/N/locations/global/workloadIdentityPools/POOL/subject/SUBJECT`,
  and so a member of `principalSet://.../POOL/*`, `/group/G` and `/attribute.NAME/VALUE`. Policies can name
  any of these, and with `roles/iam.workloadIdentityUser` on a service account the token can call
  `generateAccessToken` for it.
- **AWS identities**: gcp-local never calls AWS. It sends the signed `GetCallerIdentity` request to the
  address in `AWS_ENDPOINT_URL_STS` or `AWS_ENDPOINT_URL` (aws-local's) and uses that answer, so aws-local
  checks the signature. With neither set, AWS exchanges are refused. An address under `amazonaws.com` is
  refused too.

## Enforcing IAM

By default gcp-local stores IAM policies and never checks them. To test that your bindings are right,
turn checking on in the config file:

```json
{ "iam": { "enforce": true } }
```

or start with `GCP_LOCAL_IAM_ENFORCE=1`; `stackyard gcp status` says which. Most services then check each
call against the policy of the resource and the ones above it (a key ring's for its keys, a Cloud Run
service's, the project's for everything):

- **Checked**: Cloud Storage, Pub/Sub, Secret Manager, Cloud KMS, Cloud Tasks, IAM, Cloud Run (the Admin
  API; invoking a service is checked as before), Cloud Run functions, Cloud Scheduler, Workflows,
  Eventarc, Memorystore for Redis, AlloyDB, Dataproc, GKE, Cloud Logging, Cloud Monitoring, Artifact
  Registry (the API; the Docker registry has its own sign-in), Compute Engine, Service Usage, Cloud DNS, BigQuery,
  Firestore, Datastore, Spanner and Bigtable, including the data planes: documents and entities,
  sessions and queries, rows, and BigQuery jobs with the tables they read and write.
- **Not checked**: the Cloud SQL Admin API (its connectors are checked as before), Cloud Run's v1
  endpoints (domain mappings, Knative services) and its source builds, the
  Firestore emulator's own endpoints (rules, event delivery), Cloud Billing, Certificate Manager,
  VPC Access, Network Connectivity, Vertex AI and the console.

**Where the permissions come from.** Google names a method's permission from its service, the kind of
resource and the verb: `google.cloud.run.v2.Services.GetService` needs `run.services.get`, `RunJob` needs
`run.jobs.run`, and `Create`, `Get`, `List`, `Update` and `Delete` are `create`, `get`, `list`, `update`
and `delete`. gcp-local derives the permission of each method of these services from its name the same
way (`pkg/gcp/iamcheck/derive.go`), and lists by hand only the methods that break the rule (`apis.go`),
such as Compute's `Insert` (`compute.instances.create`) or Cloud Scheduler's `ResumeJob`
(`cloudscheduler.jobs.enable`). A test checks every permission of every method the services register
against Google's role reference (`roles.json`), so a method with no real permission fails the build
until it has an entry. Pub/Sub, Secret Manager, Cloud KMS, Cloud Tasks and IAM keep their hand-written
tables, and the derivation covers the methods those leave out. Methods that need only a caller
(operations, `testIamPermissions`) are marked as such.

The data planes are mapped by hand because their methods aren't named for what they do. Firestore and
Datastore reads need `datastore.entities.get` or `list`; a commit needs `create`, `update` or `delete`
for what it writes. Spanner needs `spanner.sessions.create` for a session and `spanner.databases.select`,
`read` or `write` for statements, reads and commits (a read-only transaction needs
`beginReadOnlyTransaction`). Bigtable needs `bigtable.tables.readRows` or `mutateRows`. A BigQuery job
needs `bigquery.jobs.create`, `bigquery.tables.getData` on the tables a query, copy or extract reads, and
`bigquery.tables.updateData` on the ones a load, copy or query writes to. gcp-local finds a query's
tables by reading the names after `FROM` and `JOIN`, not by parsing the SQL: a table named any other way
isn't checked. Dataset access lists aren't evaluated for BigQuery; table and routine policies are.
The roles are Google's: for example `roles/run.developer`, `roles/datastore.user`,
`roles/spanner.databaseUser`, and `roles/bigquery.dataViewer` with `roles/bigquery.jobUser`.

**Acting as a service account.** Creating or updating a resource that runs as a service account needs
`iam.serviceAccounts.actAs` on that account (`roles/iam.serviceAccountUser`), on the account, its
project or above: Cloud Run services and jobs, functions, Compute instances and instance
templates, Cloud Tasks tasks and Cloud Scheduler jobs with an OIDC or OAuth token, Workflows, Pub/Sub
subscriptions that push with an OIDC token or export to BigQuery or Cloud Storage, Dataproc clusters,
GKE clusters and node pools, and Eventarc triggers. A caller without it gets `403` ("Permission
'iam.serviceAccounts.actAs' denied on service account ..."). Updates are checked whenever they carry
the account, as Cloud Run's are.

Callers say who they are with a bearer token:

- `gcp-local:user:ana@example.com` or `gcp-local:serviceAccount:ci@my-project.iam.gserviceaccount.com`:
  that principal, with no sign-in. `gcp-local:admin` passes every check, and so does `owner`, the
  Firebase emulators' token, which the Firebase CLI and Admin SDK send to local addresses.
- A token from IAM Credentials `generateAccessToken` for a service account, if the caller has the
  Token Creator role on it (served by the gateway; `stackyard gcp terraform` sets
  `iam_credentials_custom_endpoint`).
- A service account key file made while enforcement is on: its `token_uri` points at gcp-local, so
  Google's libraries sign in with it unchanged. Key files made before keep Google's URL.

From Go, `pkg/gcp/client` sends the token for you:

```go
sm, err := secretmanager.NewClient(ctx, ep.GRPCAs("secretmanager", "gcp-local:user:ana@example.com")...)
st, err := storage.NewClient(ctx, ep.RESTAs("storage", "gcp-local:serviceAccount:ci@my-project.iam.gserviceaccount.com")...)
```

Other languages send `Authorization: Bearer <token>` the way their client library allows (a static
access token, or a call credential on gRPC).

A call without a token is anonymous: only `allUsers` bindings let it in (a public bucket works), and
otherwise it's `401 UNAUTHENTICATED`, as is a token gcp-local doesn't know or that has expired. A caller
without the permission gets `403 PERMISSION_DENIED` in the service's own wording ("Permission
'secretmanager.versions.access' denied for resource ..."). Pub/Sub across projects is checked as
Google checks it: a subscription on another project's topic needs `pubsub.topics.attachSubscription`
on that topic. A bucket notification needs the bucket project's Cloud Storage service agent to hold
`pubsub.topics.publish` on its topic: without it, creating the notification fails with 403, and once
the grant is removed its notifications are dropped.

A new project's policy is empty, so the first grants come from `gcp-local:admin`. `stackyard gcp terraform`
runs as `gcp-local:admin`; to run it as a deployer account, set
`GCP_LOCAL_TERRAFORM_TOKEN=gcp-local:serviceAccount:deployer@my-project.iam.gserviceaccount.com`.
`stackyard gcp firebase` deploys as `gcp-local:admin`: the Firebase CLI sends `owner`, never its sign-in, to
local addresses. A workflow's connector steps (`googleapis.*`) call as the workflow's service account, so
it needs, say, `roles/pubsub.publisher` to publish; its `http.*` steps and BigQuery call gcp-local's other
services as `gcp-local:admin`. Cloud Tasks and Cloud
Scheduler call as Google does: a task or job with an `oauth_token` calls as that service account (so it
needs, say, `roles/pubsub.publisher` to publish), and one with an `oidc_token` or no token is refused
by gcp-local's APIs, which, like Google's, take only access tokens.

Project custom roles (`projects/PROJECT/roles/ROLE`) grant their included permissions. Disabled and
deleted roles grant no permissions. You can undelete a role for seven days on the IAM service clock.
IAM v1 also lists grantable roles and testable permissions from the local IAM catalog.

Conditional bindings require policy version 3. They can check the service clock with `request.time`,
match `resource.name` with `startsWith`, `endsWith` or `extract`, and check `resource.type` and
`resource.service`. Secret Manager condition names use project numbers. On `setIamPolicy`,
`api.getAttribute('iam.googleapis.com/modifiedGrantsByRole', [])` contains the roles whose grants
the request changes. Resource tags are unavailable, so `matchTag` and `matchTagId` return false.

IAM v2 deny policies attach to projects, folders and the organization (see
[Organization, folders and groups](#organization-folders-and-groups)), and the ones along a resource's
chain all apply. Matching deny rules take precedence over allow bindings and
honor principal and permission exceptions. User and service account principals, the public
principal set and `principalSet://goog/group/EMAIL` are evaluated. Other principal sets are stored
without evaluation. Denial conditions
support resource tag functions. Terraform manages custom roles, conditional bindings and deny
policies in the [iam-advanced example](examples/gcp/terraform/iam-advanced/).

Predefined roles are generated
from Google's role reference (`go run ./pkg/gcp/iamcheck/genroles` refreshes the catalog, which covers
the pages for every checked service).
`roles/owner` grants every local permission, `roles/viewer` grants the service viewer permissions
and project reads, and `roles/editor` also grants service writes except IAM policy changes, role
management and project changes. `testIamPermissions` applies the same allow, condition and deny
checks. With enforcement off, it returns all requested permissions.

With enforcement on, a subscription's dead-letter policy works only if the project's Pub/Sub service
agent (`service-PROJECT_NUMBER@gcp-sa-pubsub.iam.gserviceaccount.com`) holds `pubsub.topics.publish` on the
dead-letter topic (`roles/pubsub.publisher`) and `pubsub.subscriptions.consume` on the subscription
(`roles/pubsub.subscriber`). Without both, messages aren't forwarded and are delivered again, as Google
documents. With enforcement off, dead letters are forwarded without an identity.

Still not emulated: VPC Service Controls, organization policy constraints, and IAM conditions on resource
attributes beyond the ones above.

## Organization, folders and groups

gcp-local can have one organization, with folders under it, projects in the folders, and Cloud
Identity groups as IAM principals. Set the organization in the config file:

```json
{ "organization": { "id": "123456789012", "display_name": "example.com" } }
```

Without it there's no organization: folders can't be created, and a project's `parent` is stored as
sent, as before. The gateway (port 9000) serves:

- **Organizations** (Resource Manager v1 and v3): `get`, `search` (`domain:example.com`,
  `directoryCustomerId:...`), and the IAM policy methods. `google_organization` works.
- **Folders** (v2 and v3): create under the organization or another folder (up to 10 levels deep),
  `get`, `list`, `search`, `patch` of the display name, `move`, `delete`, `undelete`, and the IAM policy
  methods. Create, move, delete and undelete are operations that are done when they return. Display names
  are unique among siblings, 3 to 30 characters. A folder with a folder or an active project in it
  can't be deleted. Deleting is soft: the folder becomes `DELETE_REQUESTED` and `undelete` brings it back.
  gcp-local never purges it.
- **Projects**: create (v1 `parent: {"type": "folder", "id": "123"}`, v3 `parent: "folders/123"`) and v3
  `move`, `projects.search` and `list` by `parent`, v1 `list` with `parent.type` and `parent.id` filters,
  and v1 `getAncestry`. The parent is kept in the project's metadata. An update that doesn't name
  the parent keeps it. With an organization set, a parent that doesn't exist is refused.
- **Cloud Identity groups** (`cloudidentity.googleapis.com/v1`; the Terraform setting is
  `cloud_identity_custom_endpoint`): groups keyed by email, with memberships whose members are users,
  service accounts or other groups. `google_cloud_identity_group` and
  `google_cloud_identity_group_membership` work. Group search beyond `parent`, role changes and
  transitive membership searches aren't emulated, and the API isn't checked against IAM policies:
  Google gates it with Workspace admin roles.

Policies inherit as in Google Cloud. With [IAM enforcement](#enforcing-iam) on, a caller holds a
permission on a resource when a binding on the resource, its project, any folder above it or the
organization gives it, so a role granted on a folder reaches every project below it and none outside.
A `group:EMAIL` member matches a caller in the group directly or through nested groups. Deny policies
on any of those levels are checked first, and conditions work at every level. `testIamPermissions` on a
project counts the inherited grants. Folder and organization methods need `resourcemanager.folders.*`
or `resourcemanager.organizations.*` (`get`, `list`, `create`, `update`, `move`, `delete`,
`undelete`, `getIamPolicy`, `setIamPolicy`); creating a project under a parent needs
`resourcemanager.projects.create` on it, and moving one needs `resourcemanager.projects.move` on the
project and `resourcemanager.projects.create` on the destination.

Not emulated: organization policies (constraints), tags and tag bindings, liens, VPC Service
Controls, Essential Contacts and billing account hierarchy. The
[hierarchy example](examples/gcp/terraform/hierarchy/) applies, plans, imports and destroys folders,
a project in them, a group with a member, and folder and organization grants.

## Commands

```sh
stackyard gcp start                 # run every service, in the foreground
stackyard gcp stop                  # stop a running gcp-local; with none running, remove the
                                    # containers a killed one (SIGKILL) left, which `status` lists
stackyard gcp status                # whether it's running (exit 3 if not), and its settings
stackyard gcp env [--unset]         # variables for client libraries and gcloud: eval "$(stackyard gcp env)"
stackyard gcp pull [SERVICE...]     # fetch the Docker images services run, before first use
stackyard gcp config my-project     # set the default project
stackyard gcp reset [--project P]   # delete stored state, function images and leftover containers
                                # (while running: services restart for a moment; asks first)
stackyard gcp terraform …           # run Terraform against gcp-local
stackyard gcp tofu …                # run OpenTofu against gcp-local
stackyard gcp firebase …            # run the Firebase CLI against gcp-local
stackyard gcp snapshot save|restore|list|delete   # save a project's state, put it back
stackyard gcp mcp                   # serve gcp-local and aws-local to coding agents (stdio)
```

### Snapshots

```sh
stackyard gcp snapshot save after-seed       # the default project; --project P for another
stackyard gcp snapshot restore after-seed
stackyard gcp snapshot list
stackyard gcp snapshot delete after-seed
```

A snapshot is a copy of one project's state: its database, its Cloud Storage objects and the data of
the emulators and database servers (Spanner, Bigtable, Firestore, Datastore, BigQuery, Cloud SQL,
AlloyDB, Memorystore). It doesn't hold function images or the emulators' Docker images. Snapshots live
in `$GCP_LOCAL_HOME/snapshots/NAME/`. A snapshot belongs to the project it was saved from, so
`restore` always goes back into that project; `--project` only checks it. `restore` asks first when
it runs in a terminal; `--yes` skips that.

Both commands work while gcp-local runs, so a test suite can run `snapshot restore` between tests.
The running stack stops every service (each flushes its state and stops its containers), copies the
files, and starts again on the same ports in the same process. Clients lose their connections for
that moment, so call it between tests, not during one. With gcp-local stopped, the commands only
copy files.

### Coding agents

A running gcp-local serves coding agents over the Model Context Protocol at
`http://localhost:9099/mcp` (`port_base` + 99), and a running aws-local at
`http://localhost:4566/_aws-local/mcp`. `start` prints the address. Both serve the same tools, for
both clouds, so register one:

```sh
claude mcp add --transport http stackyard http://localhost:9099/mcp
```

The endpoint is up whenever that stack runs, and stays up while gcp-local restarts for a reset or a
snapshot. To reach the tools while neither stack runs (to see what's stored, or to reset), register
the stdio server instead: `claude mcp add stackyard -- stackyard gcp mcp` (or `stackyard aws mcp`). Most
tools take `cloud`, `gcp` or `aws`:

| Tool | gcp | aws |
|------|-----|-----|
| `status` | Whether it runs, the default project, each service's URL and health | Whether it runs, the default account and region, the endpoint, each service's health. Without `cloud`, both |
| `list_scopes` | Projects with state, and the default | Accounts with state, the default account and region. Always both, and works while stopped |
| `resources` | What a `project` holds (the console's summary), or one `section`, such as `Buckets` | How many resources each service holds in an `account` and `region`, or with `section` set to a service (`sqs`), its resources |
| `read_logs` | Cloud Logging entries, newest first, with a Cloud Logging `filter` | CloudWatch Logs events, newest first, across log groups or one `group`, with a filter pattern |
| `read_outbox` | An alert `policy`'s notifications | The [outbox](docs/aws-local.md#outbox): SES and SNS email, SMS and push, Cognito codes, by `service`, `kind` and `to` |
| `env` | What `stackyard gcp env` prints | What `stackyard aws env` prints |
| `reset` | Delete a project's state (a running gcp-local restarts for a moment) | Delete an account's state. aws-local has to be stopped first |
| `snapshot_save`, `snapshot_restore`, `snapshot_list` | As the commands above | None: aws-local has no snapshots |

From `stackyard aws mcp`, gcp-local's `reset` and snapshots work only while gcp-local runs.
`stackyard gcp mcp` does them while it's stopped too.

## Configuration

`~/.gcp-local/config.json`, created by `stackyard gcp config`:

```json
{
  "default_project": "my-project",
  "port_base": 9000,
  "state_dir": "/Users/you/.gcp-local",
  "services": { "functions": { "enabled": false } },
  "projects": { "my-project": { "number": "371272199218" } }
}
```

gcp-local makes up a project's number from its ID. `projects` sets the real one, for a config that
hardcodes it: in a default service account's email (`371272199218-compute@developer.gserviceaccount.com`),
a service agent's, or a `project_number` variable. `organization` gives the home an organization
(see [Organization, folders and groups](#organization-folders-and-groups)). Set a project's number before you use the project: whatever
already has the old number in it, such as a default account gcp-local created, keeps it until
`stackyard gcp reset --project my-project`.

Services take ports from `port_base` upwards, in the order of the table above, unless one sets its
own `port`. These variables override the file: `GCP_LOCAL_HOME` (where the config and state live),
`GCP_LOCAL_PORT_BASE` and `GCP_LOCAL_DEFAULT_PROJECT`. `GCP_LOCAL_FUNCTIONS_BUILDER` replaces
the buildpacks builder image, `GCP_LOCAL_FIRESTORE_IMAGE` the Firestore emulator image, `GCP_LOCAL_SPANNER_IMAGE` the
Spanner emulator image, and `GCP_LOCAL_BIGTABLE_IMAGE`, `GCP_LOCAL_DATASTORE_IMAGE` and
`GCP_LOCAL_BIGQUERY_IMAGE` the Bigtable, Datastore and BigQuery ones, and `GCP_LOCAL_DATABASE_IMAGE` the image
the Realtime Database emulator's jar runs in, and `GCP_LOCAL_AUTH_IMAGE` the Node.js image firebase-tools is installed
and the Auth emulator runs in.

## What's emulated

[BRIEF.md](BRIEF.md) lists, per service, what's built and what isn't. Anything not emulated answers
501 with the method and path, so a call never silently reaches real Google Cloud. The Google
provider's resources built on its DCL library (`google_firebaserules_ruleset`, `google_apikeys_key`
and others) get the same answer as a 400, because they retry a 501 until their 20-minute timeout.

## Development

```sh
go test ./...                                   # everything except Docker builds and the IaC acceptance test
STACKYARD_DOCKER_TESTS=1 go test ./...       # also real functions, services and every emulator (minutes)
STACKYARD_IAC_TESTS=1 go test ./cmd/...      # also every Terraform example, under Terraform and OpenTofu
```

The IaC acceptance test applies every example under `examples/` with the real providers, checks
that a second plan shows no changes and that imports match, then destroys it. It needs `terraform`
and `tofu` on your `PATH`. Examples run side by side: gcp-local's in four lanes (a stack each,
shared out between the installed tools), aws-local's twice as many as the machine has CPUs (at most 16) across both tools, each on its own instance
(`STACKYARD_IAC_WORKERS` changes that). With both tools installed it takes about 6 minutes for
each binary on a laptop, most of it the providers' own waits (the AWS provider waits 25 seconds
after creating an SQS queue, however fast the answer). `STACKYARD_IAC_SHARD=2/3` runs every third example from
the second, to spread them over machines. The
[Acceptance workflow](.github/workflows/acceptance.yml) runs it every night on the self-hosted
runners, and on pull requests that change the examples or the Terraform glue; run it from the
Actions tab for any other branch. It runs 8 of aws-local's examples at once there: the runners share
nodes, and 16 at once on a shared node ran it out of CPU and memory. Set `TEST_PORT_OFFSET` to run two copies of the suite
at once.

The repo builds three binaries from one module:

```
cmd/stackyard/gcp, cmd/stackyard/aws, cmd/stackyard/github   the three commands
pkg/gcp/                       gcp-local's services, its console API and its config (gcplocal)
pkg/aws/                       aws-local's services, edge, protocols and console API
pkg/github/                    github-local: the Actions service the runner talks to, expressions, workflows
pkg/local/                     what they share to run: server manager, run state, SQLite state
pkg/console/                   the console app they all serve, built from web/
pkg/containers, pkg/iac, pkg/seal   Docker, Terraform wrapping, sealing secrets at rest
examples/gcp/, examples/aws/   Terraform (and Firebase) examples, run by the acceptance tests
```
