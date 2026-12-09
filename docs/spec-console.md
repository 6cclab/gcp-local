# Console: a management UI for gcp-local

Status: built (Phase 23 in BRIEF.md). Design: studio project `local-stack`, page Screens (file `Console`).

## Goal

Browse, create, edit and delete the resources of every emulated service from a browser, and run the
actions people test by hand (upload an object, publish and pull messages, add a secret version, run a
job, invoke a function, query logs), without breaking the Terraform workflow gcp-local is built for.

It replaced the read-only dashboard (`pkg/dashboard`) at the same address,
`http://localhost:9000/_gcp-local/`.

## Architecture

A single-page app talking to an API, both served by the gateway (port 9000), so the browser stays on
one origin.

```
browser ── /_gcp-local/            SPA (static files embedded in the binary)
        ── /_gcp-local/api/v1/...  console API (gateway)
              ├── services, projects, catalog, terraform, metrics, summary, locations, logs
              └── proxy/<service>/...  ──>  the service's own GCP REST API (unchanged)
```

- **Resource reads and writes go through the GCP APIs gcp-local already serves.** The console API
  proxies `/_gcp-local/api/v1/proxy/<service>/<path>` to that service's port, so create, patch and
  delete run the same code Terraform and the client libraries use: no second implementation of any
  rule, and nothing the UI does can put a resource in a state the API couldn't.
- **The API adds only what GCP's APIs don't have:**
  - `GET services`: name, port, URL and status of each running service (from the run state and each
    server's health endpoint, as `stackyard gcp status` does).
  - `GET projects`: the projects that have state, and the default one.
  - `GET clouds`: the consoles (`gcp`, `aws`, `github`), for the top bar's Cloud menu and the picker page,
    leaving out one that isn't running and isn't turned on (`stackyard config clouds`):
    `name`, `title`, `current` (the console that answered), `running`, `url` and `command` (what
    starts it). A running cloud also has `scopes`, where its console can open: for this console, its
    own list (GCP's `projects` and `default`, AWS's `accounts`, `defaultAccount` and
    `defaultRegion`); for the other, what that console's `api/v1/projects` or `api/v1/accounts`
    answers. The other cloud counts as running when its health endpoint answers with the pid in its
    run state. `scopes` is left out when the cloud isn't running or its list can't be read
    (`pkg/console/clouds.go`).
  - `GET projects/P/summary`: what each service holds for a project, with the facts its API
    doesn't return (a subscription's backlog, a trigger's deliveries, a SQL instance's address): the
    old dashboard's data as JSON. The overview's resource counts come from it.
  - `GET projects/P/locations`: the locations the project's resources are in, read from the
    summary. Lists that take a location ask each one, since not every API accepts `-`.
  - `GET build-log?function=NAME`, `GET task-log?task=NAME`: a function's build output, a job
    task's output.
  - `GET metrics`: the containers gcp-local started, with memory from `docker stats --no-stream`,
    and the state directory's size, with its size at start, sampled every 15 seconds since start
    (a day at most) for the sparklines. The overview's errors card needs no endpoint: it counts `severity>=ERROR` entries
    through the Logging API.
  - `GET catalog`: every resource type the UI can manage, per service: its list, get, create,
    patch, update and delete methods with their HTTP bindings, its parent type, and the schemas of
    its fields with their docs. Generated from Google's discovery documents (`go run
    ./pkg/gcp/console/gencatalog`, which ship with `google.golang.org/api`) for every service, kept to
    the collections in `pkg/gcp/console/collections.txt`: the ones gcp-local serves, checked by
    `TestConsoleCatalogListsAreServed` against a running stack. The discovery documents have the
    field docs the proto descriptors lack, and one source serves every API, hand-written or not.
  - `GET terraform`: which resources Terraform manages, with their address
    (`google_pubsub_subscription.fulfilment`) and config directory. `stackyard gcp terraform` and
    `tofu` record each directory they run in (`~/.gcp-local/terraform-dirs.json`); the API reads
    `gcp-local.tfstate` in each and matches resources by their GCP id.
  - Invoking needs no endpoint of its own: an event goes, through the proxy, to the function's
    event endpoint (`/_eventarc/NAME` on the functions port) as the Pub/Sub push gcp-local's
    Eventarc plumbing receives, so the function gets the CloudEvent a real delivery makes and nothing
    is published. That endpoint now returns the function's own status in
    `X-Local-Stack-Function-Status`. An HTTP call goes to the function's or service's URL.
- **SPA**: React and TypeScript, built with Vite into `pkg/console/dist`, embedded with `go:embed` in
  `pkg/console`. Lucide icons, Inter and JetBrains Mono, as the design. No other UI framework.

## Screens

As drawn in the studio, one route each:

1. **Overview** (`/`): three stat cards with sparklines over 15 minutes, an hour or since start:
   errors in logs (with the top source; opens Logs filtered to them), containers running and their
   memory, state on disk (the state directory is configurable, so the card doesn't name it). Services with port, status and resource counts (all, and from Terraform),
   problems first; containers by memory; recent log entries.
2. **Resource list** (`/projects/P/<service>/<type>`): a table of the type's resources from the
   catalog's list method, with `tf` marks; a create form for curated types, otherwise "Create"
   opens the generic editor with a template from the schema.
3. **Resource** (`/projects/P/<service>/<type>/<id>`): fields edited in place, JSON, activity (log
   entries about it); curated actions per type (below); a banner when Terraform manages it.
4. **Generic editor**: the resource as JSON, validated against the catalog schema, with field docs
   beside it. Every type without a curated form uses it.
5. **Terraform warning**: before saving a Terraform-managed resource, what the next apply resets and
   the HCL change that would keep it.
6. **Invoke** (functions and Cloud Run services): send an event or request, see the result, the
   call's log entries and recent calls.
7. **Logs** (`/projects/P/logs`): Logging filter, entries, one entry's JSON.
8. **Projects and accounts** (the console root): the picker page. It lists the projects and accounts
   from `GET clouds` with a search box; an AWS account opens in its console's default region. A
   cloud that isn't running shows its start command, and the page reloads the list when the window
   regains focus. The top bar's Cloud menu opens the other cloud's default project or account
   (its root if `scopes` is missing) and links here, as the logo does.

Curated forms and actions, first round: Cloud Storage (buckets; objects: browse, upload, download,
delete), Pub/Sub (publish, pull, ack), Secret Manager (add and read versions), Cloud Run jobs (run,
executions), Cloud Run functions and services (invoke), Firestore (documents).

## Everything today's dashboard shows

The console replaces `pkg/dashboard`, so each of its views must have a home before the old one goes:

| Today | In the console |
|---|---|
| Project page sections: Cloud Storage, Pub/Sub, Secret Manager, Service accounts, Cloud Run functions, Firestore, Bigtable, Datastore, Cloud Run services and jobs, Cloud Logging, Cloud Monitoring, Memorystore for Redis, Cloud SQL, Eventarc, Cloud DNS, Spanner, Cloud Tasks, Artifact Registry, Cloud KMS, Cloud Scheduler | Resource lists per service, from the catalog, with the same columns where the old section had extra facts (a function's build state, a SQL instance's port, a trigger's delivery count) |
| Load balancers (forwarding rule and local URL) | Compute Engine forwarding rules list, with the local URL column |
| Bucket page (objects, download links) | Cloud Storage objects view |
| Logs page | Logs |
| Build log, task log | A function's and a job execution's activity tab |

## Tests

At the lowest level that catches each bug (`rules/testing.md`):

- **Go unit tests**: catalog building from descriptors and discovery docs; Terraform state matching;
  the proxy's path mapping; the invoke action. Against the real services in-process where they touch
  them.
- **SPA unit tests** (Vitest): pure logic only: catalog to table columns, schema validation, the
  Terraform diff and HCL snippet, filter building.
- **Browser tests** (Playwright, against a real `stackyard gcp start`): one per core flow, checking the
  parts are wired together: open a resource list and a resource; edit and save through the generic
  editor, including the Terraform warning; create a bucket and upload an object; invoke a function and
  see its log entry. Waits are on what appears, never on time.

## Decisions

1. **Committed build.** The build is committed (`pkg/console/dist`), so `go build` and `go install`
   work with no Node. Rebuild with `npm run build` in `web/` after changing the app.
2. **Write access.** The console is unauthenticated, like every gcp-local API. Services listen on
   `localhost` unless the config sets another address; anyone who can reach the gateway can then
   change resources. The README says so.
