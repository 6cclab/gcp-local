# Pub/Sub with Terraform

`main.tf` is an ordinary Terraform config for Google Cloud. Nothing in it is specific to local-stack.
It creates two topics and three subscriptions: a pull subscription with a filter, retries and a
dead-letter topic, a push subscription, and one on the dead-letter topic. The IaC acceptance test
(`cmd/local-stack/terraform_test.go`) runs it with Terraform and OpenTofu.

Run it against local-stack:

```sh
local-stack start                 # in another terminal
local-stack terraform init        # once
local-stack terraform apply
local-stack terraform destroy
```

Use `local-stack tofu …` for OpenTofu.

The push subscription sends each message to `http://localhost:8080/pubsub`. If nothing listens
there, local-stack retries with backoff until the message expires, which is harmless.

Your application reaches the same topics through the client library, with
`PUBSUB_EMULATOR_HOST=localhost:9002` (`local-stack start` prints the line to export).

The override file, state file and `.gitignore` lines are the same as in the
[Cloud Storage example](../storage/README.md).
