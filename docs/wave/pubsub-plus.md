# Pub/Sub plus: snapshots and seek, schemas, exactly-once delivery

Hand-off for the lead: drafts to merge into README.md and BRIEF.md, the console's needs, and every
user-visible string this slice added.

## 1. README section draft

Add to the Pub/Sub part of the README (after what's emulated today):

> **Snapshots and seek.** `CreateSnapshot`, `GetSnapshot`, `ListSnapshots`, `UpdateSnapshot`,
> `DeleteSnapshot` and `Seek` work with the Google client libraries, `gcloud`-style REST calls and
> Terraform. A snapshot keeps the messages a subscription hadn't acknowledged when you took it, and
> every message published after. It expires 7 days after you take it, less the age of the oldest
> unacknowledged message, on local-stack's clock. Seeking to a snapshot or a time puts the
> subscription's backlog back as it was: messages published at or after the time (or kept by the
> snapshot) are unacknowledged again, earlier ones are acknowledged. To seek back to messages that were
> already acknowledged, set `retain_acked_messages` on the subscription (they're kept for
> `message_retention_duration`), or set `message_retention_duration` on the topic (a subscription can
> then seek to before it existed). Seeking drops every lease: messages out for delivery come back at
> once.
>
> **Schemas.** The Schema service works: create, get, list, delete, validate a schema or a message,
> and revisions (commit, rollback, list, delete a revision). Schemas are Avro or Protocol Buffers
> (`definition` as `.proto` text, or a compiled `FileDescriptorSet`), with JSON or binary encoding.
> A topic with `schema_settings` checks every message on publish and answers `INVALID_ARGUMENT`
> ("Invalid data in message: Message failed schema validation: ...") for one that doesn't fit, naming
> where it doesn't. Delivered messages carry `googclient_schemaname`, `googclient_schemaencoding` and
> `googclient_schemarevisionid`. `first_revision_id` and `last_revision_id` limit the revisions a
> topic accepts. Deleting a schema sets its topics' schema to `_deleted-schema_`; publishes to them
> aren't checked. Terraform: `google_pubsub_schema`, a topic's `schema_settings`.
>
> **Exactly-once delivery.** A subscription with `enable_exactly_once_delivery` hands out ack IDs that
> work once, until their ack deadline. `Acknowledge` and `ModifyAckDeadline` answer
> `FAILED_PRECONDITION` with an `ErrorInfo` detail naming each failed ack ID
> (`PERMANENT_FAILURE_INVALID_ACK_ID`), which is how the client libraries' `AckWithResult` learns an
> ack didn't count. A message isn't redelivered while a lease is held. Exactly-once works with pull
> subscriptions only (as in Google Cloud). Terraform: `enable_exactly_once_delivery`.

Terraform example: [`examples/terraform/pubsub-schema`](examples/terraform/pubsub-schema) (add it to
the README's list of examples).

## 2. BRIEF phase draft

Replace the Phase 2 "Not emulated" paragraph's first sentence and the "Stored and returned but
without effect" list as shown, and add the bullets under "Built:":

Built (additions to Phase 2):
- **Snapshots and seek**: create, get, list, update (labels, expire time), delete; seek to a
  snapshot or to a time. A snapshot saves the unacked messages when taken and keeps all later ones,
  by reading a per-topic message log that exists only while the topic has retention or a snapshot.
  Acked messages stay (`acked_at`) on subscriptions with `retain_acked_messages`, within
  `message_retention_duration`. Snapshots expire at 7 days less the oldest unacked message's age, on
  the injected clock. `ListTopicSnapshots`. A deleted topic's snapshots point at `_deleted-topic_`.
- **Schemas**: the Schema service with revisions, AVRO (hamba/avro for parsing; validation walks the
  parsed schema for Avro JSON and Avro binary) and PROTOCOL_BUFFER (protocompile for `.proto` text,
  `dynamicpb` for messages). Topic `schema_settings` (with revision range) validate on publish and
  add `googclient_schema*` attributes.
- **Exactly-once delivery**: per-ack-ID results through `ErrorInfo` details, ack IDs valid once and
  until the deadline, `exactly_once_delivery_enabled` in streaming-pull subscription properties.

Not emulated (replaces the old line): topic and subscription IAM is Phase 3 and done; BigQuery and
Cloud Storage subscriptions, single message transforms. Ack and deadline confirmations on the
streaming-pull stream itself for exactly-once subscriptions (the Go client acks with unary calls,
which do report results). Guesses to check against Google Cloud: the `ErrorInfo` reason
(`EXACTLY_ONCE_ACKID_FAILURE`), the wording of schema errors beyond the "Invalid data in message:
Message failed schema validation" prefix, publishes to a topic whose schema was deleted (not
validated here), the 7-day cap on `UpdateSnapshot`'s expire time, and exactly-once with a push
endpoint (refused here). Stored and returned but without effect: subscription expiration, message
storage policy, KMS keys, push authentication. (Topic retention and `retain_acked_messages` now
have effect.)

## 3. Console needs

From the discovery doc (`pubsub.googleapis.com`, v1):

- `projects.snapshots`: list (`GET /v1/projects/{p}/snapshots`), get, delete. Show topic, expire
  time, labels. Actions: create from a subscription (`PUT /v1/projects/{p}/snapshots/{id}` with
  `{"subscription": ...}`), and seek a subscription to a snapshot or time
  (`POST /v1/{subscription}:seek`).
- `projects.schemas`: list (`GET /v1/projects/{p}/schemas?view=FULL`), get (`?view=FULL`), delete,
  `projects.schemas.revisions`-style list (`GET /v1/{name}:listRevisions`). Show type, definition,
  revision ID and time. Actions: create (`POST /v1/projects/{p}/schemas?schemaId=`), commit
  (`POST /v1/{name}:commit`), rollback (`:rollback`), delete a revision (`:deleteRevision`), validate
  a message (`POST /v1/projects/{p}/schemas:validateMessage`).
- Topics: show `schemaSettings` (schema, encoding, first and last revision). Subscriptions: show
  `enableExactlyOnceDelivery` and `retainAckedMessages`.
- `Backlogs` (pkg/pubsub/inspect.go) now counts only unacknowledged messages; retained acked
  messages aren't in it.

## 4. User-visible strings added

Errors (gRPC status message, also the REST `error.message`):

Schemas and topics:
- `Resource not found (resource=<id>).` (NotFound, for a schema, as for topics)
- `Revision <rev> of schema <id> not found.`
- `A new revision keeps the schema's type, <TYPE>.`
- `revision_id is required.`
- `Revision <rev> is the only revision of schema <id>. Delete the schema instead.`
- `schema_settings.encoding must be JSON or BINARY.`
- `schema_settings.<first_revision_id|last_revision_id>: schema <id> has no revision <rev>.`
- `schema_settings.first_revision_id is newer than last_revision_id.`
- `Invalid data in message: Message failed schema validation: <where>: expected <what>.` (the detail
  varies: `$.total: expected an integer`, `$: field "qty" is missing`, `"OLD" isn't a symbol of Kind`,
  `$.note: expected an object with one key naming the union branch`, `"int" isn't a branch of the
  union`, `<n> unread bytes after the value`, `the data ends before the value does`, `enum index <n>
  is out of range for <name>`, `union index <n> is out of range`, `a boolean must be 0 or 1`, `a block
  holds too many items`, `extra data after the JSON value`, plus protobuf's and encoding/json's own
  messages)
- `The Avro schema definition is empty.`
- `Invalid Avro schema definition: <cause>.`
- `The Protocol Buffer schema definition is empty.`
- `Invalid Protocol Buffer schema definition: <cause>.`
- `Invalid Protocol Buffer schema definition: it declares no message.`
- `imports of "<file>" aren't supported` (inside the line above)
- `Invalid compiled Protocol Buffer schema: <cause>.`
- `The root message "<name>" isn't in the compiled schema.`
- `The root message "<name>" isn't a message.`
- `The schema type must be PROTOCOL_BUFFER or AVRO.`
- `The encoding must be JSON or BINARY.`

Snapshots and seek:
- `Subscription <id>'s topic was deleted, so it can't be snapshotted.`
- `Subscription <id> has an unacknowledged message older than 7 days, which a snapshot can't hold.
  Acknowledge or seek past it first.`
- `expire_time must be in the future and at most 7 days from now.`
- `A seek needs a time or a snapshot.`
- `Snapshot <id> is of topic <id>, but subscription <id> is on topic <id>.`
- `Resource already exists in the project (resource=<id>).` (AlreadyExists, for snapshots and schemas)

Exactly-once delivery:
- `Exactly-once delivery works with pull subscriptions only. Remove the push endpoint or turn
  exactly-once delivery off.` (create or update a subscription)
- `Exactly-once delivery works with pull subscriptions only. Turn exactly-once delivery off to use a
  push endpoint.` (ModifyPushConfig)
- `Some of the ack IDs in the request failed. The error details say which, and why.`
  (FAILED_PRECONDITION on Acknowledge and ModifyAckDeadline; the `ErrorInfo` has reason
  `EXACTLY_ONCE_ACKID_FAILURE`, domain `pubsub.googleapis.com`, and one `PERMANENT_FAILURE_INVALID_ACK_ID`
  metadata entry per failed ack ID)

Removed: `local-stack doesn't emulate exactly-once delivery.`

Attributes added to delivered messages: `googclient_schemaname`, `googclient_schemaencoding`,
`googclient_schemarevisionid`.

## 5. Shared files touched

`go.mod` and `go.sum` (github.com/hamba/avro/v2 v2.31.0, github.com/bufbuild/protocompile v0.14.1 and
their dependencies), `cmd/local-stack/terraform_test.go` (one entry in `examples`),
`cmd/local-stack/terraform_pubsub_test.go` (new), `examples/terraform/pubsub-schema/main.tf` (new).
