# Firebase functions with the Firebase CLI

An ordinary Firebase project with four 2nd gen functions. Nothing in it is specific to gcp-local:

- `hello`, an HTTP function anyone can call.
- `onOrder`, which runs for each message published to the `orders` topic.
- `nightly`, which runs every day at 02:00 through a Cloud Scheduler job.
- `onUser`, which runs for each new document in the `users` collection.

`TestFirebaseDeploy` in `cmd/gcp-local/firebase_e2e_test.go` deploys it when
`GCP_LOCAL_DOCKER_TESTS=1` is set and the Firebase CLI and npm are installed.

## Run it

You need the Firebase CLI (`npm install -g firebase-tools`) and Docker running: gcp-local builds
functions with Google's buildpacks and runs them in containers.

```sh
gcp-local start                         # in another terminal
(cd functions && npm install)
gcp-local firebase deploy --only functions
curl 'localhost:9003/my-project/europe-west1/hello?name=you'
```

`gcp-local firebase` runs your `firebase` with every Google API it calls pointed at gcp-local. It
doesn't use your Firebase login, and calls to other hosts are blocked.

`onUser` needs the project's Firestore database, as on Google Cloud. Create it once before the first
deploy:

```sh
curl -X POST 'localhost:9007/v1/projects/my-project/databases?databaseId=(default)' \
  -H 'Content-Type: application/json' -d '{"locationId":"europe-west1","type":"FIRESTORE_NATIVE"}'
```

Then set each function off and read what it logged:

```sh
curl -X POST localhost:9002/v1/projects/my-project/topics/orders:publish \
  -H 'Content-Type: application/json' \
  -d "{\"messages\":[{\"data\":\"$(printf '{"id":42}' | base64)\"}]}"
curl -X POST 'localhost:9007/v1/projects/my-project/databases/(default)/documents/users?documentId=ana' \
  -H 'Content-Type: application/json' -d '{"fields":{"name":{"stringValue":"Ana"}}}'
curl -X POST localhost:9010/v1/projects/my-project/locations/europe-west1/jobs/firebase-schedule-nightly-europe-west1:run
```

What each function logged is on the console's Logs page (`http://localhost:9000/_gcp-local/`).

## How long it takes

The first deploy builds each function, which takes about a minute on an Apple Silicon Mac (the
[functions example](../terraform/functions/README.md#how-long-it-takes) has the details). A deploy
with no changes takes a few seconds: the Firebase CLI skips functions whose source hasn't changed.

## What's different from Google Cloud

- Function URLs are `http://localhost:9003/PROJECT/REGION/FUNCTION`.
- Only 2nd gen functions deploy. Firebase Extensions, Runtime Config (`functions.config()`) and
  Firebase Hosting rewrites aren't emulated.
- With IAM enforcement on, deploys run as `gcp-local:admin`. The Firebase CLI sends local
  addresses its emulator token (`owner`), which gcp-local takes as admin, never your own
  credentials.
- Projects count as on the Blaze plan, with no billing account.
- Scheduled functions take unix-cron schedules and the English-like forms `every 5 minutes`,
  `every 2 hours`, `every day 02:00` and `every monday,friday 09:00`. Intervals run on the clock
  (`:00`, `:05`, …).
