---
name: add-service
description: Add a new emulated service to gcp-local or aws-local, or a new API to an existing one, and wire it into start, env, Terraform, the console, the acceptance test and the docs. Use when asked to emulate a Google Cloud or AWS service that isn't built yet.
---

# Add a service

Taken from the files Vertex AI (`git show --stat df28a57`) and S3 Tables (`b3774bf`, docs in
`8573ba7`) touched. Read BRIEF.md's phase for the service first, if there is one, and check the scope
with Andre: some services are on the roadmap only.

Before writing handlers, consider the `api-fidelity` agent for the list of methods and fields the
Terraform provider and client libraries actually call.

## gcp-local

1. `pkg/gcp/<service>/`: the service. Take `now func() time.Time` in its constructor; keep state
   under the project's state dir (SQLite through `pkg/local`). gRPC APIs get REST through
   `pkg/gcp/rest` transcoding.
2. `pkg/gcp/gcplocal/config.go`: append the name to the **end** of `ServiceNames` (the port is
   `port_base` + position; inserting moves every later port). Add any config block it needs, and a test
   in `config_test.go`.
3. `cmd/stackyard/gcp/start.go`: build the handler and add it to the `handlers` map, usually
   `enforce.wrap(h)` (or `enforce.usageOnly(h, "<api>", true)` where IAM checks only usage). The loop
   after it wraps every handler in `NotEmulatedFinal` and `OneVersion`, and registers it; status and run
   state need nothing more.
4. `pkg/gcp/gcplocal/runstate.go`: `emulatorHostEnv` if client libraries read an `*_EMULATOR_HOST`
   variable, and `gcloudAPIs` for gcloud's `api_endpoint_overrides`.
5. `pkg/iac/terraform.go`: the provider's `<api>_custom_endpoint` → `{"<service>", "<base path>"}`.
6. Console: add the resource collections to `pkg/gcp/console/collections.txt`, run
   `go run ./pkg/gcp/console/gencatalog`, commit `catalog.json`.
7. Tests: unit tests in the package with a stepped clock; an e2e test in `cmd/stackyard/gcp` if it
   needs the binary.
8. Acceptance: `examples/gcp/terraform/<name>/main.tf` and an entry in `examples`
   (`cmd/stackyard/gcp/terraform_test.go`), or a `terraform_<name>_test.go` whose `init` adds to it, with
   resource count, imports and `leftURL`. Run it: `/acceptance`.
9. Docs: a README section (and the service list at the top, and the port table under "Start" if the
   port prints there), its BRIEF.md phase with built and not built.

## aws-local

1. `pkg/aws/<service>/`: the service, opened with a state dir and the stack's clock.
2. `pkg/aws/stack/<service>.go`: `init()` calls `register("<name>", <order>, open)`. The opener calls
   `s.Add(name, table, handler, targetPrefix)`, and `s.OnClose`, `s.OnTick`, `s.Provide` as needed
   (`pkg/aws/stack/kms.go` is a short example). The order number opens it after the services it
   sends to.
3. `pkg/aws/stack/iam_enforcement.go`: add the service to the error-code switch for its protocol
   (`AccessDeniedException` for JSON APIs).
4. Console: `pkg/aws/console/gencatalog/main.go` (name, title, model, API version) and
   `pkg/aws/console/types.txt`, then `go run ./pkg/aws/console/gencatalog`.
5. Tests: `pkg/aws/awstest` runs the edge in-process with SDK clients; step `awstest.Clock`.
6. Acceptance: `examples/aws/terraform/<name>/` and `cmd/stackyard/aws/terraform_<name>_test.go` whose
   `init` appends to `awsExamples`. Run it: `/acceptance`.
7. Docs: `docs/aws-local.md` (service section and the list at the top), README's aws-local
   paragraph if the list there names services.

## Then

`gofmt -l cmd pkg`, `go vet ./...`, `go test ./...`, the acceptance examples you added, and
`npm run build` in `web/` only if the console's own code changed (the catalogs are read at run time).
