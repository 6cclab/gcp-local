---
paths:
  - "examples/**"
  - "pkg/iac/**"
  - "cmd/*/terraform*.go"
  - ".github/workflows/acceptance.yml"
---
# IaC acceptance

The bar, per example, under both Terraform and OpenTofu, with the real Google and AWS providers:
`apply` creates everything, a second `plan` shows no changes, imports match, `destroy` leaves nothing.

- **Where.** `TestIaCAcceptance` in `cmd/stackyard/gcp/terraform_test.go` and
  `cmd/stackyard/aws/terraform_test.go`; one `terraform_<service>_test.go` per example for its checks.
  Examples live in `examples/gcp/terraform/<name>` and `examples/aws/terraform/<name>`.
- **Run one binary at a time, with `-timeout`.** Both binaries at once overloaded a laptop, and Go's
  default 10-minute timeout killed runs and left stacks running. The `acceptance-guard` hook refuses
  either.
- **Run only what you touched.** gcp-local: `TEST_EXAMPLES=storage,pubsub STACKYARD_IAC_TESTS=1 go
  test -timeout 30m -run '^TestIaCAcceptance$' ./cmd/stackyard/gcp`. aws-local:
  `STACKYARD_IAC_TESTS=1 go test -timeout 30m -run '^TestIaCAcceptance$/^terraform$/^messaging$' ./cmd/stackyard/aws`.
- **Parallelism.** gcp-local runs four lanes (a stack each); aws-local runs `min(16, 2 × CPUs)`
  examples at once across both tools. `STACKYARD_IAC_WORKERS` overrides; `STACKYARD_IAC_SHARD=2/3`
  runs every third example from the second.
- **A failing gcp-local example skips the rest of its lane.** A local pass on a lane that failed early
  hasn't run the later examples (PR #99). Read the whole output before calling it green.
- **Where time goes:** the providers' own waits (an SQS queue: six reads 5 s apart after creating it). A
  slow example usually means a resource the provider waits on, not a slow emulator. Prefer attributes
  over separate policy resources in examples where the provider allows it (PR #99, messaging example).
- **CI.** `.github/workflows/acceptance.yml`: nightly on main, on demand
  (`gh workflow run acceptance.yml --ref <branch>`), and on pull requests that change examples,
  `cmd/*/terraform*.go`, `pkg/iac` or the workflow. Self-hosted runners (label `6cclab`), Linux:
  `<account>.localhost` needs an `/etc/hosts` line there. Hand a failed run to the
  `acceptance-triage` agent rather than reading its log here.
