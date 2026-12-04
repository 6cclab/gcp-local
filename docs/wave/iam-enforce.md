# IAM enforcement (wave 2, slug `iam-enforce`)

## Design

Goal: an opt-in mode where gcp-local checks the IAM policies it already stores, so a team can test that
its service accounts and bindings are right before deploying. Off by default; off behaves exactly as before.

**Switch.** `"iam": {"enforce": true}` in config.json, or `GCP_LOCAL_IAM_ENFORCE=1` (the variable wins; `0`
turns it off). `gcp-local status` prints `IAM: enforced (...)` or `IAM: not enforced`; `start` prints one line
when it is on. Config is read at start, so a change needs a restart.

**One shared place: `pkg/iamcheck`.** A `Guard` wraps the HTTP handler of each checked service port:

1. It reads the `Authorization: Bearer` token and resolves the caller (`Tokens.Resolve`). A token it doesn't
   know gets 401 / UNAUTHENTICATED. No token is an anonymous caller.
2. gRPC: it reads the request's first message (found through the proto registry), puts it back, and checks it.
   REST on proto services: `pkg/rest` has a hook (`rest.WithAuthorizer`) that calls the same check after the
   route is matched and the message decoded, so there is one method table for both. Cloud Storage's REST
   routes are hand-written, so `storage.go` maps its paths to permissions.
3. The check: method name to permission (`methods.go`), the resource from the request's `name`, `parent`,
   `resource`, `topic`, `subscription` or `project` field, then the policies of that resource and its
   ancestors (`secret -> project`, `key -> key ring -> project`, `queue -> project`, `topic or subscription ->
   project`, `service account -> project`, `bucket -> project`; the project policy lives in the gateway's
   table). Access is the union. Denied: 403 / PERMISSION_DENIED in Google's wording per service. Anonymous and
   denied: 401 (as Cloud Storage answers; `allUsers` bindings still let anonymous callers in, so public buckets
   can be tested).
4. Roles map to permissions in `roles.go` (a table for the roles these services use, plus owner, editor,
   viewer). A role not in the table, and every custom role, grants nothing. Conditional bindings grant
   nothing (no CEL). Members: `user:`, `serviceAccount:`, `allUsers`, `allAuthenticatedUsers`, `domain:`, and
   the legacy `projectOwner/Editor/Viewer:P` that bucket default policies use. Groups aren't resolved.

**Who is calling.** Four kinds of bearer token:

| Token | Meaning |
|---|---|
| `gcp-local:user:ana@example.com`, `gcp-local:serviceAccount:ci@p.iam.gserviceaccount.com` | The developer shortcut: that principal, no sign-in. Anyone who can reach the port can claim to be anyone; this mode tests policies, it isn't security. |
| `gcp-local:admin` | gcp-local itself: passes every check. Used for gcp-local's calls between services and for Terraform. |
| `gcp-local-token-...` | Issued for a service account by `generateAccessToken` (IAM Credentials) or by the token endpoint; lasts one hour (or the requested lifetime), checked against the injected clock. |
| a JWT signed with a service account key | The self-signed form Google's libraries send with a key file. Verified against the key's stored certificate; disabled keys and accounts, expiry and bad signatures fail. |

- **generateAccessToken**: `POST <gateway>/iam_credentials/v1/projects/-/serviceAccounts/EMAIL:generateAccessToken`
  (Terraform: `iam_credentials_custom_endpoint`). The caller needs `iam.serviceAccounts.getAccessToken` on the
  account (the Service Account Token Creator role).
- **Key files**: with enforcement on, new keys have `token_uri` = `<gateway>/oauth2/token`, and Google's
  libraries exchange their signed JWT there (`grant_type=jwt-bearer`). Keys made while enforcement was off keep
  Google's URL: create them again.

**Internal calls.** Services that call each other in-process need nothing. Calls over HTTP (Workflows
connectors, Cloud Tasks and Cloud Scheduler targets that point at a gcp-local port, BigQuery's load and extract
jobs reading Cloud Storage) go through an HTTP client that adds `gcp-local:admin` when the destination is one of
gcp-local's own ports and the request has no Authorization header of its own. Real Cloud Tasks would send the
queue's service account token: not emulated.

**Terraform.** `gcp-local terraform` sends `access_token = "gcp-local:admin"` when enforcement is on, so the
run is the project's owner. `GCP_LOCAL_TERRAFORM_TOKEN=gcp-local:serviceAccount:deployer@...` runs it as another
principal, which is how to test that a deployer account has the permissions the configuration needs.

**Out of scope / not done.** Deny policies, org and folder hierarchy, custom roles, VPC-SC, conditions, groups,
`testIamPermissions` (still answers "everything allowed"), `iam.serviceAccounts.actAs` (no service here asks
for it), dead-letter publishing by the Pub/Sub service agent (an in-process forward carrying no identity: not
checked), Cloud Storage overwrite needing `objects.delete`, and every API outside the six services. Methods
of a checked service that aren't in the table (long-running operations, IAM roles API) need a known caller
but no permission.

## README section draft

### Enforcing IAM

By default gcp-local stores IAM policies and never checks them. To test that your bindings are right, turn
enforcement on:

```json
{ "iam": { "enforce": true } }
```

or start with `GCP_LOCAL_IAM_ENFORCE=1`. Cloud Storage, Pub/Sub, Secret Manager, Cloud KMS, Cloud Tasks and
IAM (service accounts, keys, their policies) then check every call, against the policy of the resource and
of the project above it. Other services aren't checked.

Callers say who they are with a bearer token:

- `gcp-local:user:ana@example.com` or `gcp-local:serviceAccount:ci@my-project.iam.gserviceaccount.com`: that
  principal, no sign-in. `gcp-local:admin` passes every check.
- A token from IAM Credentials `generateAccessToken` (at `<gateway>/iam_credentials/v1/...`, Terraform setting
  `iam_credentials_custom_endpoint`) for a service account, if the caller has the Token Creator role on it.
- A service account key file made while enforcement is on: its `token_uri` points at gcp-local, so Google's
  libraries sign in with it unchanged.

```go
creds := oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "gcp-local:user:ana@example.com"})
client, _ := secretmanager.NewClient(ctx, option.WithTokenSource(creds), option.WithEndpoint(...))
```

No token, or a token gcp-local doesn't know, is `401 UNAUTHENTICATED`. A caller without the permission gets
`403 PERMISSION_DENIED` in Google's wording ("Permission 'secretmanager.versions.access' denied for resource
..."). A new project's policy is empty: grant someone `roles/owner` on it first (`gcp-local terraform` runs as
`gcp-local:admin`, so it can).

`gcp-local terraform` runs as `gcp-local:admin`. To run it as a deployer account, set
`GCP_LOCAL_TERRAFORM_TOKEN=gcp-local:serviceAccount:deployer@my-project.iam.gserviceaccount.com`.

What it doesn't do: conditions (a conditional binding grants nothing), custom roles, deny policies, groups,
organization and folder policies. Predefined roles are a table of the ones these services use; a role that
isn't in it grants nothing. `testIamPermissions` still answers that everything is allowed.

## BRIEF phase draft

### IAM enforcement

Built:
- `pkg/iamcheck`: the `Guard` (HTTP middleware per service port, gRPC request peeking, the `pkg/rest` hook),
  the method-to-permission tables for Cloud Storage, Secret Manager, Cloud KMS, Cloud Tasks, IAM and Pub/Sub,
  predefined roles to permissions (owner, editor, viewer and the roles those services use), the evaluator
  (union over the resource's ancestors; `allUsers`, `allAuthenticatedUsers`, `domain:`, legacy project
  members; conditional bindings grant nothing), and token resolution.
- Callers: `Bearer gcp-local:user:EMAIL`, `gcp-local:serviceAccount:EMAIL`, `gcp-local:admin`, tokens from
  IAM Credentials `generateAccessToken` (gateway `/iam_credentials/`), and service account key files, whose
  `token_uri` is the gateway's `/oauth2/token` (JWT-bearer exchange; self-signed JWT bearers also verify).
- Google's error wording per service; 401 for unknown tokens and for anonymous callers a policy doesn't let
  in (public buckets work through `allUsers`).
- Cross-project Pub/Sub: `CreateSubscription` needs `pubsub.subscriptions.create` in the subscription's
  project and `pubsub.topics.attachSubscription` on the topic, checked against the topic's project.
- Project policies (gateway): `getIamPolicy`/`setIamPolicy` need `resourcemanager.projects.*IamPolicy`.
- `iam.enforce` / `GCP_LOCAL_IAM_ENFORCE`, shown by `status`; Terraform runs as `gcp-local:admin`, or as
  `GCP_LOCAL_TERRAFORM_TOKEN`.
- Internal HTTP calls between services carry `gcp-local:admin`.

Not emulated: conditions, custom roles, deny policies, groups, organization and folder hierarchy, VPC
Service Controls, `testIamPermissions` filtering, `actAs`, dead-letter publishing identity, enforcement on
services other than the six above.

## Console needs

None required. Optional: show "IAM enforced" on the overview (read `iam.enforce` from the config; `gcp-local
status` prints it), and let the console's own calls through (it reads state in-process, so it needs no token).

## User-visible strings

Status (`cmd/gcp-local/status.go`):
- `IAM:             enforced (callers send Authorization: Bearer gcp-local:user:EMAIL)`
- `IAM:             not enforced`

Start (`cmd/gcp-local/start.go`):
- `IAM is enforced for Cloud Storage, Pub/Sub, Secret Manager, Cloud KMS, Cloud Tasks and IAM. Send Authorization: Bearer gcp-local:user:EMAIL (or gcp-local:admin for full access).`

Config error (`pkg/gcplocal/config.go`):
- `GCP_LOCAL_IAM_ENFORCE="x": use 1 or 0`

Refusals (`pkg/iamcheck/guard.go`):
- 401: `Request had invalid authentication credentials. Expected OAuth 2 access token, login cookie or other valid authentication credential. gcp-local enforces IAM: send Authorization: Bearer gcp-local:user:EMAIL, or a token from a service account key or generateAccessToken.`
- Secret Manager: `Permission '%s' denied for resource '%s' (or it may not exist).`
- Cloud KMS: `Permission '%s' denied on resource '%s' (or it may not exist).`
- Cloud Tasks: `The principal (user or service account) lacks IAM permission "%s" for the resource "%s" (or the resource may not exist).`
- IAM: `Permission '%s' denied on resource (or it may not exist).`
- Pub/Sub: `User not authorized to perform this action.`
- Cloud Storage: `%s does not have %s access to the Google Cloud Storage object|bucket. Permission '%s' denied on resource (or it may not exist).` (and `... to the Google Cloud project.` for listing and creating buckets)
- Gateway project policies: `Permission '%s' denied on resource '//cloudresourcemanager.googleapis.com/projects/%s' (or it may not exist).`
- gRPC compressed or oversized request: `gcp-local checks IAM on uncompressed requests under 64 MB only.`

Token endpoints (`pkg/iam/tokens.go`):
- `gcp-local's token endpoint is POST /token.`
- `gcp-local's token endpoint supports urn:ietf:params:oauth:grant-type:jwt-bearer only, got "%s".`
- `Invalid JWT: %s.` with reasons: `the JWT has expired`, `the JWT signature doesn't match the key`, `the service account or its key is disabled`, `the JWT needs alg RS256, a kid and an iss`
- `Couldn't read the form body.`
- `gcp-local's IAM Credentials API only does POST /v1/projects/-/serviceAccounts/EMAIL:generateAccessToken.`
- `Service account %s does not exist.`
- `Invalid lifetime "%s": use seconds between 1 and 43200, like "3600s".`
