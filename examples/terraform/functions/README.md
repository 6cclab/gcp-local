# Cloud Run functions with Terraform

`main.tf` is an ordinary Terraform config for Google Cloud. Nothing in it is specific to local-stack.
It zips `function/`, uploads it to a bucket and deploys three functions from it:

- `hello`, an HTTP function anyone can call.
- `record-order`, which runs for each message published to the `orders` topic and saves the order
  in the `my-project-orders` bucket with the Cloud Storage client library.
- `audit-order`, which runs for each new object in `my-project-orders` and writes an audit entry
  to `my-project-audit`.

The IaC acceptance test (`cmd/local-stack/terraform_test.go`) runs it with Terraform when
`LOCAL_STACK_DOCKER_TESTS=1` is set.

## Run it

local-stack builds functions with Google's buildpacks and runs them in containers, so Docker has to
be running.

```sh
local-stack start                 # in another terminal
local-stack terraform init        # once
local-stack terraform apply
curl "$(local-stack terraform output -raw hello_url)?name=you"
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

Then `local-stack terraform destroy`.

## How long it takes

The first deploy downloads the buildpacks builder (about 220 MB) and a container for the `pack` CLI.
After that, each build takes about a minute on an Apple Silicon Mac, where the amd64-only builder
runs under emulation. Builds reuse their caches, and a change to a function's environment variables
or memory restarts it without a rebuild. A function's first call after a deploy starts its
container, which takes a second or two.

If a build fails, `apply` shows the end of the build output, and the dashboard
(`http://localhost:9000/_local-stack/`) links to the full log.

## What's different from Google Cloud

- Function URLs are `http://localhost:9003/PROJECT/REGION/FUNCTION`, not `https://…run.app`.
- Pub/Sub and Cloud Storage are the only event sources. Functions triggered by other events, and
  builds from source repositories, fail with 501. A Cloud Storage trigger takes exactly one event
  filter, `bucket`.
- Each function runs in one container. Memory, CPU, instance and concurrency settings are stored
  and returned but have no effect, and nothing checks the invoker role.
- Inside the container, `STORAGE_EMULATOR_HOST` and `PUBSUB_EMULATOR_HOST` point at local-stack, so
  the client libraries use it without changes.

The override file, state file and `.gitignore` lines are the same as in the
[Cloud Storage example](../storage/README.md). `archive_file` writes the zip to `build/`, which
`.gitignore` here leaves out.
