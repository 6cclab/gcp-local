# Pub/Sub with Terraform

`main.tf` is an ordinary Terraform config for Google Cloud. Nothing in it is specific to gcp-local.
It creates two topics and three subscriptions: a pull subscription with a filter, retries and a
dead-letter topic, a push subscription, and one on the dead-letter topic. The IaC acceptance test
(`cmd/gcp-local/terraform_test.go`) runs it with Terraform and OpenTofu.

Run it against gcp-local:

```sh
gcp-local start                 # in another terminal
gcp-local terraform init        # once
gcp-local terraform apply
gcp-local terraform destroy
```

Use `gcp-local tofu …` for OpenTofu.

The push subscription sends each message to `http://localhost:8080/pubsub`. If nothing listens
there, gcp-local retries with backoff until the message expires, which is harmless.

Your application reaches the same topics through the client library, with
`PUBSUB_EMULATOR_HOST=localhost:9002` (`gcp-local start` prints the line to export).

The override file, state file and `.gitignore` lines are the same as in the
[Cloud Storage example](../storage/README.md).
