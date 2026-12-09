# Deploy a Firebase project with the Firebase CLI

The project has a Hosting site, Firestore indexes, and rules for Firestore, Storage, and Realtime
Database. The functions are:

- `hello`, an HTTP function anyone can call.
- `onOrder`, which runs for each message published to the `orders` topic.
- `nightly`, which runs every day at 02:00 through a Cloud Scheduler job.
- `onUser`, which runs for each new document in the `users` collection.
- `legacy`, a first-generation HTTP function that reads Runtime Config.

`TestFirebaseDeploy` in `cmd/stackyard/gcp/firebase_docker_test.go` deploys it when
`STACKYARD_DOCKER_TESTS=1` is set and the Firebase CLI and npm are installed.

## Run it

You need the Firebase CLI (`npm install -g firebase-tools`) and Docker running: gcp-local builds
functions with Google's buildpacks and runs them in containers.

```sh
stackyard gcp start                         # in another terminal
(cd functions && npm install)
```

`stackyard gcp firebase` runs your `firebase` with every Google API it calls pointed at gcp-local. It
doesn't use your Firebase login, and calls to other hosts are blocked.

Firestore indexes and `onUser` use the project's Firestore database. Create it before the first
deploy.

```sh
curl -X POST 'localhost:9007/v1/projects/my-project/databases?databaseId=(default)' \
  -H 'Content-Type: application/json' -d '{"locationId":"europe-west1","type":"FIRESTORE_NATIVE"}'
```

Set a first-generation config value, deploy the project, and fetch both Hosting rewrites:

```sh
export FIREBASE_CLI_EXPERIMENTS=legacyRuntimeConfigCommands
stackyard gcp firebase functions:config:set example.greeting=hello
stackyard gcp firebase deploy
curl --resolve my-project.web.app.localhost:9000:127.0.0.1 http://my-project.web.app.localhost:9000/
curl --resolve my-project.web.app.localhost:9000:127.0.0.1 'http://my-project.web.app.localhost:9000/api/hello?name=you'
curl --resolve my-project.web.app.localhost:9000:127.0.0.1 http://my-project.web.app.localhost:9000/api/legacy
```

Then trigger the event functions and read what they logged:

```sh
curl -X POST localhost:9002/v1/projects/my-project/topics/orders:publish \
  -H 'Content-Type: application/json' \
  -d "{\"messages\":[{\"data\":\"$(printf '{"id":42}' | base64)\"}]}"
curl -X POST 'localhost:9007/v1/projects/my-project/databases/(default)/documents/users?documentId=ana' \
  -H 'Authorization: Bearer owner' -H 'Content-Type: application/json' -d '{"fields":{"name":{"stringValue":"Ana"}}}'
curl -X POST localhost:9010/v1/projects/my-project/locations/europe-west1/jobs/firebase-schedule-nightly-europe-west1:run
```

What each function logged is on the console's Logs page (`http://localhost:9000/_gcp-local/`).

## How long it takes

The first deploy builds each function. Later deployments skip functions whose source hashes are
unchanged. See the [functions example](../terraform/functions/README.md#how-long-it-takes) for build
details.

## What's different from Google Cloud

- Function URLs are `http://localhost:9003/PROJECT/REGION/FUNCTION`.
- Firestore applies the deployed rules. The example denies unauthenticated writes. Storage and
  Realtime Database rules are stored without enforcement, and Realtime Database data is outside
  the emulator.
- Hosting uses the gateway port and serves the latest live release for the site.
- With IAM enforcement on, deploys run as `gcp-local:admin`. The Firebase CLI sends local
  addresses its emulator token (`owner`), which gcp-local takes as admin, never your own
  credentials.
- Projects count as on the Blaze plan, with no billing account.
- Scheduled functions take unix-cron schedules and the English-like forms `every 5 minutes`,
  `every 2 hours`, `every day 02:00` and `every monday,friday 09:00`. Intervals run on the clock
  (`:00`, `:05`, …).
