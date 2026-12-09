# Pub/Sub with Terraform

`main.tf` is an ordinary Terraform config for Google Cloud. Nothing in it is specific to gcp-local.
It creates two topics and four subscriptions. The orders topic has a KMS key and an in-transit
storage policy. The subscriptions include filtered pull with dead-letter routing, OIDC push
with an expiration policy, Bigtable export and a pull subscription on the dead-letter topic. The IaC acceptance test
(`cmd/stackyard/gcp/terraform_test.go`) runs it with Terraform and OpenTofu.

Run it against gcp-local:

```sh
stackyard gcp start                 # in another terminal
stackyard gcp terraform init        # once
stackyard gcp terraform apply
stackyard gcp terraform destroy
```

Use `stackyard gcp tofu …` for OpenTofu.

The push subscription sends each message to `http://localhost:8080/pubsub`. If nothing listens
there, gcp-local retries with backoff until the message expires. The token audience is the push
endpoint. To deliver to Bigtable, provision a table with `data` and `pubsub_metadata` column
families and set `bigtable_table` to its resource name. The subscription can be provisioned
before the destination table exists in gcp-local.

Your application reaches the same topics through the client library, with
`PUBSUB_EMULATOR_HOST=localhost:9002` (`stackyard gcp start` prints the line to export).

The override file, state file and `.gitignore` lines are the same as in the
[Cloud Storage example](../storage/README.md).
