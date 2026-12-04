# Workflows: callbacks, execution history and the rest of the standard library

## 1. README section draft

### Cloud Workflows: callbacks and execution history

A workflow can wait for an HTTP request, as in Google Cloud:

```yaml
main:
  steps:
    - make_endpoint:
        call: events.create_callback_endpoint
        args: {http_callback_method: POST}   # default POST
        result: callback
    - wait:
        call: events.await_callback
        args: {callback: "${callback}", timeout: 3600}   # default 43200 seconds
        result: request
    - done:
        return: ${request.http_request.body}
```

`callback.url` points at gcp-local's Workflows port
(`http://localhost:9023/v1/projects/P/locations/L/workflows/W/executions/E/callbacks/ID`). Send a request
with the callback's method to it and the execution goes on. The execution is `ACTIVE` while it waits.
No auth is needed locally. `events.await_callback` returns `http_request` (`body`, `headers`, `method`,
`query`, `url`), `received_time` and `type: "HTTP"`; a JSON or text body is decoded, other bodies come as
bytes. A request that arrives before the workflow awaits is kept for the next `await_callback`. The
timeout runs on gcp-local's clock and raises `TimeoutError`.

Read the callbacks of an execution with the Executions REST API (`GET .../executions/E/callbacks`, the
`projects.locations.workflows.executions.callbacks.list` method of the Workflow Executions API). Its Go
gRPC client doesn't have the method; use `google.golang.org/api/workflowexecutions/v1`.

The execution history is at `GET .../executions/E/stepEntries` (and `.../stepEntries/ID`), one entry
per named step that ran, with its type and state (`STATE_IN_PROGRESS`, `STATE_SUCCEEDED`,
`STATE_FAILED`, with the exception payload). It is kept after the execution ends and across restarts.

More of the standard library: `sys.sleep_until`, `hash.compute_checksum`, `hash.compute_hmac`,
`retry.always`, `retry.never`, `retry.default_backoff`, `experimental.executions.run` and `.map`.
A failing parallel branch or iteration raises `ParallelNestedError`, with the branches' errors in
`errors`.

## 2. BRIEF phase draft (add to Phase 28)

Built (later):
- **Callbacks**: `events.create_callback_endpoint` (any of the seven methods, default POST) makes a URL on
  the Workflows port; `events.await_callback` waits for a request on it (default 12 hours, on the
  injected clock, `TimeoutError` on timeout), returns `http_request`, `received_time` and `type`; a request
  that arrives first is kept. A POST (or the chosen method) to the URL resumes the execution; a wrong
  method is 405, an ended execution's callback 404. The execution stays `ACTIVE` while it waits.
  Executions REST `callbacks.list` (name, method, waiters, availablePayloads).
- **Execution history**: the interpreter records a step entry for each named step (type, state,
  exception); `stepEntries.list` and `stepEntries.get` on the Executions REST API, with `pageSize`,
  `pageToken`, `skip`, `orderBy entryId desc` and `totalSize`. Stored when the execution ends
  (`workflows_step_entries`), up to 10,000 entries. Served on the REST path only: the Go gRPC client
  (cloud.google.com/go/workflows v1.22.1) has no ListStepEntries or ListCallbacks.
- **Standard library**: `sys.sleep_until`, `hash.compute_checksum` / `compute_hmac`, `retry.always` /
  `never` / `default_backoff`, `http.default_retry_predicate_non_idempotent`,
  `experimental.executions.run` / `map` (over the executions `run` connector; `map` runs the arguments one
  after another).
- **Parallel failures** raise `ParallelNestedError` (`tags`, `errors` with each failed branch's error, in
  branch order); the original error is no longer re-raised.
- `http.default_retry` backoff multiplier is 1.25, as Google documents (it was 2).

Not emulated: `retry_policy()` (not in Google's standard library reference), `events.publish` (not in it
either), execution history levels and `entryId` navigation (`navigationInfo`, `stepEntryMetadata`),
step entries for unnamed steps, `events.await_callback` auth (callbacks accept any caller), list filters,
CMEK and quotas.

## 3. Console needs

- `workflows projects.locations.workflows.executions` already listed. Optional new collection on an
  execution page: `workflows projects.locations.workflows.executions.callbacks` (name, method, waiters,
  availablePayloads) and `...executions.stepEntries` (entryId, step, routine, stepType, state, createTime).
  Both are REST-only (`GET .../callbacks`, `GET .../stepEntries`), not in the gRPC service.

## 4. User-visible strings added

Errors (workflow-visible):
- `events.create_callback_endpoint: "X" isn't an HTTP method callbacks accept. Use GET, HEAD, POST, PUT, DELETE, OPTIONS or PATCH`
- `events.create_callback_endpoint isn't available here: callbacks need the Workflows service of gcp-local`
- `events.await_callback: callback needs a url, as events.create_callback_endpoint returns`
- `events.await_callback: "X" isn't a callback of this execution. Create it with events.create_callback_endpoint first`
- `events.await_callback: timeout can't be negative` / `timeout must be a number of seconds, got a T`
- `TimeoutError: no request reached the callback within 10m0s`
- `callbacks need the Workflows endpoint, and gcp-local doesn't know it`
- `sys.sleep_until: "X" isn't an ISO 8601 timestamp such as 2026-12-31T10:00:00Z`
- `sys.sleep_until: X is more than a year away`
- `hash.compute_checksum: "data" must be bytes, got a T. Use text.encode to make bytes from a string`
- `hash.*: the algorithm "X" isn't supported. Use MD5, SHA1, SHA224, SHA256, SHA384 or SHA512`
- `ParallelNestedError: N parallel branch(es) or iteration(s) raised an error`

HTTP (callback and history endpoints):
- `Callback not found. It may belong to an execution that has ended.` (404)
- `This callback accepts POST requests, not GET.` (405)
- `Couldn't read the request body: ...` (400)
- `Step entry N not found in execution E.` (404)

Terraform example: description `Waits for an approval sent as an HTTP request`.
