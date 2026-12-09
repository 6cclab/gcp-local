# github-local

GitHub Actions workflows on your machine. github-local stands in for GitHub's Actions service, and
GitHub's own runner (the `ghcr.io/actions/actions-runner` image) runs each job in Docker. A job runs
the way it would on a self-hosted runner: the runner evaluates the steps' expressions, runs the
scripts, and reports each step and the job's result.

It's a development tool, and it's early. A typical workflow runs (`actions/checkout`, `setup-*` actions,
local actions, `run:` steps), but caching, artifacts, matrices and service containers don't yet. See
[What runs](#what-runs).

## Install

github-local is part of stackyard: install it as [the README](../README.md#install) says, then
turn GitHub on:

```sh
curl -fsSL https://raw.githubusercontent.com/6cclab/stackyard/main/install.sh | sh
stackyard config clouds gcp,github     # or just github
```

`stackyard github start` also starts it without turning it on. You need Docker. The runner image
is about 1.8 GB, and Docker pulls it the first time a job runs.

## Start

```sh
stackyard github start
```

```
github-local is running (pid 4242). Press Ctrl+C to stop.

  Console  http://localhost:9900/_github-local/
  API      http://localhost:9900/_github-local/api/v1/
  Runners  http://host.docker.internal:54212 (from containers)
  Image    ghcr.io/actions/actions-runner:2.338.2

To run a repository's workflows, run `stackyard github run` in it.
State: /Users/you/.github-local
```

`stackyard github status` shows whether it's running and its settings, and exits with status 3 when it
isn't running. `stackyard github stop` stops it, and the runner containers of any job still running.

## Run a repository's workflows

In a repository with workflows in `.github/workflows`:

```sh
stackyard github run
```

That runs the workflows a push to the current branch would start, and prints their jobs' logs as
they run:

```
Run 1: .github/workflows/ci.yml, on push for refs/heads/main
[build] Starting a runner (ghcr.io/actions/actions-runner:2.338.2)
[build] ▸ Run make
[build] ...
[build] Job succeeded
[test] Starting a runner (ghcr.io/actions/actions-runner:2.338.2)
[test] ▸ Run make test
[test] ...
[test] Job succeeded
Run 1 succeeded
```

It exits with status 0 when every run succeeded, and 1 otherwise.

- `--event workflow_dispatch` runs the workflows you can start by hand. Give their inputs with
  `--input name=value` (once per input). Required inputs and `choice` options are checked before
  anything runs.
- `--workflow ci.yml` runs only that workflow (its file name or its `name:`).
- `--ref feature/x` runs for another branch than the current one.
- `stackyard github run path/to/repo` runs another directory's workflows.

Ctrl-C cancels the runs and keeps printing until they've stopped. Press it again to stop following;
the runs still stop.

The repository is `owner/name` from the `origin` remote (or `local/<directory>` without one), the
commit is `HEAD`, and the actor is `local`. `actions/checkout` checks out that commit from your local
repository, so commit a change before you run it: uncommitted changes aren't in the job's workspace.

## The console

`http://localhost:9500/` is the console for every cloud when you use `stackyard start` (or
`stackyard console`); github-local's own address is `http://localhost:9900/_github-local/`. It's
the same console as gcp-local's and aws-local's, with GitHub in its cloud menu and on its first
page. Its pages:

- **Runs** lists every run, newest first, for all repositories or one. Run workflow opens a dialog:
  give the repository's folder, pick `push` or `workflow_dispatch`, a workflow and a branch, and fill
  in the workflow's inputs. It says so before anything starts when the folder isn't a git repository,
  or the workflow uses something github-local can't run yet.
- **A run** shows its jobs, and the chosen job's steps. A step opens to its log, and the step that's
  running, failed or was cancelled opens by itself. The page follows the run while it runs, and an
  open log follows its newest line unless you scroll up. Cancel run stops the run while it runs.
  Once it's finished, Re-run starts the same workflow again at the same commit, with the same inputs.

## What runs

Supported:

- `push` (with `branches`, `branches-ignore`, `tags` and `tags-ignore` filters) and `workflow_dispatch`
  (with inputs and their defaults).
- Jobs in the order `needs` gives them, each in its own runner container. A failed job skips the jobs
  that need it, unless their `if:` uses `failure()`, `always()` or `!cancelled()`. A job's `if:` can be
  any expression over the `github`, `needs` and `inputs` contexts.
- `strategy.matrix`, with `include` and `exclude`, `fail-fast`, `max-parallel` and job-level
  `continue-on-error`; see [Matrices](#matrices).
- `run:` steps, with `name`, `id`, `if`, `env`, `shell`, `working-directory`, `continue-on-error` and
  `timeout-minutes`, and expressions anywhere the runner evaluates them.
- Steps that use an action: `owner/repo@ref` and `owner/repo/path@ref` from github.com (JavaScript and
  composite actions), and `./path` actions in the repository. github-local downloads each action from
  github.com the first time a job uses it and keeps it under `~/.github-local/actions`, so it works
  offline afterwards.
- `actions/checkout`: github-local serves your local repository over git, at the address the job's
  `github.server_url` points to, and checkout fetches the run's commit from it.
- Workflow and job `env`, `defaults.run`, step outputs (`$GITHUB_OUTPUT`), job `outputs` and the
  `needs` context.

Not yet, and refused with a message that names it:

- Docker container actions (`uses: docker://…`).
- `container`, `services`, and reusable workflows (`jobs.<id>.uses`).
- `hashFiles()` in what github-local evaluates (a job's `if:`, `name`, `runs-on` and `strategy`). In
  steps it works, since the runner evaluates them.

Not emulated: `pull_request` and other events, `schedule`, secrets and `vars`, `GITHUB_TOKEN` calls to
the GitHub API, OIDC tokens, and concurrency groups.

- Caches: `actions/cache` and the `cache:` option of the `setup-*` actions warn that the cache service
  isn't available and go on without one, so the job still succeeds.
- Artifacts: `actions/upload-artifact` and `download-artifact` fail, since there's no artifact service
  yet.

### Matrices

A job with `strategy.matrix` runs once for each combination of its values, as on GitHub: the first key
varies slowest, `exclude` entries remove the combinations they match in part, and then each `include`
entry is added to every combination whose original values it doesn't change, or becomes a combination
of its own. A matrix can make up to 256 jobs.

- Each job gets its `matrix` and `strategy` contexts, and `runs-on: ${{ matrix.os }}` picks its image.
- It's named after its job with its values: `test (ubuntu-latest, 20)`. A `name:` that uses the matrix
  (`Node ${{ matrix.node }}`) is the name as written; one that doesn't gets the values after it. GitHub's
  docs don't say how it names these, so a name can differ from the one GitHub shows.
- A matrix is made when the jobs it `needs` have finished, so it can come from their outputs:
  `matrix: ${{ fromJSON(needs.plan.outputs.matrix) }}`.
- `fail-fast` (on unless set to false) cancels the matrix's other jobs when one fails: those that haven't
  started never do, and running ones are cancelled by their runner. A job with `continue-on-error: true`
  that fails doesn't count: it doesn't cancel the others or fail the run. The jobs that need it see
  `success` (GitHub's docs don't say what they see).
- `max-parallel` caps how many of its jobs run at once. Without it they all start together, each with
  its own runner container.
- A job that needs a matrix waits for all of its jobs. Its `needs.<id>.result` is `failure` if any of
  them failed, and its outputs are those of the last job to finish, as on GitHub.

### Runs after a restart

github-local keeps the newest 100 finished runs, with their logs, in `~/.github-local/runs`, so they're
still there after a restart. A run that was still going when github-local stopped shows as cancelled.

## Configuration

`~/.github-local/config.json` (or `$GITHUB_LOCAL_HOME/config.json`):

```json
{
  "port": 9900,
  "runners": {
    "ubuntu-latest": "ghcr.io/actions/actions-runner:2.338.2"
  }
}
```

- `port`: where the API listens (also `GITHUB_LOCAL_PORT`). 0 picks a free port.
- `runners`: the image for a `runs-on` label. A job runs in the image of the first of its labels listed
  here, and in GitHub's runner image otherwise. That image is Ubuntu 24.04 with git, curl and the
  runner, not the full set of tools on GitHub's hosted `ubuntu-latest`, so a job that needs more tools
  needs an image that has them. An image has to have the runner at `/home/runner/run.sh`.

## How it works

`stackyard github start` serves two listeners: the API on `localhost`, and the endpoints runners call, on
an address containers reach as `host.docker.internal` (loopback with Docker Desktop and OrbStack, the
Docker bridge's gateway on Linux). For each job that's ready, it starts a container of the runner
image with `run.sh --jitconfig`: a just-in-time config, as GitHub gives to ephemeral runners, so the
runner needs no registration. The runner then takes its one job and reports to github-local as it
would to GitHub: the job message from the run service, step status and logs to the Results service,
and live log lines over a websocket. It exits after the job.

Cancelling a run sends each running job's runner GitHub's cancellation message. The runner stops the
step that's running, still runs post steps and steps with `if: always()`, and reports the job
cancelled. Jobs that haven't started don't start. If a runner hasn't finished 5½ minutes later (the
5 minutes GitHub gives it, and a little more), github-local stops its container.

## API

Under `http://localhost:9900/_github-local/api/v1/`:

| Call | Does |
|---|---|
| `POST runs` | Starts the workflows an event triggers: `{"dir": "/abs/path", "event": "push", "workflow": "ci.yml", "ref": "main", "inputs": {}}`. `dir` is required. |
| `GET runs` | Lists runs, newest first: `{"total_count": n, "workflow_runs": [...]}`. |
| `GET runs/{id}` | One run, with its jobs and their steps. |
| `POST runs/{id}/cancel` | Cancels a run (202), as described in How it works. A run that's already finished is a 409. |
| `GET runs/{id}/events` | The run's events as JSON lines (`line`, `step`, `job`, `run`), following the run until it finishes. `?from=N` skips the first N. |
| `GET repositories` | The repositories that have runs, the one run most recently first: `{"repositories": [{"name", "dir", "runs"}]}`. |
| `GET workflows?dir=/abs/path` | A repository's name, branch and workflows, each with its events, its `workflow_dispatch` inputs, and why github-local can't run it yet, if it can't. |

Each run has a `request`: what started it, with the branch and commit filled in. Sending it to
`POST runs` re-runs the workflow at that commit.
