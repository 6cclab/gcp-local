# Wave 1: developer tooling (snapshots, env guard, MCP)

## 1. README section draft

### Snapshots: reset a test suite to a known state

```sh
local-stack snapshot save after-seed          # save the default project (--project P for another)
local-stack snapshot restore after-seed       # put it back
local-stack snapshot list
local-stack snapshot delete after-seed
```

A snapshot is a copy of one project's state: its database, its Cloud Storage objects and the data of the
emulators (Spanner, Bigtable, Firestore, Datastore, BigQuery, Cloud SQL, Memorystore). It doesn't hold
function images or the emulators' Docker images. Snapshots live in `$LOCAL_STACK_HOME/snapshots/NAME/`. A
snapshot belongs to the project it was saved from (its data names that project everywhere), so
`restore` always goes back into that project; `--project` only checks it.

Both commands work while local-stack runs, which is the point in CI: run `snapshot restore` between
tests. The running stack stops every service (each flushes its state to disk and stops its containers),
copies the files, and starts again on the same ports, in the same process. A restore takes about 0.3 s
for a project with 41 files and 8 MB, and 0.4 s with a Memorystore container. Clients lose their
connections for that moment, so call it between tests, not during one. With local-stack stopped, the
commands only copy files.

`local-stack snapshot restore` asks first when it runs in a terminal; `--yes` skips that.

### Safer `local-stack env`

`local-stack env` and `client.SetEndpoints` refuse to run when the run state puts a service anywhere
that isn't this machine (an empty URL, `https://...googleapis.com`, a LAN address), so a client can't
be pointed at Google Cloud by a damaged run state or a `listen` setting. `local-stack env` also warns
when your shell already sets an emulator variable (`STORAGE_EMULATOR_HOST` and the like) to something
that isn't local-stack, such as a stale port from an earlier run.

### Coding agents (MCP)

```sh
claude mcp add local-stack -- local-stack mcp
```

`local-stack mcp` serves the Model Context Protocol on stdin and stdout. It doesn't start the stack:
run `local-stack start` first. Tools:

| Tool | What it does |
| --- | --- |
| `status` | Whether the stack runs, the default project, each service's URL and health |
| `list_projects` | Projects with state, and the default |
| `project_resources` | What a project holds, per service (the console's summary), optionally one `section` |
| `read_logs` | Recent Cloud Logging entries, newest first, with a Cloud Logging `filter` and a `limit` |
| `reset_project` | Delete a project's state (restarts a running stack for a moment) |
| `snapshot_save`, `snapshot_restore`, `snapshot_list` | As the CLI |
| `env` | What `local-stack env` prints |

## 2. BRIEF phase draft

**Phase: developer tooling.**

Built:
- Project snapshots: `local-stack snapshot save|restore|list|delete`. `pkg/snapshot` copies a project
  directory under `$LOCAL_STACK_HOME/snapshots/NAME/` (manifest plus `data/`), replacing the target
  atomically (rename), refusing a restore into another project.
- Live save and restore: the gateway serves `POST /_local-stack/admin/ops` and `GET .../ops/N`; the
  `start` command stops the whole stack (every service flushes on stop), runs the operation on the files,
  and starts again on the same ports in the same process. No per-service reload code: each service keeps
  in-memory copies of what it stored (Cloud Storage's bucket index, Pub/Sub's state, scheduler timers)
  and emulators keep data in containers, so a swap under a running service would be wrong.
- The admin API takes only JSON requests whose Host is localhost, so a web page can't call it.
- Env guard: `RunState.CheckLocal` (`pkg/localstack/guard.go`) refuses a run state with a service whose URL
  is empty or isn't http on localhost, 127.x, ::1 or 0.0.0.0. `local-stack env` and `client.SetEndpoints`
  call it. `local-stack env` warns on stderr about emulator variables set to another address.
- `local-stack mcp`: MCP over stdio (`github.com/modelcontextprotocol/go-sdk` v1.9.0) with `status`,
  `list_projects`, `project_resources`, `read_logs`, `reset_project`, `snapshot_save`,
  `snapshot_restore`, `snapshot_list`, `env`. It reads the stack through the run state, the console API
  and Cloud Logging's `entries:list`.

Not emulated / not done: a GitHub Actions composite action (no released binaries yet; follow-up: a
`setup-local-stack` action that downloads the binary, runs `local-stack start`, waits for `status`, and
exposes `snapshot restore` as a step). Restoring a project restarts every service, not only that
project's. A live save or restore of a project with Cloud SQL on Linux hasn't been tried: the database
container may write files the host user can't read (reported as a copy error naming the file).

## 3. Console needs

None required. A console action for save and restore could call the admin API
(`POST /_local-stack/admin/ops`, body `{"kind":"save|restore|reset","project":...,"name":...}`; poll
`GET /_local-stack/admin/ops/N` until the restarted stack answers). The console is served by the gateway,
which restarts with the stack, so the page needs to retry through the gap. No new resource collections.

## 4. User-visible strings

Snapshot commands (`cmd/local-stack/snapshot.go`):
- `Save a project's whole state under a name, and put it back later. A snapshot holds the project's database, its Cloud Storage objects and the data of the emulators (Spanner, Bigtable, Firestore, Datastore, BigQuery, Cloud SQL, Memorystore). It doesn't hold function images or the Docker images of the emulators. Snapshots are kept in the snapshots folder of local-stack's home.` and the paragraph after it (help text)
- `Save and restore a project's state, to reset a test suite to a known point`; `Save a project's state as a snapshot`; `Put a project's state back to a snapshot`; `List the snapshots`; `Delete a snapshot`
- `Saved snapshot %s of project %s (%d files, %s, took %.1fs).`
- `Restored project %s from snapshot %s (%d files, %s, took %.1fs).`
- `Replace all state of project %s with snapshot %s? Anything stored since is lost. [y/N] `, `Nothing restored.`
- `No snapshots. Save one with `local-stack snapshot save NAME`.`; list header `NAME PROJECT SIZE SAVED`
- `Deleted snapshot %s.`
- flags: `the project to save (default: the default project)`, `fail unless the snapshot is of this project`, `don't ask for confirmation`

Errors (`pkg/snapshot`, `cmd/local-stack/admin.go`):
- `%q isn't a valid snapshot name. Use 1 to 63 lowercase letters, digits, dots, hyphens or underscores, starting with a letter or digit`
- `Snapshot %s not found. List them with `local-stack snapshot list`.`
- `Project %s has no stored state. Create a resource in it first.`
- `Snapshot %s is of project %s, not %s. Restore it into %s, or save a snapshot of %s.` (and the shorter `Snapshot %s is of project %s, not %s.` from the running stack)
- `Project %s has no stored state. Nothing to delete.`
- `Unknown operation %q. Use save, restore or reset.`
- `The admin API answers only to localhost.`, `Send the request as application/json.`, `The request isn't valid JSON: ...`, `local-stack is still starting. Try again in a moment.`, `Another operation is already waiting for the stack to restart. Try again when it's done.`, `No operation N.`, `No admin API at METHOD PATH.`
- `The gateway isn't running, and the stack's operations go through it.`
- `local-stack didn't come back within 3m0s. Look at the output of `local-stack start`, then start it again. (...)`
- `local-stack stopped before the operation ran: ...`, `local-stack was stopped before the operation could run.`
- start output: `Stopped to save snapshot NAME. Starting again.` (also `restore snapshot NAME`, `reset project P`); `Couldn't ...: ...`

Env guard:
- `The run state (%s) has no URL for %s. Refusing to set up clients: they could reach Google Cloud. Stop local-stack and start it again.`
- `The run state (%s) puts %s at %s, which isn't on this machine. Refusing to set up clients: they could reach Google Cloud. Stop local-stack and start it again, and check "listen" in the config file.`
- `Warning: %s is set to %s, but local-stack isn't serving %s. Clients that read it go there instead. Unset it with `unset %s`.`
- `Warning: %s is set to %s, not local-stack's %s. The export below replaces it in the shell you eval this in; a client started from another shell still uses the old value.`

MCP (`cmd/local-stack/mcp.go`): command help (`Serve local-stack to coding agents over the Model Context Protocol (stdio)` and its long text); server instructions (`local-stack emulates Google Cloud services on this machine. Use status first...`); the nine tool descriptions and their parameter descriptions; errors `local-stack isn't running. Start it with `local-stack start`.`, `The summary has no section %q. Sections: %s.`, `Cloud Logging isn't running. Enable the logging service in the config file and restart local-stack.`, `Deleted all state for project %s.`.
