# Cloud Storage with Terraform

`main.tf` is an ordinary Terraform config for Google Cloud. Nothing in it is specific to local-stack.
The IaC acceptance test (`cmd/local-stack/terraform_test.go`) runs it with Terraform and OpenTofu.

Run it against local-stack:

```sh
local-stack start                 # in another terminal
local-stack terraform init        # once
local-stack terraform apply
local-stack terraform destroy
```

Use `local-stack tofu …` for OpenTofu.

For each command, local-stack adds `local_stack_override.tf` to the directory and removes it afterwards.
The override keeps state in `local-stack.tfstate` instead of your real backend, and points every
Google API at local-stack. Calls to any other host are blocked, except during `init`, which downloads
providers and modules.

Local runs create these files, so add them to `.gitignore`:

```gitignore
.terraform-local-stack/
local-stack.tfstate
local-stack.tfstate.backup
```
