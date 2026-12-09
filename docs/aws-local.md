# aws-local

AWS services on your machine, for development and tests. One binary serves IAM, STS, S3, SQS, SNS, SES,
DynamoDB, KMS, Secrets Manager, SSM Parameter Store, CloudWatch Logs, Kinesis Data Streams,
EventBridge, Data Firehose, Lambda, Step Functions, CloudFormation, RDS, and EKS, all on one port. The AWS SDKs, the AWS CLI, Terraform and
OpenTofu work against it unchanged.

It's a development tool. Signature verification and IAM enforcement are opt-in.

## Install

aws-local is part of stackyard: install it as [the README](../README.md#install) says, then turn
AWS on:

```sh
curl -fsSL https://raw.githubusercontent.com/6cclab/stackyard/main/install.sh | sh
stackyard config clouds gcp,aws     # or just aws
```

`stackyard aws start` also starts it without turning it on. DynamoDB, Lambda, RDS, and EKS need
Docker.

## Start

```sh
stackyard aws start
```

```
aws-local is running (pid 4242). Press Ctrl+C to stop.

  Endpoint  http://localhost:4566    export AWS_ENDPOINT_URL=http://localhost:4566
  Console   http://localhost:4566/_aws-local/
  DNS       udp://localhost:4566
  Services  iam, sts, s3, sqs, sns, dynamodb, kms, secretsmanager, ssm, logs, kinesis, events, firehose, lambda, states, apigateway, apigatewayv2, route53, elasticloadbalancing
  Account   000000000000 (or the 12-digit access key you sign with)
  Region    us-east-1 (or the one you sign for)

State: /Users/you/.aws-local
```

`stackyard aws status` shows whether it's running, its settings, and the local URLs for
active load balancer listeners. `stackyard aws stop` stops it.

## Use it from code

Current AWS SDKs and the AWS CLI v2 send every service to `AWS_ENDPOINT_URL`. `stackyard aws env`
prints that and the rest of what a shell needs:

```sh
eval "$(stackyard aws env)"
aws s3 mb s3://uploads
aws sqs create-queue --queue-name jobs
```

```
unset AWS_PROFILE
export AWS_ENDPOINT_URL='http://localhost:4566'
export AWS_ACCESS_KEY_ID='test'
export AWS_SECRET_ACCESS_KEY='test'
export AWS_REGION='us-east-1'
export AWS_DEFAULT_REGION='us-east-1'
export AWS_EC2_METADATA_DISABLED='true'
export AWS_LOCAL_DNS_PORT='4566'
```

It unsets `AWS_PROFILE` and sets placeholder keys, so even in a shell set up for real AWS, a call
meant for aws-local can't reach AWS or carry your real credentials. When aws-local isn't running, `env` still prints
the variables, says on stderr that calls will fail until you start it, and exits with status 3.
`stackyard aws env --unset` prints the lines that undo it.

For S3, use path-style addressing (`s3_use_path_style = true` in Terraform, `addressing_style:
"path"` in boto3, `UsePathStyle` in Go). Virtual-hosted requests work too when the host is
`<bucket>.s3.<anything>` or `<bucket>.localhost` and resolves to aws-local.

Some calls go to a name under `localhost` even with `AWS_ENDPOINT_URL=http://localhost:4566`: the
SDKs send S3 Control calls (bucket tags, which Terraform reads that way, access points, Batch
Operations) to `<account>.localhost`, and function URLs and API Gateway stages answer at names
such as `<id>.lambda-url.<region>.localhost`. macOS, and Linux with systemd-resolved, send every
`*.localhost` name to `127.0.0.1`. Elsewhere, such as a plain container or a CI runner, add the
names you use to `/etc/hosts`; for the default account that's `127.0.0.1 000000000000.localhost`.

Kinesis enhanced fan-out uses an HTTP event stream. To use HTTP/2 with the Go SDK,
give the Kinesis client a transport that uses cleartext HTTP/2 with prior knowledge.
Use this transport with the local `http://` endpoint.

```go
protocols := new(http.Protocols)
protocols.SetUnencryptedHTTP2(true)
client := kinesis.NewFromConfig(cfg, func(o *kinesis.Options) {
    o.HTTPClient = &http.Client{Transport: &http.Transport{Protocols: protocols}}
})
```

`SubscribeToShard` also accepts HTTP/1.1 chunked connections.

## Send traffic through a load balancer

The ELBv2 API returns AWS-style DNS names. For local traffic, use the listener URL printed by
`stackyard aws status`. The same information is available from `GET /_aws-local/elb/listeners` on the
edge. Each listener binds to loopback and keeps its allocated port across restarts when that port
is free. New ports come from 48000–48999. The configured listener port remains the port reported by
the ELBv2 API. Host rules also match a name with `.localhost` appended. For example, use
`Host: api.example.test.localhost` with a rule for `api.example.test`.

For an authenticated listener, register its local HTTPS URL plus `/oauth2/idpresponse` as an
allowed callback with the identity provider. Cognito requires a user pool domain, a client
with a secret and the authorization-code flow, and a confirmed user with a permanent password.
OIDC token and user-info endpoints must resolve to loopback or private addresses. The listener
sets `AWSELBAuthSessionCookie` and forwards `x-amzn-oidc-*` headers after sign-in. To verify the
claims signature locally, fetch the PEM public key at `/_aws-local/elb/auth-keys/<kid>` on the
edge. Sessions and signing keys are recreated when aws-local restarts.

With IAM enforcement enabled, a Lambda target must allow `elasticloadbalancing.amazonaws.com` to
invoke it from the target group ARN.

HTTPS and TLS listeners use ACM certificates. Use the certificate hostname for SNI and map it to
loopback when testing. Trust the local CA from the `CertificateChain` returned by ACM
`GetCertificate` for an issued certificate. Additional listener certificates are selected by
hostname and client compatibility. The default certificate handles requests without a matching SNI
name. HTTPS mutual authentication in `verify` mode uses a PEM CA bundle read from S3.

TLS policies set the minimum TLS version from the policy name. Legacy policies start at TLS 1.0,
and TLS 1.1, TLS 1.2 and TLS 1.3 policies raise the minimum accordingly. Pre-TLS 1.3 suites use
AES-GCM with ECDHE. Unrestricted policies also allow selected AES-CBC suites, and legacy policies
without forward-secrecy requirements allow selected RSA key-exchange suites. Go selects the TLS 1.3
cipher suites.

ALB access logging writes gzip objects every five minutes on the service clock to
`[prefix/]AWSLogs/ACCOUNT/elasticloadbalancing/REGION/YYYY/MM/DD/`. With IAM enforcement enabled,
allow `logdelivery.elasticloadbalancing.amazonaws.com` to perform `s3:PutObject` under that prefix.
The files follow the [ALB access log field order](https://docs.aws.amazon.com/elasticloadbalancing/latest/application/load-balancer-access-logs.html).
Processing times use `-1`, byte counts cover bodies, and unavailable fields use `-`.

The [ELB Terraform example](../examples/aws/terraform/elb/) creates HTTP and HTTPS listeners, ALB
access logging, Lambda and IP targets, an ECS service, an Auto Scaling attachment and a TCP NLB.
The [ACM Terraform example](../examples/aws/terraform/acm/) uses a Route 53 CNAME to validate a
requested certificate.

## Accounts and regions

There's no sign-up: the access key you sign with picks the account.

- A 12-digit access key acts as the root of that account: `AWS_ACCESS_KEY_ID=111111111111`.
- Other placeholder keys select account `000000000000`. An unsigned request defaults to that account for routing.
- Keys issued by aws-local (STS `AssumeRole` and its siblings, IAM `CreateAccessKey`) act as the
  identity they were issued for. Assuming a role in another account switches to that account.
- The region is the one in the request's signature, or `default_region` (`us-east-1`) if there's
  none.

Each account has its own SQLite database under `accounts/<id>/` in the state directory. Regional
services keep their regions apart; IAM is global per account, as in AWS.

## How requests are routed

Every service shares one port, so the edge works out which service each request is for:

1. An `X-Amz-Target` header names a JSON protocol operation (`AmazonSQS.SendMessage`,
   `DynamoDB_20120810.PutItem`).
2. Otherwise, the service in the SigV4 credential scope (`Authorization` header or
   `X-Amz-Credential`).
3. Otherwise, an unsigned form with an `Action` goes to the service that has that action (STS
   `AssumeRoleWithWebIdentity` needs no credentials).
4. Anything else is S3: path-style or virtual-hosted requests, presigned URLs, and unsigned reads of
   public objects.

A request for a service aws-local doesn't emulate gets an error in that protocol's shape, such as
`aws-local doesn't emulate AWSGlue.`

## Outbox

SES email, SES `bounce`, `feedback`, `workmail` and `connect` messages from receipt rules and feedback, SNS email, SMS (including sandbox one-time passwords) and mobile push messages, and Cognito's verification codes, temporary passwords and MFA codes (`service=cognito`) are recorded locally. The
console API lists records newest first for one account and region. The optional
`service`, `kind` and `to` parameters filter by exact value. Raw email bytes
appear as base64 in `Raw`. A pending SNS email subscription records a
confirmation message whose `Attributes.SubscribeURL` can be fetched locally.

```sh
outbox=http://localhost:4566/_aws-local/api/v1/accounts/000000000000/regions/us-east-1/messages
curl "$outbox"
curl "$outbox?service=ses&kind=email&to=recipient%40example.test"
curl -X DELETE "$outbox"
```

DELETE clears all records in that account and region and returns HTTP 204.

## Terraform and OpenTofu

```sh
stackyard aws terraform init
stackyard aws terraform apply
stackyard aws tofu plan
```

`stackyard aws terraform` and `stackyard aws tofu` run the tool with the AWS provider pointed at aws-local,
without editing your configuration. For the length of the command they add
`aws_local_override.tf`, which keeps state in `aws-local.tfstate` (never your real backend), signs
with a placeholder key and sends every AWS API call to aws-local. Calls to any other host are
blocked, except during `init`, which downloads providers and modules. Run `init` once first.

The examples in `examples/aws/terraform/` (S3, S3 access points in a VPC, messaging, DynamoDB, Lambda, ECS, Kinesis, IAM, IAM virtual MFA devices, secrets,
Cloud Map, events) each apply, show no changes on a second plan, import, and destroy cleanly with both tools;
the acceptance tests in `cmd/stackyard/aws` check that, every night in CI (see Development in the README).

## The console

`http://localhost:9500/` is the console for every cloud when you use `stackyard start` (or
`stackyard console`); aws-local's own address is `http://localhost:4566/_aws-local/`. gcp-local
serves the same app. It opens on a
page that lists every account of aws-local and every project of gcp-local, with a search box; an
account opens in the console's default region. A cloud that isn't running shows the command that
starts it, with a copy button, and the page looks again when you return to the window; one that
isn't turned on either isn't listed. The logo goes to this page.

The Cloud menu in the top bar switches between the two: it opens the other cloud's console at its
default project or account, or shows the command that starts it, and links to the page of all
projects and accounts. The account and region pickers set the scope.

- **Overview**: the services, resource counts, errors in logs in the last hour, and container and state-directory metrics.
- **Resources**: list, open, edit in place or as JSON, create and delete. Changes run the service's
  own operation, as an SDK call does, so they're validated the same way.
- **Logs**: CloudWatch Logs events across log groups, with filter patterns.
- **Terraform**: what `aws-local.tfstate` manages, with a warning before you change a managed
  resource.
- **Actions**: upload, download and delete S3 objects; send, receive and delete SQS messages;
  publish to SNS; save and read secrets and parameters; scan, add and delete DynamoDB items; send
  Firehose records; send and read Kinesis records; invoke a Lambda function with your own event or
  an S3, SQS or EventBridge sample, and see its result and log lines.

## Services

| Service | What works | What doesn't |
|---|---|---|
| IAM, STS | Users, groups, roles, policies, instance profiles, access keys, OIDC providers, virtual MFA devices (`CreateVirtualMFADevice`, `EnableMFADevice`, `ResyncMFADevice`, `DeactivateMFADevice`, `ListMFADevices`, `ListVirtualMFADevices`, `DeleteVirtualMFADevice`, tags); `GetCallerIdentity`, `AssumeRole` and its siblings. `GetSessionToken` and `AssumeRole` with `SerialNumber` and `TokenCode` check a real time-based one-time password (RFC 6238, SHA-1, six digits) on the service clock | Policy and trust checks depend on the IAM mode. A code is right for its own 30-second step and the one on either side, and works once; `EnableMFADevice` takes two consecutive codes. `QRCodePNG` is empty (the seed is in `Base32StringSeed`). Only virtual devices exist: no hardware MFA, U2F or passkeys, and no MFA for the account root. Without IAM, STS takes any six-digit code |
| Organizations, Account Management | One organization per aws-local home, with roots, OUs, account creation and ID-based invitations, moves, removal, suspension, tags, policy attachments, delegated administrators, trusted service access and alternate contacts | Tag policy inheritance is available through `DescribeEffectivePolicy`. Tag, backup and AI opt-out policies and trusted-service settings are stored without applying service behavior. Billing and Control Tower are outside the emulator scope. |
| IAM Identity Center | One instance per organization, with Identity Store users, groups and memberships. Permission sets provision IAM roles with managed and inline policies and permissions boundaries. The local device-code flow trades an assignment for STS credentials. | Local login automatically approves the named user. Portal account and role discovery, PKCE, external identity providers and token refresh are outside the emulator scope. |
| S3 | Buckets, versioned objects, multipart uploads, presigned URLs (expiry checked), tags, CORS, access points addressed by alias or ARN, bucket and object ACLs, and notifications to SQS, SNS, Lambda and EventBridge. The service clock applies lifecycle expiration, storage-class transitions and multipart aborts. GET and HEAD report expiration dates and rule IDs. **Intelligent-Tiering:** an `INTELLIGENT_TIERING` object moves down the tiers by the time since its last GET: Infrequent Access after 30 days, Archive Instant Access after 90, and Archive Access and Deep Archive Access after the days the bucket's Intelligent-Tiering configuration names (90 to 730 and 180 to 730, matched by its filter). A GET returns the object to Frequent Access. Archived tiers, `GLACIER` and `DEEP_ARCHIVE` refuse GET and CopyObject with `InvalidObjectState` until `RestoreObject` finishes on the service clock (5 minutes to 48 hours by tier); HEAD shows `x-amz-archive-status` and `x-amz-restore`. **Express One Zone:** directory buckets (`name--azid--x-s3`) through CreateBucket with `Bucket.Type=Directory`, `CreateSession` (the SDKs open sessions themselves), `ListDirectoryBuckets`, zonal endpoint hosts (`name--azid--x-s3.s3express-azid.region.localhost`), the `EXPRESS_ONEZONE` class, `ListObjectsV2` with the `/` delimiter and prefixes that end in `/`, and AWS's refusals (no versioning, ACLs, object tags, `ListObjects` or notifications; copies only between directory buckets). IAM checks `s3express:CreateSession` for object requests. **Multi-Region Access Points:** create, describe the asynchronous operation (`IN_PROGRESS` for 2 seconds on the service clock), get, list, delete, policy and traffic dials. Requests to the alias host (`ALIAS.mrap.accesspoint.s3-global.localhost`) or the ARN go to the first bucket whose Region has a dial above 0, and SigV4A-signed requests are accepted. **Object Lambda:** access points that call a Lambda function for GetObject (the function gets AWS's event with `getObjectContext`, and answers with `WriteGetObjectResponse`), and for HeadObject, ListObjects and ListObjectsV2 (the function's JSON response is the answer). **Batch Operations:** `CreateJob` with a CSV or S3 Inventory manifest and `S3PutObjectCopy`, `S3PutObjectTagging`, `S3DeleteObjectTagging`, `S3PutObjectAcl` (canned ACLs), `S3InitiateRestoreObject` or `LambdaInvoke`. A job goes New, Preparing, Suspended (with `ConfirmationRequired`) or Ready, Active, Complete, one step for each second on the service clock. `DescribeJob`, `ListJobs`, `UpdateJobStatus`, `UpdateJobPriority` and the completion report CSV work. Tasks run as the job's role under IAM enforcement | An access point with a `VpcConfiguration` answers only requests through a VPC endpoint in that VPC (see [VPC endpoints](#vpc-endpoints)), and, with IAM enforcement on, a VPC endpoint's policy must allow the access point's ARN. Multi-Region Access Point policies and Object Lambda access point policies are stored without being applied. Multi-Region Access Points don't replicate or measure latency. The presigned URL an Object Lambda function gets acts as the account root of the supporting access point. A directory bucket's policy is stored but not evaluated, and its sessions don't expire. aws-local can't check SigV4A signatures or session signatures, so with signature checking on it refuses requests signed either way; Multi-Region Access Points and directory buckets need signature checking off (the default). `S3ReplicateObject`, `S3ComputeObjectChecksum`, `S3PutObjectRetention`, `S3PutObjectLegalHold`, `S3UpdateObjectEncryption`, generated manifests and job tags are refused. `RestoreObject` doesn't send restore events, or run Select restores. Storage Lens and S3 on Outposts aren't emulated |
| VPC | Default VPC and three default subnets per account and region, CIDRs, DNS attributes, private IPv4 allocation, ENIs, Elastic IPs, route tables, gateways, security groups and rules, ACLs, endpoints (a request to an endpoint's name carries `aws:SourceVpce` and `aws:SourceVpc`, is checked against the endpoint's policy, and reaches S3 access points that take only VPC traffic; see [VPC endpoints](#vpc-endpoints)), peering, DHCP options, prefix lists, and flow log configuration | Routing, filtering, and flow log delivery are stored configuration only. Docker guests use Docker networking. A request is "through" an endpoint only by the host name it uses; aws-local doesn't tell which VPC or container sent it. |
| EC2 | Instance lifecycle, Docker boot scripts and console output, IMDSv2 with instance-profile STS credentials, public and registered AMIs, key pairs, EBS metadata and launch templates | Docker mounts the boot volume at `/mnt/disks/boot`. Additional EBS volumes, attachments, snapshots, and custom AMIs track metadata without copying disk contents. User data runs as a root shell script on first boot. |
| EC2 Auto Scaling | Docker-backed groups from EC2 launch templates or launch configurations, AZ-aware resizing, EC2 health replacement, standby, instance and target group attachment, scale-in protection and termination policies, scaling activities, simple, step and target tracking policies, timezone-aware schedules, lifecycle hooks, SNS notifications, EventBridge events, rolling instance refresh and warm pools | Launches use the first mixed-instances override. The rest of the mixed instances policy, predictive scaling, capacity reservations, ELB health as an Auto Scaling replacement signal, group metric collection settings, and advanced instance refresh preferences including checkpoints are stored. A hibernated warm-pool instance uses EC2 stop and start without preserving memory. |
| SQS | Standard and FIFO queues, delays, visibility, long polling, dead-letter redrive, message move tasks; JSON and query protocols | |
| SNS | Standard and FIFO topics, filter policies, delivery to SQS, Lambda, Firehose and HTTP(S) with retries. Email and email-json confirmation and delivery, SMS, and mobile push use the outbox. The SMS sandbox (see [Sandboxes](#sandboxes)): `CreateSMSSandboxPhoneNumber` puts the one-time password in the outbox, and SMS goes only to verified numbers. `SetSMSAttributes` checks `DefaultSMSType`, `MonthlySpendLimit` and `DeliveryStatusSuccessSamplingRate`. A `MonthlySpendLimit` stops SMS once the month's messages in the outbox, at a flat $0.01 each on the service clock, reach it | Mobile platform credentials, `DefaultSenderID`, `UsageReportS3Bucket` and `DeliveryStatusIAMRole` are stored, not applied. Nothing opts a number out (AWS does that when a phone replies STOP), so `ListPhoneNumbersOptedOut` is empty. The sandbox is off unless you turn it on |
| SES | SES v1 and v2 share identities, templates, configuration sets and the email outbox. Identities verify immediately. Sends require a verified sender address or domain. Configuration sets publish Send, Delivery, Bounce and Complaint events to SNS, Firehose and EventBridge. Identity notification topics (Bounce, Complaint, Delivery) get SES's notification JSON, with the original headers when `SetIdentityHeadersInNotificationsEnabled` is on; with no topic, bounces and complaints go to the sender as `feedback` messages in the outbox. The mailbox simulator addresses `success@`, `ooto@`, `bounce@`, `complaint@` and `suppressionlist@` at `simulator.amazonses.com` (with or without a `+label`) give the event their name says. The account suppression list (`PutSuppressedDestination` and the other v2 operations, `PutAccountSuppressionAttributes`) is applied: a suppressed address gets a bounce event with subtype `OnAccountSuppressionList` and no outbox entry. A configuration set's `SuppressionOptions` override the account's reasons, and its `SendingOptions` (v2) or `ReputationOptions.SendingEnabled` (v1) stop sending. The sandbox and quota: see [Sandboxes](#sandboxes). A local SMTP listener receives mail (see [Receiving mail in SES](#receiving-mail-in-ses)) | Receipt rule spam, virus, SPF, DKIM and DMARC verdicts are always `PASS`, and a rule with `TlsPolicy` `Require` never matches, because the listener has no TLS. WorkMail and Amazon Connect actions write to the outbox. `DeliveryOptions.TlsPolicy`, tracking, VDM and archiving options and dedicated IPs are stored, not applied. Mail Manager isn't emulated. Nothing is sent to real addresses |
| Cognito | User pools support sign-up, confirmation, password and SRP sign-in, custom challenges, refresh and revoke, password resets, SMS and TOTP MFA, remembered devices, WebAuthn passkeys in `USER_AUTH`, groups, clients, resource servers, domains, user filters, and Lambda triggers. The hosted UI serves sign-in, sign-up, confirmation, password recovery and logout under `<endpoint>/<poolId>`. It supports authorization code with S256 or plain PKCE, implicit sign-in, OIDC, OIDC-compatible social providers and signed SAML responses. The issuer serves OpenID discovery, JWKS, token, revocation and userInfo endpoints. User pools enforce password history and pending email or phone verification, accept CSV import jobs, and support audit and enforced threat protection. Identity pools exchange user pool ID tokens for STS credentials using the configured role mapping. | Hosted pages use local issuer paths. Classic CSS and image branding and a subset of managed login styling are applied. WebAuthn uses the configured relying party and the edge or an app callback origin. SAML supports service-provider-initiated sign-in, and social providers need an OIDC issuer that returns a verifiable ID token. Import jobs complete on a stack tick and create users in `RESET_REQUIRED`. Credential-hash imports are outside the emulation. Threat protection uses a local rule and a small password list. Notification templates are stored. External identity pool logins and Cognito Sync are outside the emulation. Email and SMS use the outbox. |
| DynamoDB | Amazon's DynamoDB Local in Docker: tables, items, queries, transactions, TTL, streams; tags, PITR settings and resource policies added by aws-local | Only what DynamoDB Local supports |
| KMS | Symmetric, RSA, ECDSA and HMAC keys with real cryptography, aliases, data keys, grants (`CreateGrant`, `ListGrants`, `ListRetirableGrants`, `RetireGrant`, `RevokeGrant`) | Key policy checks depend on the IAM mode. With IAM enforcement on, a grant lets its grantee do the listed operations with no key policy or IAM statement, subject to `EncryptionContextEquals` and `EncryptionContextSubset`, and its retiring principal can retire it. An explicit deny still wins. `CreateGrant` sets the `kms:GranteePrincipal`, `kms:RetiringPrincipal`, `kms:GrantOperations`, `kms:GrantConstraintType` and `kms:GrantIsForAWSResource` condition keys. A grant token that aws-local didn't issue is refused (checked with IAM enforcement on); a valid one adds nothing, because grants take effect at once. With enforcement off, grants are stored and nothing is checked |
| Secrets Manager | Secrets, versions and stages, encrypted at rest and under a KMS key when given, rotation through the rotation function's four steps (`createSecret`, `setSecret`, `testSecret`, `finishSecret`) | `RotateSecret` runs the steps before it returns, with `RotateImmediately` (the default), and the schedule (`AutomaticallyAfterDays`, or `ScheduleExpression` as `rate()` or `cron()`) runs them on the service clock. The function moves `AWSCURRENT` itself, as in AWS. A failed step stops the run, leaves `AWSPENDING` where the function put it and doesn't change `LastRotatedDate`; `RotateSecret` still succeeds and the failure is kept (Go: `RotationError`). A failed scheduled rotation waits an hour before the next try. Under IAM enforcement the function's resource policy must allow `secretsmanager.amazonaws.com`, or `RotateSecret` fails with `AccessDeniedException`. `Duration` is stored, not applied. Managed rotation for RDS-owned secrets isn't built: TODO once `pkg/aws/rds` exists, rotate the master password of an instance with `ManageMasterUserPassword` |
| Systems Manager | Parameter Store with String, StringList and SecureString parameters, history, labels, paths and tags. Managed EC2 discovery, JSON and YAML documents with versions and sharing metadata, Run Command with S3 and CloudWatch Logs output, SNS and EventBridge notifications, Session Manager shells and port forwarding, Automation, State Manager schedules and execution history, software inventory, OpsItem creation and queries (CloudWatch alarms create them), and Incident Manager records from alarm actions, kept in the outbox | Document sharing, activation records, attachments, Automation target fan-out and association calendars, alarms and dispatch role settings are stored, not applied. Automation runs `aws:executeAwsApi`, `aws:runCommand`, `aws:sleep`, `aws:branch` and `aws:approve`. `aws:executeScript` fails with a message naming the action. Patch execution, PowerShell on the Linux images, hybrid agent registration and inventory aggregation are unavailable. |
| CloudWatch | Metrics with 15-day retention, statistics and percentiles, metric math and search, metric and composite alarms with action suppression, SNS, Lambda, EC2 stop/terminate/reboot/recover and Auto Scaling policy actions, SSM OpsItems and Automation actions (run by Systems Manager's Automation engine), Incident Manager outbox records, dashboards, minute aggregates streamed to Firehose in JSON and OpenTelemetry 0.7 and 1.0, Contributor Insights reports over Logs, and statistical anomaly bands and alarms. Service metrics come from Lambda, SQS, Route 53, S3, SNS, Kinesis, DynamoDB, API Gateway, Step Functions and EC2. | Metric streams use local account metrics. Contributor Insights evaluates the current rule over retained JSON or CLF events. Unhandled alarm actions are recorded in history. |
| S3 Tables | Table buckets, namespaces and Iceberg tables with versioned metadata locations (`UpdateTableMetadataLocation` needs the current version token), `RenameTable`, table bucket and table policies, encryption, maintenance configuration and job status, and tags. Each table gets a backing S3 bucket named `ID--table-s3` (hidden from `ListBuckets`) that holds its first Iceberg metadata file, and its `warehouseLocation` is that bucket | Maintenance runs nothing: configuration is stored with AWS's defaults, and job status is `Not_Yet_Run` or `Disabled`. Policies and the KMS key are stored without being applied. The Iceberg REST catalog endpoint isn't served, and nothing here runs queries: Athena, Glue and Lake Formation integrations don't exist. Replication, record expiration, metrics, storage class and migration APIs aren't emulated |
| CloudWatch Logs | Groups, streams, filtering, Logs Insights queries, retention, subscription filters to Lambda and Firehose, metric filters that publish matching events to CloudWatch, with JSON field extraction and per-minute defaults | Transformed-log and system-field settings on metric filters are stored |
| Kinesis Data Streams | Streams, records, iterators, resharding, consumers, `SubscribeToShard` with pushed records and five-minute subscriptions, tags, on-demand and provisioned modes. `StartStreamEncryption` checks the KMS key: a missing, disabled or pending-deletion key fails puts and reads with `KMSNotFoundException`, `KMSDisabledException` or `KMSInvalidStateException`, and under IAM enforcement the caller needs `kms:GenerateDataKey` to put and `kms:Decrypt` to read. Stream and consumer resource policies are evaluated in IAM modes, including `GetRecords` from another account, which is checked against the policy of the stream its iterator reads | Records are kept as they are in aws-local's own storage, not encrypted with the KMS key. The key `alias/aws/kinesis` is accepted without a lookup |
| EventBridge | Buses, rules by event pattern or schedule, input transformers, targets (Lambda, SQS, SNS, Firehose, other buses) | |
| EventBridge Scheduler | Schedule groups with tags. Rate, time zone-aware cron and one-time schedules run on the service clock with flexible windows, date bounds, retries, SQS dead-letter queues, context attributes and automatic deletion. Targets include Lambda, SQS, SNS, Step Functions, EventBridge, Kinesis, Firehose, ECS RunTask and in-process AWS SDK operations. CloudWatch records invocation attempts, target errors and dropped invocations. | The KMS key ARN and SageMaker pipeline parameters are stored without being applied. |
| Data Firehose | Direct PUT and Kinesis sources, buffered delivery to S3, HTTP endpoints and Splunk HEC, retries and S3 backup, Redshift staging in S3, Lambda data transformation on all destinations. Dynamic partitioning for S3: record deaggregation (JSON or delimited), JQ metadata extraction (`MetadataExtraction`, JQ 1.6 as implemented by gojq) and Lambda `partitionKeys`, the `!{partitionKeyFromQuery:k}` and `!{partitionKeyFromLambda:k}` prefix namespaces, `AppendDelimiterToRecord`, one object per partition in each batch, and records that can't be partitioned in `ErrorOutputPrefix` as `processing-failed`. Record format conversion from JSON (OpenX or Hive SerDe) to Parquet (`SNAPPY`, `GZIP` or `UNCOMPRESSED`, `.parquet` extension), with unparsable records under `format-conversion-failed`. Stream encryption: `StartDeliveryStreamEncryption` is `ENABLING` for one second on the service clock, then `ENABLED`, or `ENABLING_FAILED` with `DISABLED_KMS_KEY`, `KMS_KEY_NOT_FOUND` or `INVALID_KMS_KEY` when the customer managed key can't be used; puts to a stream whose key later becomes unusable fail with `InvalidKMSResourceException`; under IAM enforcement the caller needs `kms:CreateGrant` on the key. Splunk indexer acknowledgment: when HEC answers with an `ackId`, aws-local polls `/services/collector/ack` on the batch's channel until the batch is acked or `HECAcknowledgmentTimeoutInSeconds` (180 by default) passes on the service clock, then retries and backs up to S3 as for any failed delivery | Redshift loading and delivery to OpenSearch, Elasticsearch, Snowflake, Iceberg and other destinations are stored, not applied. Glue isn't emulated, so the Parquet columns are inferred from the records in each batch (one column per JSON key, typed by its values; nested objects and arrays are written as JSON text) and the `SchemaConfiguration` is stored only. ORC output isn't written: delivery fails with a message saying so. The buffering of a dynamically partitioned stream is one buffer for the stream, split into partitions when a batch is written, not one buffer per partition. Records and objects aren't encrypted with the stream's key |
| ECR | Private repositories, Docker login/push/pull, image and layer APIs, tag immutability, lifecycle expiration and previews, repository tags. Replication: on each tick, images pushed after `PutReplicationConfiguration` that match a rule's `PREFIX_MATCH` filters are copied, with their blobs and tags, to the destination registries (other regions and accounts of this aws-local), creating the repository when it is missing; a destination in another account needs a registry policy that allows the source account `ecr:ReplicateImage` (and `ecr:CreateRepository`) in IAM modes. Creation templates: the longest matching prefix (or `ROOT`) that lists the purpose sets tag mutability, encryption, repository policy, lifecycle policy and tags when ECR creates a repository for `REPLICATION`, `PULL_THROUGH_CACHE` or `CREATE_ON_PUSH`; a push to a missing repository creates it only with a `CREATE_ON_PUSH` template. Pull through cache: the first pull of `<prefix>/<image>` (as `localhost:PORT/ACCOUNT/REGION/<prefix>/<image>`) fetches the image from the rule's upstream registry, with credentials from the Secrets Manager secret in `credentialArn` (`{"username": ..., "accessToken": ...}`), and later pulls come from the repository, which asks the upstream again after 24 hours on the service clock. Repository policies are evaluated in IAM modes | Pull through cache reaches the upstream registry over the network on the first pull, and serves a cached tag if the upstream is down. An upstream that is another ECR registry is pulled without credentials; the caller's `ecr:BatchImportUpstreamImage` permission isn't checked. For an image index, the images it lists are fetched when a client asks for them. Scanning settings are stored, not applied; scans report COMPLETE with empty findings. Replication copies images in the same aws-local, not to real AWS registries, and starts after the next tick, not at the push |
| Elastic Load Balancing v2 | ALB HTTP and HTTPS and NLB TCP and TLS listeners. ACM supplies default and SNI certificates. HTTPS can verify client certificates with an S3-backed trust store. Supports EC2 instance, private IP, ECS task and Lambda targets, weighted groups, cookies, fixed responses, redirects, Cognito and OIDC authentication, and host, path, header, method, query and source-IP rules. Health checks and deregistration run on the service clock. ALB access logs go to S3. X-Forwarded-For processing, host preservation and invalid-header filtering are applied. | Networking settings, rule transforms, mutual TLS passthrough and expiry overrides, connection logs and other advanced routing attributes are stored without applying them. Classic and Gateway Load Balancers, UDP and WAF are outside the scope. |
| ACM | Import and reimport certificates, issue and manually renew certificates from a local CA, describe, list, get and tag certificates. DNS validation uses public Route 53 zones in the requesting account. Email validation succeeds immediately. ELB listener references prevent deletion. CloudFormation can request certificates and create validation CNAMEs when given hosted zone IDs. | The local CA is specific to the account. Certificate transparency, export options and email resend settings do not contact external services. Automatic renewal, certificate export and ACM Private CA are outside the scope. |
| RDS | Docker-backed PostgreSQL, MySQL and MariaDB; one server per Aurora cluster, with shared writer and reader endpoints; database dumps and restores; parameter, subnet and option groups; tags | Read replicas are independent point-in-time copies. Networking, Multi-AZ, storage sizing, encryption and option groups are stored as configuration. Snapshots contain database objects and data. PostgreSQL IAM database authentication verifies signed tokens for members of rds_iam and, with IAM enforcement on, checks `rds-db:connect` on `arn:aws:rds-db:REGION:ACCOUNT:dbuser:DbiResourceId/USER` for the principal that signed the token (`DbClusterResourceId` for a cluster). MySQL and MariaDB use password authentication: IAM database authentication isn't built for them, because it needs a MySQL protocol proxy for the cleartext-plugin handshake. Oracle, SQL Server, Db2, RDS Proxy, Blue/Green deployments, global clusters, Performance Insights and the RDS Data API are unsupported. |
| ECS | Clusters, capacity providers, account settings, task definition revisions, EC2 and Fargate tasks, and replica services. Tasks share a Docker network namespace and publish mapped ports on loopback. Task definitions support environment variables, Secrets Manager and SSM parameters, volumes, container dependencies and health checks. Task roles use local STS, execution roles can pull from local ECR and write to CloudWatch Logs, and the service controller replaces stopped tasks and rolls out revisions with circuit-breaker rollback. Services register running tasks with ELB target groups, honor health check grace periods and drain before stopping containers, and register each running task as a Cloud Map instance through `serviceRegistries` (see Cloud Map). Without Docker the control plane still advances tasks to RUNNING. | CPU and memory, Service Connect, placement settings, and ExecuteCommand requests are stored without applying their effects. StartTask records the supplied instance IDs and runs on the local Docker host. The [Terraform example](../examples/aws/terraform/ecs/) runs two tasks and reads container output from CloudWatch Logs. |
| ElastiCache | Redis OSS, Valkey and multi-node Memcached clusters in Docker. Redis OSS and Valkey replication groups have real replicas, manual failover and Redis Cluster sharding. Serverless caches run one Redis OSS or Valkey node. Supports AUTH tokens, named ACL users and user groups, local RDB snapshots with copy and restore, parameter groups, subnet groups, security groups and tags. | The API returns `localhost` and mapped ports. Connections use plain TCP even when transit encryption is enabled. Network placement, security groups, encryption settings, maintenance, automatic failover settings and managed backup schedules are stored without applying AWS infrastructure behavior. Supported runtime parameters are applied with Redis `CONFIG SET`. |
| Lambda | Zip and image functions, versions, aliases, permissions, ZIP layers mounted read-only at `/opt`, function URLs with payload format 2.0 and CORS, sync, async and dry-run invokes, output in CloudWatch Logs, event source mappings for SQS, DynamoDB Streams and Kinesis. `InvokeWithResponseStream` answers with `PayloadChunk` and `InvokeComplete` events. `RESPONSE_STREAM` function URLs answer in chunks and read the `awslambda.HttpResponseStream.from` status, headers and cookies | Response streaming is live. A streaming invocation (`InvokeWithResponseStream`, or a `RESPONSE_STREAM` URL) runs in its own container behind a Lambda Runtime API (2018-06-01) that aws-local hosts, instead of the Runtime Interface Emulator, which holds a streaming function's output until it finishes. The API listens on the host's loopback (on Linux, on Docker's default bridge address) and the container reaches it through `host.docker.internal`; each chunk goes to the client as the function writes it (32 KiB at most per event), and a function that fails after it has started writing ends the stream with `InvokeComplete` `ErrorCode` and `ErrorDetails`. Timeouts (`Sandbox.Timedout`), a runtime that exits (`Runtime.ExitError`) or fails to start (for example `Runtime.HandlerNotFound`) end the invocation the same way, the 6 MB limit on a response sent in one piece and the 20 MB limit on a streamed one end it with `Function.ResponseSizeTooLarge`, and `LogType=Tail` returns the `START`, function, `END` and `REPORT` lines. On a `RESPONSE_STREAM` URL, output that starts with `{` is held until the `HttpResponseStream` prelude's separator arrives, and if the function finishes without one it is read as a payload format 2.0 response when it parses as one and sent as the body otherwise; output that starts with anything else is sent at once as `application/octet-stream`. A function that fails after it has started a URL response ends the response there. The first streaming invocation of a function starts a second container, so a function used both ways keeps two warm. Buffered invocations still use the Runtime Interface Emulator. An image function that starts its own Runtime Interface Emulator as its entrypoint ignores `AWS_LAMBDA_RUNTIME_API`, so streaming does not work for it. The Extensions and Telemetry APIs are not served. `REPORT` lines print the configured memory as `Max Memory Used`; aws-local doesn't measure it |
| EKS | Docker-backed k3s clusters and managed node groups; node labels, taints and desired size; access entries, access policy bindings and the `aws-auth` ConfigMap; IRSA and Pod Identity; tags | The requested Kubernetes version, VPC settings, Fargate profiles and managed add-ons are stored. k3s runs its own CoreDNS and networking. Managed node groups use a pinned k3s image and reconcile to the desired size. The minimum and maximum sizes are stored without autoscaling. EKS Anywhere, Auto Mode, Karpenter, VPC CNI networking and Windows nodes are unsupported. |
| Step Functions | Standard and Express workflows in JSONPath or JSONata (`QueryLanguage` for the machine or per state: `Arguments`, `Output`, `Assign`, Choice `Condition`, `$states`, and `$partition`, `$range`, `$hash`, `$random`, `$uuid`, `$parse`), variables, inline and distributed Map, Parallel, retries, callbacks and activities. A distributed Map reads items from state data or from S3 (`s3:listObjectsV2`, with `LOAD_AND_FLATTEN`, or `s3:getObject` for CSV, JSON, JSONL, Parquet, S3 Inventory manifests and Athena manifests, with `MaxItems`, `ItemsPointer`, `CSVDelimiter` and gzip), applies `ItemSelector` and `ItemBatcher`, runs each item or batch as a child execution (`STANDARD` or `EXPRESS`) with `MaxConcurrency`, `ToleratedFailureCount` or `Percentage` and `Label`, and writes `manifest.json`, `SUCCEEDED_0.json` and `FAILED_0.json` with `ResultWriter`. `DescribeMapRun`, `ListMapRuns`, `UpdateMapRun` and `ListExecutions` by `mapRunArn` work. `RedriveExecution` on a parent whose Map Run failed or was aborted continues the same Map Run: succeeded children are kept, failed Standard children are redriven in place, unstarted items start, and `redriveCount`, `redriveDate`, `pendingRedrive` and the `MapRunRedriven` event are reported. A state result or output, or the input of a child workflow, over 256 KiB fails with `States.DataLimitExceeded`, which Retry and Catch don't handle. Tasks call local AWS services, including nested executions. Includes versions, aliases, history, redrive, tags, TestState (JSONata too) and CloudWatch Logs delivery. | JSONata runs on the Go library `blues/jsonata-go`, which follows JSONata 1.x. aws-local rewrites the JSONata 2.0 operators `?:` and `??` into 1.x syntax before it compiles an expression (the left operand is evaluated once), so those two work; other 2.0 changes don't. A property whose value is an empty array reads as undefined in that library, so `$x.list ?? y` gives `y` for `"list": []`. `$eval` is not available (as in AWS; use `$parse`). A JSONata state without `Arguments` sends its input to the task. A Parquet reader returns each row as a JSON object; timestamps become RFC 3339 strings. An Athena manifest is a text file you write or copy from Athena's results, with one `s3://bucket/key` URI per line; aws-local doesn't run Athena. `ManifestType: ATHENA_DATA` reads the files it names as the `InputType` (CSV, JSONL, JSON or PARQUET; with `MANIFEST` a `.parquet` name means Parquet and anything else CSV). A Map Run redrive restarts a failed Express child as a new execution, because Express executions can't be redriven; a Map Run that was running when aws-local stopped can't be redriven, and the parent's redrive then starts a new Map Run. `PENDING_0.json` lists the batches that never started. A child that fails in a Map without a ResultWriter shows as its execution entry in the result. Tracing and encryption configuration are stored without applying X-Ray tracing or customer-managed encryption. Tasks use execution-role permissions with IAM enforcement enabled. The Step Functions Local mock configuration is unsupported. |
| Cloud Map (`servicediscovery`) | HTTP, private DNS and public DNS namespaces; services with DNS records, Route 53 health check configs and custom health check configs; `RegisterInstance`, `DeregisterInstance`, `GetInstance`, `ListInstances`, `GetInstancesHealthStatus` and `UpdateInstanceCustomHealthStatus`; `DiscoverInstances` (with `QueryParameters`, `OptionalParameters`, `HealthStatus` and `MaxResults`) and `DiscoverInstancesRevision`; service attributes; tags; `ListNamespaces`, `ListServices` and `ListOperations` filters; Terraform. Operations finish at once: `GetOperation` reports `SUCCESS`. A DNS namespace has a Route 53 hosted zone (private for a private DNS namespace, with the VPC), and each instance's records are kept in it: an A or AAAA record at `<service>.<namespace>` for the instance's `AWS_INSTANCE_IPV4` or `AWS_INSTANCE_IPV6`, a CNAME for `AWS_INSTANCE_CNAME`, and an SRV record `1 1 <port> <instance>.<service>.<namespace>` with an A record at that name. An ECS service's `serviceRegistries` register each running task as an instance (the task ID, with `AWS_INSTANCE_IPV4`, `AWS_INSTANCE_PORT` and the `ECS_*` attributes) and deregister it when the task stops. API Gateway HTTP API VPC links resolve a service ARN to a healthy instance | Route 53 health checks aren't run: an instance of a service with a `HealthCheckConfig` reports `HEALTHY`, and only `UpdateInstanceCustomHealthStatus` changes the health of an instance of a service with a custom health check. A service without health checks reports its instances `UNKNOWN`. `DiscoverInstances` returns the `HEALTHY` ones by default, as AWS does for a service that checks health. Records are kept in Route 53's hosted zones and nothing else: a private zone isn't answered by aws-local's DNS port, and DNS answers for public namespaces aren't tested. The SDK sends `DiscoverInstances` to `data-` plus the endpoint's host, which a local address doesn't resolve: turn off the SDK's host prefix for the call. Resource policies (`PutResourcePolicy` and its siblings), namespace sharing and `OwnerAccount` aren't emulated. A service's `HealthCheckCustomConfig` failure threshold is always 1, as in AWS. The console lists namespaces and services, not instances. |
| API Gateway (REST and HTTP) | REST APIs (`apigateway` v1): resources, methods, integrations, deployments and stages, imported from and exported to OpenAPI 3 and Swagger 2, models, request validators (JSON Schema draft 4), gateway responses, Lambda (TOKEN, REQUEST) and Cognito authorizers, API keys, usage plans with throttle and quota (usage counts are kept in the database, and `GetUsage` reads them). Stages are served with Lambda proxy, Lambda custom, HTTP, HTTP proxy, mock and AWS service integrations, and Velocity mapping templates (`$input`, `$util`, `$context`, `$stageVariables`, `#set`, `#if`, `#foreach`). Access logs and execution logs go to CloudWatch Logs. HTTP APIs (`apigatewayv2`): quick create, OpenAPI 3 import and export, routes, deployment snapshots, auto-deploy, CORS, tags, and stage access logs. Integrations include Lambda proxy (payload 1.0 and 2.0), HTTP proxy, SQS SendMessage, EventBridge PutEvents, Step Functions StartExecution and Kinesis PutRecord. HTTP APIs support parameter mapping, JWT authorizers with local Cognito or private-network JWKS, and Lambda REQUEST authorizers with simple responses or IAM policies. Also served: WebSocket APIs (routes chosen by `$request.body.<member>`, `$connect`, `$disconnect` and `$default`, Lambda proxy, Lambda, HTTP and mock integrations, two-way route responses, Lambda REQUEST authorizers on `$connect`, and the `@connections` API); custom domain names with base path mappings (REST) and API mappings (HTTP and WebSocket); REST stage response caching and canary releases; HTTP API throttling; private REST APIs; VPC links; client certificates; `GetSdk` for JavaScript; and `GetExport` with the `documentation` extension | Custom domains are served over plain HTTP by `Host` (or `<domain>.localhost`); certificates aren't checked, and edge-optimized domains are treated as regional. WebSocket: a connection is closed after 10 minutes without a message, ping or `@connections` post, and after 2 hours, when the service clock is ticked; a message over 128 KB closes the connection (aws-local can't tell the 32 KB frames apart); a connection keeps the deployment it connected with; REQUEST authorizer results aren't cached; only `$default` is a route response key. Response cache: GET only, 2xx responses only, kept in memory (a restart empties it), `cacheNamespace` and `cacheKeyParameters` make the key, a signed `Cache-Control: max-age=0` refreshes an entry when IAM, if enforced, allows `execute-api:InvalidateCache`, and `unauthorizedCacheControlHeaderStrategy` applies to other callers. Canary: `percentTraffic` of requests use the canary deployment, with its stage variable overrides, and the stage cache only when `useStageCache` is set. HTTP API throttling applies per route, then to the stage default; the account limit isn't applied. Private REST APIs answer only requests through a VPC endpoint: the host `<api-id>-<vpce-id>.execute-api.<region>.localhost`, or `<vpce-id>.execute-api.<region>.vpce.localhost` with an `x-apigw-api-id` header; the endpoint has to exist in EC2, and the resource policy has to allow `execute-api:Invoke` (only `aws:SourceVpce` and `aws:SourceVpc` conditions are evaluated; a statement with another condition doesn't apply). `vpcEndpointIds` is stored and not checked. A REST VPC link sends the request to the listener of the link's network load balancer (`targetArns`) that takes the port of the integration's URI, with the URI's host as the `Host` header; when the load balancer has no listener on that port, or doesn't exist, the request answers 500. An HTTP API integration with `ConnectionType` `VPC_LINK` takes a listener ARN of a load balancer in aws-local (sent to that listener, over TLS when it is an HTTPS or TLS listener) or a Cloud Map service ARN (sent to one registered instance's `AWS_INSTANCE_IPV4` and `AWS_INSTANCE_PORT`, chosen at random among the healthy ones when the service has a health check; with none, 500). `TlsConfig.ServerNameToVerify` is the TLS name for the target, and a Cloud Map instance is called over HTTPS only when it is set. Integrations verify HTTPS targets against the system roots and the API's account's ACM CA, since ACM certificates are publicly trusted in AWS; a REST integration with `tlsConfig.insecureSkipVerification` skips verification. A URI that is an `http` or `https` URL is called as before, over the private-address rule, and so is a REST link when aws-local runs no load balancers. HTTP API VPC links (subnets, security groups) are stored, not used. A stage with a client certificate sends the PEM, on one line, in `X-Aws-Local-Client-Certificate`; there's no mutual TLS. `GetSdk` returns a JavaScript client (`apigClient.js`, using `fetch`, unsigned) made from the stage's OpenAPI document; the other SDK types answer `NotFoundException`. Documentation parts export with the documentation version the stage points at. WAF isn't emulated. HTTP integrations reach only local and private addresses. Velocity directives and methods outside the subset (`#macro`, `#parse`, `$util.hmac`) fail the request with a 500 that names them. A Cognito authorizer needs the Cognito service. Mutual TLS on domains and `UpdateUsage` aren't emulated. |
| CloudFormation | JSON and YAML stacks, change sets, rollback, outputs, exports and imports, nested stacks, wait conditions, and Lambda or SNS custom resources. Template URLs resolve to local S3. Transforms run before the engine plans anything, so `GetTemplate --template-stage Processed` returns the expanded template and change sets list the expanded resources: `AWS::Serverless-2016-10-31` (SAM), `AWS::Include` and `AWS::LanguageExtensions`. As in AWS, `CreateStack` and `UpdateStack` need `CAPABILITY_AUTO_EXPAND` for a template that uses a transform; change sets do not. Stack policies are enforced on updates. StackSets deploy stack instances to the accounts and regions you name. The type registry answers ListTypes and DescribeType for the supported types. Supported types are listed below. | Snapshot policies retain the resource. Drift checks compare properties returned by the local service. SAM: functions (with Globals, policy templates and the Api, HttpApi, SQS, SNS, S3, Schedule, ScheduleV2, EventBridgeRule, CloudWatchLogs, DynamoDB and Kinesis events), APIs, HTTP APIs, simple tables, layers, state machines and connectors. SAM rejects what it cannot expand, with the translator's error format: `CodeUri` and `ContentUri` must be `s3://` URIs or `{Bucket, Key}` (package the template first), `DeploymentPreference` (there is no CodeDeploy), an `AWS::Serverless::Application` read from the Serverless Application Repository (give the S3 URL of the template as `Location`), and event sources other than the ones listed. `EventInvokeConfig` makes an `AWS::Lambda::EventInvokeConfig` and, for `Type: SQS`, `SNS`, `Lambda` or `EventBridge` destinations without a `Destination`, the queue or topic. Lambda async destinations deliver to SQS, SNS, Lambda and EventBridge. `AWS::Serverless::Application` becomes a nested stack with the `lambda:createdBy: SAM` tag. API `Auth` (Cognito, Lambda token and request authorizers, IAM, API keys, resource policies and per-event overrides), `Cors`, `Models`, `UsagePlan` (`PER_API` and `SHARED`) and `Domain` (custom domain name, base path mappings and Route 53 alias records) expand as the translator does. Logical IDs and version hashes follow the translator for functions, versions, aliases, API stages and API keys. `AutoPublishAlias` versions use the translator's hash, so a version keeps its ID across a switch from the real service. The API deployment ID uses aws-local's own hash, because the translator hashes a Python dict repr. HttpApi definitions do not get SAM's `httpapi:createdBy` tag. Macros (`AWS::CloudFormation::Macro`) run the Lambda function named by `FunctionName`, for a `Transform` entry (whole template) and for `Fn::Transform` (a fragment), in order, with the event shape AWS sends. A macro template needs `CAPABILITY_AUTO_EXPAND`. A macro that returns `status` other than `success`, or a template that does not parse, fails the stack with its `errorMessage`. `AWS::CodeDeployBlueGreen` is not emulated. ScheduleV2 deploys an EventBridge Scheduler schedule that invokes the function on the service clock. Its SAM properties include input, retry policy, execution role and a configured or generated SQS dead-letter queue. `Fn::Transform` runs `AWS::Include` only. LanguageExtensions: `Fn::ForEach` (in Resources, Conditions, Outputs and nested properties), `Fn::Length`, `Fn::ToJsonString`, `Fn::FindInMap` with `DefaultValue`, and intrinsic functions in `DeletionPolicy` and `UpdateReplacePolicy`. Stack policies: `StackPolicyBody`, `SetStackPolicy` and `StackPolicyDuringUpdateBody` (it replaces the policy for that update). Statements match `Update:Modify`, `Update:Replace` and `Update:Delete` on `LogicalResourceId/` patterns and the `ResourceType` condition. StackSets: self-managed and service-managed models are stored, and every instance deploys as the root of its target account whatever the permission model. Operations run on the worker one target at a time, so failure tolerance and `StopStackSetOperation` apply to the targets still waiting. Service-managed sets target organizational units (and their child OUs) through the Organizations emulation, with `AccountFilterType` (`NONE`, `INTERSECTION`, `DIFFERENCE`, `UNION`), `Accounts` and `AccountsUrl` (the URL of an object in local S3 that lists account IDs). With `AutoDeployment` enabled, accounts that join a target OU get an instance on the next service tick, and accounts that leave it lose theirs when `RetainStacksOnAccountRemoval` is false. `RegisterDelegatedAdministrator` for `member.org.stacksets.cloudformation.amazonaws.com` lets a delegated account call StackSets with `CallAs: DELEGATED_ADMIN`. `DetectStackSetDrift` runs stack drift detection on each instance and totals the answers. `ImportStacksToStackSet` adds existing stacks as instances. `ListStackSetAutoDeploymentTargets` lists the OUs and regions of an auto-deployment set. Registry: `RegisterType`, `ActivateType`, `SetTypeConfiguration` and the calls around them store what you send. Handler packages are not read or run, hooks are stored and never invoked (`ListHookResults` is always empty), and `DescribeType` for an AWS type returns a placeholder schema. |
| Route 53 | Global API signed in `us-east-1`. Public and private hosted zones, VPC associations, delegation sets, tags, atomic record changes, and change waiters. Authoritative UDP DNS serves public zones across accounts. Supports simple, weighted, failover, latency, default geolocation, and multivalue routing. HTTP, HTTPS, TCP, and calculated health checks publish `AWS/Route53 HealthCheckStatus` in `us-east-1` when CloudWatch is enabled. | Private zones are managed through the API. Latency routing uses `default_region`. Probes connect only to loopback and private addresses. Same-zone aliases and known API Gateway and S3 website targets resolve locally. Unknown aliases are stored and return no data. Query logging, DNSSEC and key-signing configuration, traffic policies and instances, CIDR and geoproximity record settings, and health-check alarm and routing-control settings are stored without applying them. DNS answers are unsigned. |

Use the node endpoints from `DescribeCacheClusters --show-cache-node-info` for Memcached. Its
configuration endpoint points to the first node. Memcached auto discovery is unsupported. For a
replication group, use the returned primary and reader ports separately. The reader points to one
replica, or the primary when there are no replicas. Cluster mode uses Redis Cluster on a private
Docker bridge, with redirects advertising host-mapped ports. Cluster mode is set at creation.
Live resharding and in-place engine upgrades are unsupported. Serverless exposes one endpoint for
reads and writes. Named ACL users are applied to attached caches, which reserve the default Redis
account for local administration and password AUTH. IAM authentication on the cache connection is
unsupported. Local RDB snapshots stay in the aws-local state directory. Global datastores, data
tiering, real TLS and Outposts are outside the emulation.

CloudFormation supports these resource types. Each row gives the namespace and the type names within it.

| Namespace | Types |
|---|---|
| `AWS::IAM` | Role, Policy, ManagedPolicy, User, Group, InstanceProfile, AccessKey |
| `AWS::S3` | Bucket, BucketPolicy |
| `AWS::SQS` | Queue, QueuePolicy |
| `AWS::SNS` | Topic, Subscription, TopicPolicy |
| `AWS::DynamoDB` | Table |
| `AWS::Lambda` | Function, Version, Alias, Permission, EventSourceMapping, LayerVersion, Url, EventInvokeConfig |
| `AWS::Logs` | LogGroup, LogStream, SubscriptionFilter, MetricFilter |
| `AWS::Events` | Rule, EventBus |
| `AWS::KMS` | Key, Alias |
| `AWS::SecretsManager` | Secret |
| `AWS::SSM` | Parameter |
| `AWS::Kinesis` | Stream |
| `AWS::KinesisFirehose` | DeliveryStream |
| `AWS::StepFunctions` | StateMachine, Activity |
| `AWS::ECR` | Repository |
| `AWS::CloudWatch` | Alarm, AnomalyDetector, CompositeAlarm, Dashboard |
| `AWS::SES` | EmailIdentity, ConfigurationSet, Template |
| `AWS::Cognito` | UserPool, UserPoolClient, UserPoolDomain, UserPoolGroup, UserPoolResourceServer, IdentityPool, IdentityPoolRoleAttachment |
| `AWS::ApiGateway` | RestApi, Resource, Method, Deployment, Stage, Authorizer, ApiKey, UsagePlan, UsagePlanKey, Model, RequestValidator, GatewayResponse, DomainName, BasePathMapping |
| `AWS::ApiGatewayV2` | Api, Route, Integration, Stage, Deployment, Authorizer, IntegrationResponse, RouteResponse, DomainName, ApiMapping |
| `AWS::Route53` | RecordSet, RecordSetGroup |
| `AWS::Scheduler` | Schedule, ScheduleGroup |
| `AWS::CloudFormation` | Stack, WaitConditionHandle, WaitCondition, CustomResource, Macro |
| `Custom` | User-defined types, such as `Custom::Initialize` |

An HTTP API supports quick create, CORS, and OpenAPI import from inline `Body`
or a local S3 object in `BodyS3Location`, with optional object version and ETag.
Stages can auto-deploy or use an explicit deployment, with stage variables and
access logs. JWT authorizers can use a local Cognito pool's `ProviderURL` as
their issuer. Lambda REQUEST authorizers also work. Quick-create settings apply
at creation, and OpenAPI import uses the paths as written even when `BasePath`
is set. Custom domains, API mappings, integration responses, and route responses
are stored, not applied by the HTTP API data plane.

A REST API can import OpenAPI from inline `Body` or from a local S3 object in
`BodyS3Location`, including an object version and ETag. Define API Gateway method
and integration responses inside the method. Set `Deployment.StageName` to create
a stage with the deployment, or define a separate stage that references the
deployment. Stage cache and canary settings are stored without runtime enforcement.

Cognito user pool aliases, schema, username attributes and username configuration
can be set at creation. Configure a new pool to change those settings. CloudFormation
uses the Cognito provider hostname for `ProviderName` and `ProviderURL`. The local
token issuer and JWKS endpoint use the edge URL described above.

The [Terraform CloudFormation example](../examples/aws/terraform/cloudformation/) creates two
stacks and passes a queue URL between them using an export.

The [Terraform CloudFormation SAM example](../examples/aws/terraform/cloudformation-sam/) deploys
a SAM template with `aws_cloudformation_stack`. A SAM function becomes `AWS::Lambda::Function` and
`<Function>Role`; an Api event adds `ServerlessRestApi`, `ServerlessRestApiDeployment<hash>` and
`ServerlessRestApiProdStage` plus a `<Function><Event>PermissionProd` permission; an SQS event adds an
event source mapping. The deployment hash is SHA-1 of the API body as compact JSON with sorted keys, so it
differs from the translator's, which hashes a Python `str()` of the body.


CloudWatch uses the `monitoring` signing name and supports Query, JSON 1.0, and
Smithy RPC v2 CBOR. Metric math supports arithmetic, `SUM`, `AVG`, `MIN`, `MAX`,
`FILL`, `METRICS()`, `RATE`, `IF`, `SEARCH` by namespace, dimension and metric name,
`INSIGHT_RULE_METRIC`, and `ANOMALY_DETECTION_BAND`.
Entity metadata is stored with submitted metrics. Sub-minute statistics are
available for high-resolution samples from the past three hours.

Anomaly bands use the mean and standard deviation of up to two weeks of earlier
observations, with hourly seasonality and a fallback across all hours. The model
honors excluded training intervals. Band values differ from AWS's ML model.
The band requires five usable training observations. Alarms remain in
`INSUFFICIENT_DATA` while training.

Metric streams flush completed minutes on the service clock. Configure the
stream role to trust `streams.metrics.cloudwatch.amazonaws.com` and grant it
`firehose:PutRecord`. Firehose applies its own delivery interval.

S3 request metrics require a bucket metrics configuration. DynamoDB read capacity
uses the units reported by DynamoDB Local. EC2 CPU utilization comes from
running instance containers and is available by instance ID and Auto Scaling
group when the instance has the group tag.

An `automation-definition` alarm action starts the runbook in Systems Manager's
Automation engine (see the Systems Manager row for the steps it runs). With IAM
enforcement on, the runbook needs an `assumeRole`: an alarm has no identity of its
own to run steps as. Incident Manager actions record the response plan and alarm
event in the SSM outbox.


Function URL configs return `http://<id>.lambda-url.<region>.localhost:<edge-port>/`.
If your client can't resolve subdomains of `localhost`, call
`http://localhost:<edge-port>/_aws-local/lambda-url/<id>/<path>`. Both forms
invoke the same function or alias. URLs configured with `AWS_IAM` require a
SigV4 Authorization header. aws-local accepts the credential scope without
verifying the signature.

API Gateway invoke URLs: a deployed stage is served at
`http://<api-id>.execute-api.<region>.localhost:<edge-port>/<stage>/<path>`. If your client
can't resolve subdomains of `localhost`, call
`http://localhost:<edge-port>/_aws-local/execute-api/<api-id>/<stage>/<path>`, or LocalStack's
`http://localhost:<edge-port>/restapis/<api-id>/<stage>/_user_request_/<path>`. A path that
matches no resource, or a method the resource lacks, answers 403
`{"message":"Missing Authentication Token"}`. Stages serve the deployment they point at, so
changes to an API reach callers on the next deployment. Lambda permissions for
`apigateway.amazonaws.com` are stored but not required.

A custom domain name is served by its `Host`: `curl -H 'Host: shop.example.com' http://localhost:<edge-port>/v1/items`
(or `shop.example.com.localhost`, where subdomains of `localhost` resolve). The path's first
segment picks the base path mapping (REST) or the longest matching API mapping key (HTTP and
WebSocket APIs); the rest of the path goes to the stage. A path no mapping covers answers 403.
`disableExecuteApiEndpoint` refuses the execute-api names and leaves the domain name served.

WebSocket stages are served at `ws://<api-id>.execute-api.<region>.localhost:<edge-port>/<stage>`
(or through a domain's API mapping). The `@connections` API answers at
`<stage endpoint>/@connections/<id>` for the `ApiGatewayManagementApi` client: set its endpoint to
`http://localhost:<edge-port>/_aws-local/execute-api/<api-id>/<stage>` (or to
`http://localhost:<edge-port>/<stage>`, which finds the connection by its ID). The calls are signed
as `execute-api`; in IAM modes they need `execute-api:ManageConnections`. The
[API Gateway advanced Terraform example](../examples/aws/terraform/apigateway-advanced/) creates a
WebSocket API, a REST API with two stages behind a custom domain (one cached, one with a canary)
and an HTTP API with throttling.

HTTP API stages use the same execute-api host and `/_aws-local/execute-api/<api-id>/`
path. Omit the stage segment for `$default`. A missing route returns 404
`{"message":"Not Found"}`. An auto-deploy stage picks up route and integration changes
without an explicit deployment. The [HTTP API Terraform example](../examples/aws/terraform/apigateway-http/)
creates a CORS-enabled API with a Cognito JWT-protected Lambda route and an SQS route.

Lambda runs each function in AWS's public base image for its runtime
(`public.ecr.aws/lambda/<runtime>`), which includes the Runtime Interface Emulator. Inside the
container, `AWS_ENDPOINT_URL` points back at aws-local through `host.docker.internal`, so a
function's SDK calls stay local.

Firehose writes exhausted HTTP and Splunk deliveries under `http-endpoint-failed/` and
`splunk-failed/`, respectively. `AllData` for HTTP and `AllEvents` for Splunk also
back up each batch. Lambda processing failures go under `processing-failed/`.
An S3 `ErrorOutputPrefix` can override these prefixes. Redshift stages records using
its `S3Configuration`. For the other stored destinations, S3 is used only for
Lambda processing failures when a backup configuration is available.

### Cognito hosted sign-in and threat protection

Open `<endpoint>/<poolId>/oauth2/authorize` with the app client's ID, a registered callback URL,
a response type of `code` or `token`, and the requested scopes. Authorization codes expire after
five minutes and can be exchanged once. Logout clears the hosted session and can redirect to a
registered sign-out URL. The provider callbacks are `<issuer>/oauth2/idpresponse` for OIDC and
`<issuer>/saml2/idpresponse` for SAML. Provider endpoints use HTTPS or plain HTTP on loopback and
private addresses. For browser passkeys on the loopback edge, use `localhost` as the relying party
and browser origin. SAML signature and assertion validation use the BSD-2-Clause
[crewjam/saml library](https://github.com/crewjam/saml).

A sign-in is high risk when its IP has no prior successful sign-in for the user and the sign-in
doesn't prove possession of a registered device. Threat protection uses the IP in Cognito's
request context data when supplied and the connection IP otherwise. Audit mode records the result.
Enforced mode applies the configured high-risk action and IP exceptions. The local
compromised-password list is checked for password sign-in, sign-up and password changes. Risk
notifications, verification codes, temporary passwords and MFA codes are recorded in the Cognito
outbox. Verification messages carry the code in `Attributes.Code`. Risk notifications carry
`Attributes.EventId` and `Attributes.FeedbackToken`.

## Systems Manager sessions

Run an EC2 instance with an IAM instance profile and Docker enabled. When IAM enforcement is
on, the instance role also needs `ssm:UpdateInstanceInformation`. The Terraform example in
`examples/aws/terraform/ssm` creates a profiled instance, a Command document and a scheduled
association.

Install the AWS CLI and Session Manager plugin. Set the endpoint and local credentials, then
find an online instance and open a shell. The additional stream host setting lets plugin
versions that validate the WebSocket host connect to this local endpoint.

```sh
export AWS_ENDPOINT_URL=http://localhost:4566
export AWS_ACCESS_KEY_ID=test AWS_SECRET_ACCESS_KEY=test
export AWS_CONFIG_FILE=/dev/null AWS_SHARED_CREDENTIALS_FILE=/dev/null
export AWS_DEFAULT_REGION=us-east-1
export AWS_SSM_PLUGIN_ADDITIONAL_STREAM_HOSTS=localhost

aws ssm describe-instance-information
aws ssm start-session --target i-REPLACE_WITH_INSTANCE_ID
```

To forward local TCP port 8080 to port 80 inside the instance, start a service on that port
and open a forwarding session.

```sh
aws ssm start-session --target i-REPLACE_WITH_INSTANCE_ID \
  --document-name AWS-StartPortForwardingSession \
  --parameters '{"portNumber":["80"],"localPortNumber":["8080"]}'
```

`AWS-StartSSHSession` forwards the plugin's standard input and output to an SSH server in
the guest. The guest needs a running SSH server and credentials configured for it.

## Configuration

`~/.aws-local/config.json` (or `$AWS_LOCAL_HOME/config.json`):

| Setting | Default | Environment |
|---|---|---|
| `listen` | `localhost` | |
| `port` | `4566` | `AWS_LOCAL_PORT` |
| `dns_port` | `4566` (UDP) | `AWS_LOCAL_DNS_PORT` |
| `state_dir` | `~/.aws-local` | `AWS_LOCAL_HOME` sets the whole home |
| `default_region` | `us-east-1` | `AWS_LOCAL_DEFAULT_REGION` |
| `disabled_services` | none | |
| `smtp_port` | `2525` | |
| `sandbox` | `false` | |
| `iam_enforcement` | `off` | `AWS_LOCAL_IAM_ENFORCEMENT` |
| `verify_signatures` | `false` | `AWS_LOCAL_VERIFY_SIGNATURES` |

## Query Route 53 over DNS

Point `dig` at the host configured in `listen` and the UDP port shown by
`stackyard aws status`: by default the edge's port number, 4566, over UDP. The [Terraform example](../examples/aws/terraform/route53/)
creates the public zone and records used here.

```sh
dig @127.0.0.1 -p 4566 www.route53.example A
dig @127.0.0.1 -p 4566 route53.example MX
```

The listener refuses queries outside its public zones. Use `dns_port` or
`AWS_LOCAL_DNS_PORT` to choose a different UDP port. `stackyard aws env` exports
the listener's port when aws-local is running.

## IAM and signatures

Set `AWS_LOCAL_VERIFY_SIGNATURES=true` to check SigV4 headers, presigned URLs, and signed
payloads against the service clock. S3 also checks SigV2 and aws-chunked uploads, including
signed chunks and trailing checksums. Use the issued secret and session token for IAM and STS
credentials. Local placeholder keys use the secret `test`.

A placeholder access key acts as root, in the account named by a 12-digit key or in
`000000000000` for other placeholder keys. Unknown keys in IAM or STS's issued-key format
fail verification. The console is the local administrator and runs operations as the selected
account root. Root bypasses identity policy checks and is subject to resource policy denies.

`AWS_LOCAL_IAM_ENFORCEMENT` controls authorization independently of signature verification.

- `off` stores and returns policies and uses root credentials inside Lambda containers.
- `log` evaluates policies and writes denials to the server log while allowing the request to proceed.
- `enforce` evaluates policies and returns the service's access-denied response.

In `log` and `enforce` modes, Lambda uses STS credentials for its execution role. Its event source
mappings check that role's polling permissions. Step Functions tasks, Firehose deliveries to S3
and Lambda, and EventBridge targets configured with a role use the corresponding role.
Delivery checks use target policies and source conditions for SNS, S3, EventBridge, and
CloudWatch alarms. API calls check bucket, queue, topic, function, key, secret, repository,
event bus, log and role trust policies. DynamoDB requests are authorized before forwarding to DynamoDB Local. KMS evaluates delegation from the key policy before
using IAM identity permissions. IAM users and role sessions can use inline and local managed
policies, permissions boundaries and STS session policies. IAM exposes `SimulatePrincipalPolicy`
and `SimulateCustomPolicy`.

S3 evaluates both the access point policy and the backing bucket policy, including bucket
delegation to access points. Bucket and object ACL grants contribute resource permissions for
canonical accounts and public groups when object ownership permits ACLs. Explicit policy denies
take precedence. `BucketOwnerEnforced` disables ACL grants.

An Organizations SCP limits principals in member accounts. An RCP limits access to resources
in member accounts in S3, STS, KMS, SQS and Secrets Manager, including access from other
accounts. Both apply in `log` and `enforce` modes. The management account is exempt on its
respective side, and service-linked roles are exempt. An explicit deny at any level wins.
Otherwise, the root, each OU on the path, and the account must each have an applicable allow.
New targets start with `FullAWSAccess` when SCPs are enabled. Enabling RCPs attaches
`RCPFullAWSAccess` to every target. These policies set permission ceilings while IAM and
resource policies supply the grants. The evaluator supplies `aws:PrincipalAccount`,
`aws:ResourceAccount` and, for organization members, the corresponding `aws:*OrgID` and
`aws:*OrgPaths` condition keys.

The emulator omits VPC endpoint policies, `aws:SourceVpc`, and SigV4A. AWS-managed policy ARNs are accepted as placeholders,
with `AdministratorAccess` available for evaluation. The IAM evaluator checks MFA presence via
a token code on `GetSessionToken`. It accepts that code without validating it. In `log` and `enforce` modes, STS checks the issuer, signature, audience,
and expiry of web identity tokens before evaluating role trust. It verifies local Cognito tokens
in-process. Other issuers' signing keys come from their OpenID discovery document, over HTTPS
(plain HTTP only from local and private addresses), and are cached for an hour. Step Functions exposes
execution-role policies through IAM.

API Gateway and CloudFormation API calls are checked like any other: API Gateway's actions are
HTTP methods on the resource's path (`apigateway:GET` on `arn:aws:apigateway:REGION::/restapis/ID`),
and a CloudFormation call that names a stack acts on `stack/NAME/*`. In `log` and `enforce` modes,
CloudFormation evaluates resource operations using the caller's permissions or the stack's service
role. Setting a role checks `iam:PassRole` and trust for `cloudformation.amazonaws.com`. The operation
uses the same identity during rollback and after a restart.

Calls to a WebSocket connection's `@connections` API are `execute-api:ManageConnections` on
`API/STAGE/METHOD/@connections/ID`. A signed `Cache-Control: max-age=0` request to a cached REST
method is `execute-api:InvalidateCache` on `API/STAGE/METHOD/PATH`. Requests to an API's own
methods aren't checked as `execute-api:Invoke`: an `AWS_IAM` method lets in any signed request.
Only a private API's resource policy is evaluated.

### MFA

`CreateVirtualMFADevice` returns the device's base32 seed. `EnableMFADevice` needs two consecutive codes
from it, `GetSessionToken` and `AssumeRole` need one (`SerialNumber` and `TokenCode`, for the IAM user
that owns the device), and with IAM enforcement `enforce` or `log`, a wrong, reused or out-of-window code
is `AccessDenied`. With enforcement off, nothing reads MFA conditions, so any six-digit code is accepted
and the session still counts as MFA. Codes are checked on the service clock, so a test that steps the clock decides which code is right. A session issued with a
code carries `aws:MultiFactorAuthPresent` and `aws:MultiFactorAuthAge` (seconds since the code was
checked, on the service clock). A trust policy that asks for MFA is satisfied by an `AssumeRole` call with
a code, or by a caller whose own session used one. A role session doesn't pass MFA on to the next
role it assumes.

### VPC endpoints

A request is through a VPC endpoint when it goes to the endpoint's name:
`vpce-ID.SERVICE.REGION.vpce.localhost` (S3 adds the bucket or access point label in front:
`NAME.vpce-ID.s3.REGION.vpce.localhost`). Send an SDK there with a custom endpoint URL, as for
private REST APIs. The edge looks the endpoint up in EC2, in any account, and then:

- `aws:SourceVpce` and `aws:SourceVpc` hold the endpoint's and its VPC's ids, and `aws:SourceIp` is
  replaced by `aws:VpcSourceIp`;
- with IAM enforcement on, the endpoint's policy document is evaluated as an extra layer: a request needs
  an allowing statement there as well as in its identity and resource policies, and an explicit deny in
  any of them wins. An endpoint with no policy allows everything. `ModifyVpcEndpoint` changes take effect on
  the next request. Through an S3 access point, the policy must allow the access point's ARN;
- an S3 access point created with a `VpcConfiguration` refuses, with `AccessDenied`, a request that isn't
  through an endpoint in that VPC. This holds with IAM enforcement off too.

aws-local doesn't see which container or VPC a request came from, so a request to the plain host is never
"through" an endpoint, even from an EC2 instance container in the endpoint's VPC. Gateway and interface
endpoints are treated the same, and the endpoint isn't checked against the service named in the host.

## Coding agents

```sh
claude mcp add --transport http stackyard http://localhost:4566/_aws-local/mcp
```

A running aws-local serves Model Context Protocol tools at `/_aws-local/mcp` on the edge, and
`stackyard aws mcp` serves the same ones on stdin and stdout, which works while aws-local is stopped.
They're the tools gcp-local serves, for both clouds:
which one runs, accounts and what they hold, CloudWatch Logs, the outbox, `env`, and `reset` (only
while aws-local is stopped, as `stackyard aws reset`). The table is in the README's
[Coding agents](../README.md#coding-agents) section.

## Reset

```sh
stackyard aws stop
stackyard aws reset --account 111111111111 --yes   # one account
stackyard aws reset --yes                           # every account, and the keys STS and IAM issued
```

Without `--yes`, `reset` only says what it would delete. It keeps the config file, and it refuses to
run while aws-local is running. It can't be undone.

## Push an image to ECR

Run `eval "$(stackyard aws env)"` in your shell to point the AWS CLI at the local edge, then run these commands. Replace `my-image:latest` with an image you have built.

```sh
uri=$(aws ecr create-repository --repository-name team/app --query repository.repositoryUri --output text)
aws ecr get-login-password | docker login --username AWS --password-stdin localhost:4566
docker tag my-image:latest "$uri:latest"
docker push "$uri:latest"
docker pull "$uri:latest"
```

The repository URI includes the account and region, for example
`localhost:4566/000000000000/us-east-1/team/app`. You can use
`localhost:4566/team/app` for the default account and region. Use the returned URI as Lambda's
`ImageUri`, with a tag or digest. For a different edge port, use that port for `docker login` too.
Docker trusts plain HTTP on localhost, so no daemon configuration is needed. The local registry
accepts Basic authentication or anonymous access.

The Docker Registry API shares the edge with S3. An anonymous path-style S3 read of a bucket named
`v2` collides with the registry if the path is `/v2/` or matches a registry manifest, blob, or tag
route. Sign the S3 request to route it to S3.


### Local EC2 instances

Docker guests reach IMDSv2 through `AWS_EC2_METADATA_SERVICE_ENDPOINT` and the local AWS edge
through `AWS_ENDPOINT_URL`. Set `"ec2": {"instance_containers": "off"}` in config.json or set
`AWS_LOCAL_EC2_INSTANCE_CONTAINERS=off` before starting aws-local to run the EC2 API without guests.
The API also runs when Docker is unavailable.

The [VPC Terraform example](../examples/aws/terraform/vpc) uses containers-off mode. The
[EC2 Terraform example](../examples/aws/terraform/ec2) boots Debian in Docker and checks its console
for user data and the role credentials it fetched through IMDSv2.
