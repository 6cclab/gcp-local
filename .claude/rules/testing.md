---
paths:
  - "**/*_test.go"
  - "web/src/**/*.test.ts"
  - "web/e2e/**"
---
# Tests in this repo

On top of `~/.claude/rules/testing.md`. What this repo already has, so you don't build it again:

| Need | Use |
|---|---|
| aws-local services in-process, behind a real edge, with SDK clients | `pkg/aws/awstest` (`New`, and `Clock` with `Advance`) |
| A fake Docker runtime | `pkg/containers/containerstest` |
| Terraform import blocks, parsing `show` output | `pkg/iac/iactest` |
| A REST client for a gcp service | `pkg/gcp/rest/resttest` |
| Lambda, EKS, registry fakes | `pkg/aws/lambda/lambdatest`, `pkg/aws/eks/ekstest`, `pkg/registry/registrytest` |
| A whole gcp-local binary on its own home and ports | `stack` in `cmd/stackyard/gcp/e2e_helpers_test.go` |

- **Clocks.** Pass the service a `now func() time.Time` and step it. gcp packages each define a
  small clock type in their tests (`pkg/gcp/kms/service_test.go`); aws uses `awstest.Clock`.
- **Ports.** gcp-local tests take `testPortBase(slot)`: 20000 + 1000 × `TEST_PORT_OFFSET` + 200 per slot
  (offsets 45 to 54 use 10000 and up). aws-local tests take free ports (`AWS_LOCAL_PORT=0`). Playwright
  uses 40000 + 1000 × offset, aws-local 800 above that, github-local 900 above
  (`web/e2e/setup.ts`). A stack left running from an earlier test holds those ports: stop it
  (`lsof -nP -iTCP -sTCP:LISTEN`) rather than moving to another offset and leaving it.
- **Gated tests.** A test that needs Docker starts with
  `if os.Getenv("STACKYARD_DOCKER_TESTS") != "1" { t.Skip(...) }` and lives in `*_docker_test.go`. Run
  it with `-run` and a `-timeout`, not the whole package.
- **Acceptance.** Run it only when the change touches examples, `pkg/iac`, a `terraform*.go`
  file, or what a provider calls. One binary per run. gcp-local: `TEST_EXAMPLES=a,b` picks examples;
  aws-local: `-run '^TestIaCAcceptance$/^terraform$/^messaging$'`. Details in `acceptance.md`.
- **Web.** Vitest files sit beside their module in `web/src/lib/*.test.ts`. A rule that lives inside a
  component moves into `web/src/lib/` and is tested there. Playwright's global setup builds all three
  binaries and starts real stacks, so run one spec at a time while working
  (`npx playwright test e2e/aws.spec.ts`) and the whole suite once at the end.
- **Two copies of one suite need two offsets.** Go and Playwright ranges don't overlap, but two Go
  runs, or two Playwright runs, on one offset do; give each its own `TEST_PORT_OFFSET`.
