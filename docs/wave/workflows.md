# Wave 1: Cloud Workflows (`workflows`)

Service name `workflows` (index 23 in `localstack.ServiceNames`, port base + 23). Package `pkg/workflows`.

## 1. README section draft

### Cloud Workflows

local-stack runs Cloud Workflows: deploy a workflow, start an execution, read its result. One port serves
both the Workflows API (`workflows.googleapis.com`) and the Executions API
(`workflowexecutions.googleapis.com`), over gRPC and REST.

Terraform: `workflows_custom_endpoint` points at the service, and `local-stack terraform` sets it for you.
`examples/terraform/workflows` deploys a workflow that archives an order over HTTP and publishes it to Pub/Sub.

Client libraries: use Google's `cloud.google.com/go/workflows` clients with the service's address
(`ep.GRPC("workflows")` / `ep.REST("workflows")` in `pkg/client`). gcloud: `local-stack env` exports
`CLOUDSDK_API_ENDPOINT_OVERRIDES_WORKFLOWS` and `..._WORKFLOWEXECUTIONS`, so
`gcloud workflows deploy`, `gcloud workflows run` and `gcloud workflows executions describe` work.

What runs:

- Workflows in YAML or JSON, checked when you deploy (syntax, step names, `next` targets, function names). A
  bad source fails the deploy operation with an `INVALID_ARGUMENT` error that says what is wrong.
- Revisions: each change to the source, service account, log level or variables makes a new revision
  (`000002-abc`); label changes don't. `listRevisions` and `getWorkflow` with a `revisionId` work.
- Executions run in the background, on local-stack's clock. `getExecution` shows `state`, `result`,
  `error` (with payload, context and stack trace), `status.currentSteps`, `workflowRevisionId` and `duration`;
  `cancelExecution` stops one. Executions that were running when local-stack stopped come back as `FAILED`.
- The language: `assign`, `call` (`args`, `result`), `switch`, `next`, `return`, `raise`, `try` / `except` /
  `retry` (with `${http.default_retry}`, `${http.default_retry_non_idempotent}`, your own predicate
  subworkflow, and backoff), `for` (`in`, `range`, `index`, `break`, `continue`), `parallel` (`branches` or
  `for`, `shared`, `concurrency_limit`), subworkflows with `params` and defaults, `steps` nesting. Expressions
  `${...}`: arithmetic, comparisons, `and` / `or` / `not`, `in`, `default()`, list and map literals,
  indexing.
- The standard library: `sys.log`, `sys.sleep`, `sys.now`, `sys.get_env` (the `GOOGLE_CLOUD_*` variables and the
  workflow's `userEnvVars`), `http.get` / `post` / `put` / `patch` / `delete` / `request` (real HTTP; `auth` is
  accepted and ignored), `json.*`, `text.*`, `map.*`, `list.*`, `base64.*`, `time.format` / `time.parse`,
  `math.abs` / `floor` / `max` / `min`, `uuid.generate`, `len`, `keys`, `int`, `double`, `string`, `bool`,
  `get_type`.
- Connectors to local-stack's own services: `googleapis.pubsub.v1...` (publish, topics, subscriptions pull
  and acknowledge), `googleapis.secretmanager.v1...` (secrets, `addVersion`, `versions.access`),
  `googleapis.storage.v1...` (buckets, `objects.insert` / `get` / `list` / `delete`),
  `googleapis.firestore.v1...documents` (get, list, createDocument, patch, delete, commit, batchGet,
  runQuery), `googleapis.cloudtasks.v2...` (queues, tasks), and the Executions API
  (`...executions.create` / `get` / `list` / `cancel` / `run`). Other connectors raise a `NotImplementedError`.
- Logs: `sys.log` writes to Cloud Logging as `workflows.googleapis.com/executions`; with `callLogLevel`
  `LOG_ALL_CALLS` or `LOG_ERRORS_ONLY`, calls are logged to `workflows.googleapis.com/executions_system`.

Not emulated: callbacks (`events.*`), `experimental.*`, the `retry_policy()` helper and keyword arguments in
expressions, `sys.sleep_until`, customer-managed encryption keys (accepted, not used), execution history
levels, execution filters (`filter` and `orderBy` on list are ignored; executions list newest first),
concurrency and quota limits.

## 2. BRIEF phase draft

### Phase N: Cloud Workflows

Built:

- Workflows API v1 (gRPC + REST): create, get (with `revisionId`), list, update (with `updateMask`), delete,
  `listRevisions`, as long-running operations; labels, service account, `userEnvVars`, `callLogLevel`. The
  source is parsed on deploy; a bad one fails the operation.
- Executions API v1 (gRPC + REST on the same port): create (with a JSON argument), get, list (BASIC and FULL
  views), cancel. Executions run in goroutines, with `sys.sleep` and retry backoff on an injectable clock.
- An interpreter in pure Go (`parse`, expression evaluator, step machine): the Workflows language and
  standard library, with Workflows-style error maps and tags.
- Connectors to Pub/Sub, Secret Manager, Cloud Storage, Firestore, Cloud Tasks and Workflows executions,
  as REST calls to local-stack's own ports.
- `sys.log` and call logs into Cloud Logging.
- Terraform: `workflows_custom_endpoint`; `examples/terraform/workflows` with an acceptance check that runs an
  execution with the Go Executions client.

Not emulated: callbacks, `experimental.*`, `retry_policy()`, list filters, execution history levels, CMEK
(accepted, not used), quotas.

## 3. Console needs

From the discovery documents:

- `workflows` `projects.locations.workflows` (list by location; columns: name, state, revisionId,
  description, updateTime, serviceAccount, callLogLevel, labels). Detail: `sourceContents` as code.
- `workflowexecutions` `projects.locations.workflows.executions` (list per workflow; columns: name tail,
  state, startTime, duration, workflowRevisionId; detail: `argument`, `result`, `error.payload`,
  `error.context`, `status.currentSteps`).
- Action: `projects.locations.workflows.executions.create` (argument box) and `.cancel`.
- The service has no `Summaries` method yet; the console can call the REST API on the `workflows` port,
  or ask for one to be added to `pkg/workflows`.

## 4. User-visible strings

Every string below is in `pkg/workflows`; `%s` and `%q` are filled in at run time. Source errors are prefixed
with where they happen (`main, step archive: ...`); runtime errors are prefixed with their tag
(`TypeError: ...`, `KeyError: ...`, `ValueError: ...`) as Workflows does.

Also user-visible, in the execution error's `payload`: `InternalError: local-stack stopped while this
execution was running`; in the log entries: `Called <function>`, `Call <function> failed: <message>`; in
HTTP errors: `HTTP server responded with error code 404`, `TimeoutError: the request to <host> timed out`,
`ConnectionError: couldn't connect to <host>: <reason>`, `ExecutionError: the execution <name> ended as
FAILED: <payload>` (the `run` connector).

### program.go
- `The workflow source is empty. Add a main workflow with steps.`
- `%s: a subworkflow is a map with steps (and params). Got a %s.`
- `The source must define a main workflow with steps.`
- `The source has no main workflow. Define main with its steps.`
- `main takes at most one parameter: the execution argument. It has %d.`
- `%s: unknown field %q. A workflow has params and steps.`
- `%s: params is a list of names, for example [a, b: 1].`
- `%s: each parameter with a default is a one-key map, name: default.`
- `%s: a parameter is a name, or name: default.`
- `%s: steps is required and is a list of steps.`
- `%s: a list of steps can't be empty.`
- `%s: each step is a one-key map, step_name: {...}.`
- `%s: step name %q is used twice. Step names in one list must be unique.`
- `%s, step %s: a step is a map with one of assign, call, switch, for, try, parallel, steps, return, raise or next.`
- `%s: %s only goes with try.`
- `%s: unknown field %q.`
- `%s: a step does one thing, but this one has %s. Split it into steps.`
- `%s: the step does nothing. Give it assign, call, switch, for, try, parallel, steps, return, raise or next.`
- `%s: args only goes with call.`
- `%s: result only goes with call.`
- `%s: next is the name of a step, or end.`
- `%s: steps is a list of steps.`
- `%s: assign is a list of name: value pairs.`
- `%s: each assign entry is a one-key map, name: value.`
- `%s: %q can't be assigned to. Use a variable name, like total or items[0].`
- `%s: call is the name of a function or subworkflow.`
- `%s: result is a variable name.`
- `%s: args is a map of name: value.`
- `%s: switch is a list of conditions.`
- `%s: each switch entry is a map with a condition and what to do.`
- `%s: a condition is missing.`
- `%s: for is a map with value, in (or range) and steps.`
- `%s: unknown field %q in for.`
- `%s: for needs value, the name of the loop variable.`
- `%s: for needs exactly one of in and range.`
- `%s: range is a list of two numbers: [from, to].`
- `%s: for needs steps.`
- `%s: try is a step: a map with call, steps or another action.`
- `%s: a try step has try, except and retry. %q doesn't belong.`
- `%s: except is a map with as and steps.`
- `%s: except.as is a variable name.`
- `%s: a try step needs except or retry.`
- `%s: parallel is a map with branches or for.`
- `%s: shared is a list of variable names.`
- `%s: shared is a list of variable names.`
- `%s: concurrency_limit is a whole number of at least 1.`
- `%s: exception_policy is unhandled or continueAll.`
- `%s: unknown field %q in parallel.`
- `%s: parallel needs exactly one of branches and for.`
- `%s: branches is a list of named branches.`
- `%s: each branch is a one-key map, branch_name: {steps: [...]}.`
- `%s: branch name %q is used twice.`
- `%s: branch %s is a map with steps.`
- `%s: branch %s has only steps. %q doesn't belong.`
- `%s: branch %s needs steps.`
- `%s: the expression %q has no closing }.`
- `%s: the expression %q is wrong: %s.`
- `%s: %q has an expression inside text. An expression must be the whole value, so build the text with +, for example ${\"Hello \" + name}.`
- `%s: next goes to %q, but no step has that name.`
- `%s: the function %q doesn't exist. Call a subworkflow, a standard library function or a googleapis connector.`
- `%s: the function %q doesn't exist in an expression.`
### service.go
- `Invalid parent %q: use projects/PROJECT_ID/locations/LOCATION.`
- `Invalid workflow name %q: use projects/PROJECT_ID/locations/LOCATION/workflows/WORKFLOW_ID.`
- `Invalid workflow ID %q: start with a letter, then use letters, digits, hyphens and underscores, up to 64 characters.`
- `Invalid execution name %q: use projects/PROJECT_ID/locations/LOCATION/workflows/WORKFLOW_ID/executions/EXECUTION_ID.`
- `Workflow %s not found. Deploy it first.`
- `The workflow has no source. Set source_contents to the workflow's YAML or JSON.`
- `The workflow source is invalid. %s`
- `The user_env_vars name %s is reserved: names starting with GOOGLE_ are set by Workflows.`
- `Workflow %s already exists.`
- `Revision %s of workflow %s not found.`
- `Invalid page token %q.`
- `The execution argument isn't valid JSON: %s. Pass JSON, for example {\"name\": \"Ann\"}.`
- `local-stack is stopping.`
- `The workflow source is invalid. %s`
- `the result can't be written as JSON: %s`
- `Execution %s not found in workflow %s.`
- `Execution %s has already ended (%s), so it can't be cancelled.`
### stdlib.go
- `%s needs the argument %q`
- `%s: %q must be a string, got a %s`
- `%s: %q must be an int, got a %s`
- `%s: %q must be a number, got a %s`
- `%s: %q must be a map, got a %s`
- `%s: %q must be a list, got a %s`
- `%s: %q isn't a valid regular expression: %s`
- `len needs a string, list or map, got a %s`
- `int: %q isn't a number`
- `int can't convert a %s`
- `double: %q isn't a number`
- `double can't convert a %s`
- `bool: %q isn't true or false`
- `bool can't convert a %s`
- `sys.log needs data, text or json`
- `sys.sleep: seconds can't be negative`
- `json.encode: %s`
- `json.encode_to_string: %s`
- `json.decode: the data isn't valid JSON: %s`
- `text.substring: %d to %d is outside the string, which has %d characters`
- `text.url_decode: %s`
- `base64.decode: the data isn't valid base64`
- `time.format: %q isn't a time zone`
- `time.parse: %q isn't an RFC 3339 timestamp, like 2025-01-31T09:30:00Z`
- `math.abs needs a number, got a %s`
- `%s needs two numbers, got a %s and a %s`
- `%s: %q isn't an http or https URL`
- `%s: query must be a map, got a %s`
- `%s: the body can't be written as JSON: %s`
- `%s: timeout must be a number of seconds`
- `%s: %s`
### connectors.go
- `the connector %s isn't emulated by local-stack. It handles Pub/Sub, Secret Manager, Cloud Storage, Firestore, Cloud Tasks and Workflows executions; call other APIs with http.post and a URL`
- `%s needs the %s service, which isn't running in local-stack. Enable it in the config and start again`
- `%s needs the argument %q`
- `%s: %q must be a string, got a %s`
- `%s: body must be a map`
- `%s: the body can't be written as JSON: %s`
- `%s: %s`
### interp.go
- `the function %s doesn't exist`
- `%s takes %d arguments, got %d`
- `the subworkflow %s has no parameter %q`
- `the subworkflow %s needs the argument %q`
- `next %s has nowhere to go: break and continue only work inside a for loop`
- `the execution ran more than %d steps`
- `a switch condition must be true or false, got a %s`
- `raise takes a string or a map, got a %s`
- `ConnectionError`
- `the function %s doesn't exist`
- `the function %s doesn't exist`
- `can't assign to this`
- `variable %q isn't defined`
- `a map key must be a string, got a %s`
- `a list index must be an int`
- `list index out of range: %d`
- `can't assign into a %s`
- `for ... in needs a list or a map, got a %s`
- `a range takes two ints, got a %s and a %s`
- `retry takes a policy such as ${http.default_retry} or a map with predicate, max_retries and backoff`
- `the retry predicate must be a function, such as ${http.default_retry_predicate}`
- `backoff.%s must be a number`
### expr.go
- `not needs a bool, got a %s`
- `can't negate a %s`
- `unknown expression`
- `variable %q isn't defined`
- `can't read %q of a %s: only maps have fields`
- `key not found: %s`
- `a list index must be an int, got a %s`
- `list index out of range: %d`
- `a map key must be a string, got a %s`
- `key not found: %s`
- `can't index a %s`
- `default takes 2 arguments, got %d`
- `%s needs bools, got a %s`
- `%s needs bools, got a %s`
- `a map key must be a string, got a %s`
- `in needs a list or a map on its right, got a %s`
- `unsupported operand types for %s: %s and %s`
- `unsupported operand types for %s: %s and %s`
- `division by zero`
- `division by zero`
- `modulo by zero`
- `unknown operator %s`

