---
name: acceptance
description: Run the IaC acceptance test (Terraform and OpenTofu examples applied against gcp-local or aws-local) for the examples a change touches, locally or on CI, and read the result. Use after changing examples/, pkg/iac, a cmd/*/terraform*.go file, or a service a Terraform provider calls.
---

# Run the acceptance test

Each example, under each installed tool: `apply`, a second `plan` with no changes, imports match,
`destroy` leaves nothing. Needs `terraform` and/or `tofu` on `PATH`. Rules: `.claude/rules/acceptance.md`.

## 1. Pick what to run

Only the examples the change can affect. A service change: that service's examples. Terraform glue
(`pkg/iac`, `cmd/*/terraform.go`): a few examples of different services, then CI for the rest.

## 2. Run locally, one binary per command

```sh
# gcp-local: TEST_EXAMPLES names example directories under examples/gcp/terraform
TEST_EXAMPLES=storage,pubsub STACKYARD_IAC_TESTS=1 \
  go test -count=1 -timeout 30m -run '^TestIaCAcceptance$' ./cmd/stackyard/gcp

# aws-local: pick examples with -run (tool, then example directory)
STACKYARD_IAC_TESTS=1 \
  go test -count=1 -timeout 30m -run '^TestIaCAcceptance$/^terraform$/^(messaging|s3)$' ./cmd/stackyard/aws
```

- Add `-v` to see each Terraform command and its time.
- Another copy already running: add `TEST_PORT_OFFSET=<n>`.
- Examples that need Docker run only with `STACKYARD_DOCKER_TESTS=1`, and under Terraform only.
- Run it in the background and wait for the notification; don't poll.

## 3. Read the result

- A gcp-local example that fails skips the rest of its lane. Check every example you meant to run
  appears as `PASS`, not just that the run ended.
- A second plan with changes means a field isn't read back as written: store it as sent.
- An import mismatch names the attribute; compare with what `apply` sent.

## 4. On CI

```sh
gh workflow run acceptance.yml --ref "$(git branch --show-current)"
gh run list --workflow acceptance.yml --limit 3
```

Pull requests that touch examples or the Terraform glue run it on their own. A failed run: hand
the run id to the `acceptance-triage` agent and act on its summary, rather than reading the log here.
