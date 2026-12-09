# Claude Code in this repo

CLAUDE.md is a symlink to AGENTS.md, so notes only Claude Code can use live here.

## Project skills (`.claude/skills/`)

- `run-stack`: start gcp-local, aws-local or github-local from source and give the console URL. Use it
  the moment Andre asks to see or start the stack.
- `add-service`: the files to touch when adding a gcp or aws service, from the ones past services
  touched.
- `acceptance`: run the IaC acceptance test for what you changed, locally or on CI, and read the result.
- Linked from `~/.agents/skills` (local only): `golang-pro`, `golang-security`, `shadcn`.

## Agents (`.claude/agents/`)

- `acceptance-triage`: give it a failed Acceptance run id or a local log; it returns the failing
  example, the provider error, the request the stack got, and a command to reproduce it. Failed logs run
  to hundreds of KB, so don't read them in the main session.
- `api-fidelity`: give it one service; it compares what's built with the real API and the Terraform
  provider and returns the gaps, ranked. Use it to plan a BRIEF phase.

## Hooks (`.claude/hooks/`, registered in `.claude/settings.json`)

- `gofmt.sh` formats each Go file you edit.
- `test-ports.sh` refuses `go test` while something listens on that run's gcp-local test ports. Stop
  the leftover process it names; don't switch offsets to get around it.
- `acceptance-guard.sh` refuses an acceptance run that covers both binaries or has no `-timeout`.
- `console-dist.sh` refuses `gh pr create` when the branch changes `web/` but not `pkg/console/dist`.
  Run `npm run build` in `web/` and commit dist.
- `web-deps.sh` says at session start when `web/node_modules` is older than `package-lock.json`. Run
  `npm ci` in `web/` before web work.

A refusal names its reason. Fix the cause; don't reword the command to slip past the hook.

## The running stack

A running gcp-local serves MCP at `http://localhost:9099/mcp`, aws-local at
`http://localhost:4566/_aws-local/mcp` (README, "Coding agents"). With it registered as
`local-stack`, its `status`, `resources` and `read_logs` tools show what a test or a Terraform apply
left behind faster than reading state files.
