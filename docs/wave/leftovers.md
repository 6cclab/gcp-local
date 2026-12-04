# Wave 2: leftovers

## 1. README drafts

### Firestore TTL policies

A field with a TTL policy (`google_firestore_field` with `ttl_config`, or the Admin API field's `ttlConfig`)
marks its documents for deletion once the field's timestamp has passed. gcp-local sweeps every minute and
deletes the expired documents through the Firestore emulator, so Firestore triggers fire for each delete.
Google deletes within 24 hours of expiry; locally it is within a minute. Subcollections of a deleted
document stay, as in Google Cloud. The sweep only runs once the emulator is running (it starts with the
first request for data).

### `gcp-local reset` while running

`gcp-local reset --project P` works while gcp-local runs: it stops every service for a moment, deletes the
project's state, and starts them again on the same ports, as `snapshot restore` does. `gcp-local reset`
with no project does the same for every project. Both ask for confirmation in a terminal (`--yes` skips).
Clients see their connections drop, so call it between tests.

### Console

- Lists load the first page, with a Load more button when the service has more.
- The Terraform warning before a save now diffs nested attributes (Cloud Run `template`, a bucket's
  `lifecycle_rule`, maps such as `labels`) against Terraform's state, and shows the HCL that keeps the edit.
  Values Terraform marks sensitive are left out of what the console reads, at any depth.

## 2. BRIEF phase draft

Built:

- Firestore TTL: `ttlConfig` fields are swept every minute (`Options.TTLInterval`) on the injected clock;
  expired documents are deleted through the emulator's REST API (`pkg/firestore/ttl.go`), so delete triggers fire.
- `reset` while running goes through the admin API (`{"kind":"reset","all":true}` for every project; `all` is explicit,
  so a request without a project never means every project).
- Console: lists are paged ("Load more", `web/src/lib/paging.ts`); the Terraform drift diff covers nested
  attributes (`web/src/lib/terraform.ts`), and `/_gcp-local/api/v1/terraform` returns nested attribute values
  with sensitive paths removed (`pkg/console/terraform.go`).

Not emulated: TTL deletion within 24 hours rather than a minute is Google's behaviour; locally it is a one-minute sweep.
The drift diff matches list elements by position, and maps a bucket's `lifecycle` to `lifecycle_rule` only
(other API fields Terraform names differently show as "Terraform's state doesn't show X").

## 3. Console needs

None beyond the above (already in `web/`).

## 4. User-visible strings

- Console: "Load more", "Loading…", ", more to load" (after the count in a list's header).
- Console drift dialog: unchanged text; the diff lines now include unchanged context lines and "…" for skipped runs.
- CLI, `reset` while running: "Delete all state for project P? gcp-local restarts for a moment. This can't be undone. [y/N] ",
  "Delete all state for every project? gcp-local restarts for a moment. This can't be undone. [y/N] ",
  "Nothing deleted.", "Deleted all state for every project.", "No project has stored state. Nothing to delete."
- `reset --help`: "While gcp-local runs, reset stops every service for a moment, deletes the state, and starts them again on the same ports (as snapshot restore does). Clients see their connections drop."
- Admin API status: "reset every project" (shown in start's output as "Stopped to reset every project. Starting again.").
