# IAM and Secret Manager with Terraform

`main.tf` is an ordinary Terraform config for Google Cloud. Nothing in it is specific to gcp-local.
It creates an app's service account and key, a secret, a bucket and a topic, and grants the service
account access to each, plus a project-wide role. The IaC acceptance test
(`cmd/stackyard/gcp/terraform_test.go`) runs it with Terraform and OpenTofu.

Run it against gcp-local:

```sh
stackyard gcp start                 # in another terminal
stackyard gcp terraform init        # once
stackyard gcp terraform apply
stackyard gcp terraform destroy
```

Use `stackyard gcp tofu …` for OpenTofu.

`apply` takes about 30 seconds. The Google provider waits after creating a service account, a key
and each IAM grant, to allow for delays in real Google Cloud; gcp-local answers every call at once.

gcp-local stores the IAM policies so Terraform can manage them, but doesn't check them: every call
is allowed, whatever the policy says.

The key in `google_service_account_key.app` is a real RSA key in the usual JSON key file format, so
code that signs with it works. Google's token endpoint won't accept it.

The override file, state file and `.gitignore` lines are the same as in the
[Cloud Storage example](../storage/README.md).
