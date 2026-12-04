# Pub/Sub export subscriptions (wave 2: pubsub-export)

## 1. README section draft

### BigQuery and Cloud Storage subscriptions

A subscription with `bigquery_config` or `cloud_storage_config` writes its messages to a table or to
objects instead of waiting to be pulled. Create one with the client libraries, `gcloud`, or Terraform
(`google_pubsub_subscription` with `bigquery_config` / `cloud_storage_config`); there is nothing to
point anywhere new.

- **BigQuery** needs the `bigquery` service (Docker). The table must exist, named `project.dataset.table`.
  Without a schema option the row has a `data` column (STRING, BYTES or JSON); `write_metadata` adds
  `subscription_name`, `message_id`, `publish_time` and `attributes`. `use_table_schema` maps the
  message's JSON fields to columns; `use_topic_schema` takes the columns from the topic's schema.
  `drop_unknown_fields` leaves out fields the table lacks; without it the message stays in the
  subscription and `bigquery_config.state` turns `SCHEMA_MISMATCH`.
- **Cloud Storage** writes to a bucket in gcp-local's Cloud Storage. Messages are batched into one
  object per `max_duration` (default 5 minutes), `max_bytes` or `max_messages`, whichever comes first,
  and any open batch is written when gcp-local stops. Objects are named
  `<filename_prefix><datetime>_<random><filename_suffix>`; `filename_datetime_format` takes YYYY, MM,
  DD, hh, mm, ss (default `YYYY-MM-DDThh:mm:ss+00:00`). Text files have one message per line; Avro files
  hold the message data, with `write_metadata` the subscription, message ID, publish time and attributes.
- A message is acknowledged once it is written. If the table or bucket is missing, or the table can't
  take the message, it stays in the subscription and is retried with the retry policy's backoff
  (10 seconds to 10 minutes by default). The config's `state` says why: `NOT_FOUND`,
  `SCHEMA_MISMATCH`, then `ACTIVE` again after a write.
- Pull, streaming pull and a push endpoint on an export subscription are refused.

## 2. BRIEF phase draft

**Phase N: Pub/Sub export subscriptions**
Built:
- `bigquery_config` and `cloud_storage_config` subscriptions (`pkg/pubsub/export.go`,
  `exportrules.go`): an export loop beside the push loop leases messages, writes them, acks what
  was written and nacks the rest with the retry backoff. Config checks in `validateExport`.
- BigQuery: default `data` column, `write_metadata` columns, `use_table_schema`, `use_topic_schema`
  (Avro and Protocol Buffer topic schemas), `drop_unknown_fields`. `pkg/bigquery/insert.go` adds
  `TableColumns` and `InsertRows` (into an existing table; it never creates or widens one).
- Cloud Storage: batches by `max_duration`, `max_bytes`, `max_messages` on the service clock, flushed on
  stop; text or Avro (`write_metadata`, `use_topic_schema` for Avro topic schemas); object names as
  Pub/Sub forms them.
- `state` of each config: `ACTIVE`, `NOT_FOUND`, `SCHEMA_MISMATCH`.
- Wiring: `ps.SetBigQuery(bqSvc)` and `ps.SetStorage(...)` in `cmd/gcp-local/start.go`; nil means
  deliver nothing.
- IaC: `examples/terraform/pubsub-export` (`docker: true`).

Not emulated: Bigtable subscriptions, `service_account_email` (ignored), Avro files from a Protocol
Buffer topic schema, `write_metadata` together with `use_topic_schema` in Avro files, nested-record
checks for `drop_unknown_fields` (top-level fields only), `PERMISSION_DENIED` and the location-restriction
states, change data capture (`_CHANGE_TYPE`), checks that the table or bucket exists when the
subscription is created.

## 3. Console needs

Discovery collection `pubsub projects.subscriptions` already exists; the subscription form and detail
should show `bigqueryConfig` (table, useTopicSchema, useTableSchema, writeMetadata, dropUnknownFields,
state) and `cloudStorageConfig` (bucket, filenamePrefix, filenameSuffix, filenameDatetimeFormat,
textConfig / avroConfig, maxDuration, maxBytes, maxMessages, state). No new collections.

## 4. User-visible strings

- `Subscription %s writes its messages to %s. It can't be pulled; read them there.` (Pull, StreamingPull)
- `Subscription %s writes its messages to %s. It can't also push them.` (ModifyPushConfig)
- `A subscription can have only one of push_config, bigquery_config, cloud_storage_config and bigtable_config.`
- `gcp-local doesn't emulate Bigtable subscriptions.`
- `Exactly-once delivery works with pull subscriptions only. Turn it off to export to %s.`
- `bigquery_config.table %q isn't a table. Use project.dataset.table.`
- `bigquery_config can use the topic's schema or the table's schema, not both.`
- `bigquery_config.drop_unknown_fields needs use_topic_schema or use_table_schema.`
- `cloud_storage_config.bucket is the bucket's name, without gs://.`
- `cloud_storage_config.filename_suffix can't end in a slash.`
- `cloud_storage_config.filename_datetime_format: ...` (three reasons, see `checkDatetimeFormat`)
- `cloud_storage_config.max_duration must be between 1 and 10 minutes.`
- `cloud_storage_config.max_bytes must be between 1 KB and 10 GiB.`
- `cloud_storage_config.max_messages must be at least 1000.`
- `cloud_storage_config can write text or Avro, not both.`
- `Topic %s has no schema. Attach a schema to the topic, or turn use_topic_schema off.`
- `gcp-local writes Avro files from an Avro topic schema only.`
- Schema mismatch reasons are not shown to users (state only). Table and `table %q` messages in
  `bqRow` are kept in errors but not surfaced.
