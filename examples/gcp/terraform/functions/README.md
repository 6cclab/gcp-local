# Cloud Run functions with Terraform

`main.tf` is an ordinary Terraform config for Google Cloud. Nothing in it is specific to gcp-local.
It zips `function/`, uploads it to a bucket and deploys four functions from it:

- `hello`, a public HTTP function with 512 MB of memory, one CPU and up to two instances.
- `record-order`, which runs for each message published to the `orders` topic and saves the order
  in the `my-project-orders` bucket with the Cloud Storage client library.
- `audit-order`, which runs for each new object in `my-project-orders` and writes an audit entry
  to `my-project-audit`.
- `on-document`, an internal-only function that logs Firestore writes matching `orders/{orderId}`.

The IaC acceptance test (`cmd/stackyard/gcp/terraform_test.go`) runs it with Terraform when
`STACKYARD_DOCKER_TESTS=1` is set.

## Run it

gcp-local builds functions with Google's buildpacks and runs them in containers, so Docker has to
be running.

```sh
stackyard gcp start                 # in another terminal
stackyard gcp terraform init        # once
stackyard gcp terraform apply
curl "$(stackyard gcp terraform output -raw hello_url)?name=you"
```

Publish an order. It shows up in the `my-project-orders` bucket, and then its audit entry in
`my-project-audit`:

```sh
curl -X POST localhost:9002/v1/projects/my-project/topics/orders:publish \
  -H 'Content-Type: application/json' \
  -d "{\"messages\":[{\"data\":\"$(printf '{"order":1}' | base64)\"}]}"
curl 'localhost:9001/storage/v1/b/my-project-orders/o?prefix=orders/'
curl 'localhost:9001/storage/v1/b/my-project-audit/o?prefix=audit/'
```

Then `stackyard gcp terraform destroy`.

## How long it takes

The first deploy downloads the buildpacks builder (about 220 MB) and a container for the `pack` CLI.
On an Apple Silicon Mac, the amd64-only builder runs under emulation. Build times also depend
on dependency downloads and image export. Builds reuse their caches, and a change to a function's environment variables
or memory restarts it without a rebuild. A function's first call after a deploy starts its
container, which takes a second or two.

If a build fails, `apply` shows the end of the build output, and the dashboard
(`http://localhost:9000/_gcp-local/`) links to the full log.

## What's different from Google Cloud

- Function URLs use `http://localhost:9003/PROJECT/REGION/FUNCTION`. Clients can also use
  the local `run.app` Host routing described in the [Functions section](../../../../README.md#functions).
- Functions use Eventarc for Pub/Sub, Cloud Storage, Firestore and Datastore events. A Cloud
  Storage trigger filters on its bucket. Firestore document and Datastore entity filters can use
  `match-path-pattern`. Source repository builds are unsupported.
- Docker applies memory and CPU limits. The runtime applies instance and concurrency limits.
  When IAM enforcement is enabled, a function's backing Cloud Run service uses `roles/run.invoker`.
- Inside the container, `STORAGE_EMULATOR_HOST` and `PUBSUB_EMULATOR_HOST` point at gcp-local, so
  the client libraries use it without changes.

The override file, state file and `.gitignore` lines are the same as in the
[Cloud Storage example](../storage/README.md). `archive_file` writes the zip to `build/`, which
`.gitignore` here leaves out.
