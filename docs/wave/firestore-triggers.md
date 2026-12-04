# Firestore triggers (wave 1, slug firestore-triggers)

Functions already took Firestore events (BRIEF phase 7). This slice adds Eventarc triggers on
Firestore documents, retries, update masks, and moves event routing into the Firestore service.

## 1. README section draft

### Firestore triggers

A document change in Firestore runs functions and Eventarc triggers, as in Google Cloud.

- **Functions**: `google_cloudfunctions2_function` with an `event_trigger` of type
  `google.cloud.firestore.document.v1.{created,updated,deleted,written}` (or the `.withAuthContext`
  names). Filters: `database`, `document` (an exact path, or a pattern with
  `operator = "match-path-pattern"`: `users/{userId}`, `users/*/posts/**`, `users/{path=**}`) and
  `namespace`. `retry_policy = "RETRY_POLICY_RETRY"` retries a failed event.
- **Eventarc**: `google_eventarc_trigger` with `matching_criteria` for `type`, `database`,
  `namespace` and `document` (operator `match-path-pattern`), delivering to a Cloud Run service or
  an HTTP endpoint. Without `retry_policy.max_attempts = 1` a failed event is retried.
- The event is a CloudEvent whose data is a protobuf `google.events.cloud.firestore.v1.DocumentEventData`
  (`value`, `oldValue`, `updateMask`), with `content-type: application/protobuf`, `ce-document`,
  `ce-subject`, `ce-database`, `ce-namespace` and `ce-project`.
- Every write is seen, whoever makes it (client libraries, REST, Terraform's
  `google_firestore_document`, a function), because the events come from Google's emulator.
- Retries wait 10 seconds, doubling to 10 minutes, for up to 24 hours. They're kept in memory: a
  restart of local-stack drops events still waiting.

Not emulated: Datastore mode triggers, databases other than `(default)` are not tested,
`.withAuthContext` events carry no auth context (the emulator doesn't send one), and a trigger removed
from a running emulator stays registered there until it restarts (its events are dropped).

## 2. BRIEF phase draft (replaces the Triggers bullet of Phase 7 and the Firestore note of the Eventarc phase)

- **Triggers**: functions and Eventarc triggers take `google.cloud.firestore.document.v1.{created,
  updated,deleted,written}` (and `.withAuthContext`) with `database`, `document` (exact or
  `match-path-pattern`) and `namespace` filters. local-stack registers each with the emulator's
  trigger API (`eventarcTrigger`), and again each time the emulator starts. The emulator posts every
  change, with old and new values, to the Firestore port (`--functions_emulator` is local-stack's own
  port); local-stack decodes the base64 body to Eventarc's protobuf `DocumentEventData`, fills the
  update mask of an update (the emulator leaves it empty), fixes `ce-source`, and posts it to the
  trigger's target, a function or an Eventarc trigger, in the background. A trigger that retries
  (a function with `RETRY_POLICY_RETRY`, an Eventarc trigger without `max_attempts = 1`) is tried
  again with Eventarc's backoff, 10 seconds to 10 minutes, for 24 hours.
- **Why the emulator's own trigger support**: it sees every write with old and new values, from any
  client; a Listen stream per trigger would miss writes between a restart and a reconnect and has no
  old value, and a proxy would miss writes that reach the emulator any other way.
- **IaC**: `examples/terraform/firestore` adds an Eventarc trigger (`google_eventarc_trigger`, type
  `written`, document pattern `orders/{orderId}`) to a Cloud Run service, next to the function.

Not emulated: Datastore mode triggers, auth context on `.withAuthContext` events, retries that
survive a restart, removing a trigger from a running emulator.

Eventarc phase, "Not emulated" line: drop "Firestore" from the event types that aren't emulated,
drop "Firestore events reach functions directly", and keep "filter operators such as
`match-path-pattern`" for Pub/Sub and Cloud Storage triggers only (it works on Firestore's `document`).

## 3. Console needs

No new collections. Eventarc's trigger summary now has `Source` = `documents <path>` for Firestore
triggers (was `topic <id>` or `bucket <id>`), and `Event` = the Firestore event type. Eventarc's
provider list gained `firestore.googleapis.com`.

## 4. User-visible strings added

Eventarc:
- `local-stack matches the %s event filter exactly; the %s operator isn't emulated.`
- `local-stack matches event filters exactly; the %s operator isn't emulated for %s.`
- `A Firestore trigger filters on type, database, namespace and document; it takes no bucket or transport topic.`
- `Firestore events are delivered as application/protobuf; remove event_data_content_type or set it to that.`
- `Firestore isn't running, so local-stack can't deliver its events.`
- `Couldn't set up the Firestore trigger: %s`
- `local-stack routes Pub/Sub messages, Cloud Storage object events and Firestore document events; %s triggers aren't emulated.`
- `Provider %s isn't emulated: local-stack routes Pub/Sub, Cloud Storage and Firestore events.`
- Console source text: `documents %s`

Firestore (shared by functions and Eventarc):
- `Invalid document filter %q: use a path like users/{userId}, without a leading, trailing or doubled slash.`
- `Invalid document filter %q: wildcards need the match-path-pattern operator.`
- `Invalid document filter %q: write a wildcard as {name}, {name=*} or {name=**}.`
- `Firestore isn't set up to take trigger events.`
- Log line: `firestore: trigger %s: %s answered %d; the event is dropped`

Replaced (functions): `Cloud Run functions isn't running, so Firestore can't deliver events.` is gone.
