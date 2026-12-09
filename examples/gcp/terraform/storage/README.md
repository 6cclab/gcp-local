# Cloud Storage with Terraform

`main.tf` is an ordinary Terraform config for Google Cloud. Nothing in it is specific to gcp-local.
The example creates a CMEK bucket with Autoclass and soft delete, an HNS bucket and folder,
and a daily CSV inventory report configuration.
The IaC acceptance test (`cmd/stackyard/gcp/terraform_test.go`) runs it with Terraform and OpenTofu.

Run it against gcp-local:

```sh
stackyard gcp start                 # in another terminal
stackyard gcp terraform init        # once
stackyard gcp terraform apply
stackyard gcp terraform destroy
```

Use `stackyard gcp tofu …` for OpenTofu.

For each command, gcp-local adds `gcp_local_override.tf` to the directory and removes it afterwards.
The override keeps state in `gcp-local.tfstate` instead of your real backend, and points every
Google API at gcp-local. Calls to any other host are blocked, except during `init`, which downloads
providers and modules.

Local runs create these files, so add them to `.gitignore`:

```gitignore
.terraform-gcp-local/
gcp-local.tfstate
gcp-local.tfstate.backup
```
