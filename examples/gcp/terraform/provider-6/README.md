# The Google provider 6.x

The other examples leave the provider unpinned, so they get the newest. This one pins `~> 6.0`, as
many real configs do, and uses the resources that version calls through its older client libraries:
the project's data and IAM, Service Usage, service accounts, a KMS key's IAM and a DNS record set.

Before 8.0 those clients add the API version to an endpoint that already ends in one, unless the
endpoint is `https://`, so gcp-local receives paths like `/v1/v1/projects/my-project/serviceAccounts`.
gcp-local serves them as the single version. The DNS client also takes `/dns/` out of the endpoint,
so `stackyard gcp terraform` sets the DNS endpoint to `/v1/dns/`, which leaves it a valid URL.

The IaC acceptance test (`cmd/stackyard/gcp/terraform_test.go`) runs it with Terraform and OpenTofu.

```sh
stackyard gcp start                 # in another terminal
stackyard gcp terraform init
stackyard gcp terraform apply
```
