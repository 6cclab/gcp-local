package stack

import (
	"context"
	"log"
	"maps"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/cognito"
	"github.com/6cclab/stackyard/pkg/aws/ecr"
	"github.com/6cclab/stackyard/pkg/aws/eks"
	"github.com/6cclab/stackyard/pkg/aws/iam"
	"github.com/6cclab/stackyard/pkg/aws/iam/policy"
	"github.com/6cclab/stackyard/pkg/aws/kms"
	"github.com/6cclab/stackyard/pkg/aws/lambda"
	"github.com/6cclab/stackyard/pkg/aws/organizations"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
	"github.com/6cclab/stackyard/pkg/aws/sfn"
	"github.com/6cclab/stackyard/pkg/aws/stack/authorization"
	"github.com/6cclab/stackyard/pkg/aws/sts"
)

type iamAuthorization struct {
	stack *Stack
	iam   *iam.Service
	mode  string
}

func (s *Stack) enableIAM() {
	if s.cfg.IAMEnforcement != "enforce" && s.cfg.IAMEnforcement != "log" {
		return
	}
	a := iamAuthorization{stack: s, iam: Get[*iam.Service](s, "iam"), mode: s.cfg.IAMEnforcement}
	s.Edge.SetAuthorizer(a.edge)
	stsService := Get[*sts.Service](s, "sts")
	stsService.SetTrustAuthorizer(a.trust)
	userPools, _ := Lookup[awslocal.TokenVerifier](s, "cognito-idp")
	stsService.SetWebIdentityOptions(sts.WebIdentityOptions{
		ClientIDs: a.iam.OIDCClientIDs, UserPools: userPools, Endpoint: s.Endpoint,
		IdentityPools: Get[*cognito.Identity](s, "cognito-identity").VerifyOpenIDToken,
	})
	Get[*lambda.Service](s, "lambda").SetExecutionCredentials(func(ctx context.Context, role, source, account string) (string, string, string, time.Time, error) {
		credentials, err := stsService.IssueServiceRoleCredentials(ctx, role, "lambda.amazonaws.com", source, account)
		return credentials.AccessKeyId, credentials.SecretAccessKey, credentials.SessionToken, credentials.Expiration.Time, err
	})
	Get[*lambda.Service](s, "lambda").SetMappingAuthorization(a.mapping)
	Get[*sfn.Service](s, "states").SetTaskAuthorization(a.task)
	Get[*kms.Service](s, "kms").SetForwardedAuthorization(a.kmsForwarded)
	Get[*lambda.Service](s, "lambda").SetDestinationTargets(s.Targets)
	Get[*ecr.Service](s, "ecr").SetReplicationAuthorization(a.ecrReplication)
	s.Targets.SetAuthorizer(a.delivery)
}

func (a iamAuthorization) edge(r *http.Request, service string) protocol.Authorizer {
	return func(ctx context.Context, operation string, input any) error {
		caller := protocol.CallerFrom(ctx)
		if service == "sts" {
			if caller.AccessKey == "" && operation == "AssumeRole" {
				return a.failure(service, "Missing Authentication Token")
			}
			switch operation {
			case "GetCallerIdentity", "GetSessionToken", "AssumeRole", "AssumeRoleWithWebIdentity", "AssumeRoleWithSAML":
				return nil
			}
		}
		if service == "cognito-idp" && authorization.CognitoTokenOperation(operation) {
			return nil
		}
		principal, err := a.principal(ctx, caller)
		if err != nil {
			return a.failure(service, "aws-local couldn't evaluate the caller's IAM policies.")
		}
		action, mapped := authorization.Action(service, operation)
		if !mapped {
			return a.failure(service, "aws-local doesn't know which IAM action "+service+"."+operation+" needs.")
		}
		fields := authorization.InputMap(input)
		if service == "organizations" || service == "account" {
			if org, ok := Lookup[*organizations.Service](a.stack, "organizations"); ok {
				if fields == nil {
					fields = map[string]any{}
				}
				if err := org.AuthorizationFields(ctx, service, fields); err != nil {
					return a.failure(service, "aws-local couldn't resolve the organization resources.")
				}
			}
		}
		if service == "ssm" {
			if err := a.stack.ssmResourceFields(ctx, operation, fields); err != nil {
				return err
			}
		}
		if service == "eks" {
			if svc, ok := Lookup[*eks.Service](a.stack, "eks"); ok {
				if arn := svc.AuthorizationResource(ctx, caller, operation, fields); arn != "" {
					fields["ResourceArn"] = arn
				}
			}
		}

		if service == "iam" && !strings.HasPrefix(operation, "Create") {
			fields = a.iamResources(ctx, caller, principal, operation, fields)
		}
		if service == "dynamodb" {
			if checks, compound := authorization.DynamoDBChecks(operation, fields); compound {
				if len(checks) == 0 {
					return a.failure(service, "aws-local couldn't work out which actions and tables the DynamoDB request needs.")
				}
				for _, check := range checks {
					scope := a.requestContext(ctx, r, caller, principal, service, check.Fields)
					authorization.ConditionInputs(check.Action, check.Fields, scope)
					for _, arn := range authorization.Resources(check.Action, caller, check.Fields) {
						if err := a.check(ctx, service, makeRequest(caller, principal, check.Action, arn, scope), principal.Policies); err != nil {
							return err
						}
					}
				}
				return nil
			}
		}
		if service == "kms" {
			if err := kmsGrantFields(operation, fields); err != nil {
				return err
			}
		}
		if service == "kms" && (operation == "Decrypt" || operation == "ReEncrypt") {
			return a.kmsCryptAuthorization(ctx, r, operation, caller, principal, fields)
		}
		if service == "s3" && fields["VersionId"] != nil && fields["VersionId"] != "" {
			switch action {
			case "s3:GetObject":
				action = "s3:GetObjectVersion"
			case "s3:DeleteObject":
				action = "s3:DeleteObjectVersion"
			case "s3:GetObjectTagging":
				action = "s3:GetObjectVersionTagging"
			case "s3:PutObjectTagging":
				action = "s3:PutObjectVersionTagging"
			case "s3:DeleteObjectTagging":
				action = "s3:DeleteObjectVersionTagging"
			case "s3:GetObjectAcl":
				action = "s3:GetObjectVersionAcl"
			case "s3:PutObjectAcl":
				action = "s3:PutObjectVersionAcl"
			}
		}
		scope := a.requestContext(ctx, r, caller, principal, service, fields)
		authorization.ConditionInputs(action, fields, scope)
		if service == "secretsmanager" {
			if resolver, ok := a.stack.services[service].(interface {
				AuthorizationSecret(context.Context, string) (string, error)
			}); ok {
				if ref, ok := fields["SecretId"].(string); ok {
					if arn, err := resolver.AuthorizationSecret(ctx, ref); err == nil {
						fields["SecretId"] = arn
					}
				}
			}
		}
		if service == "kinesis" {
			a.kinesisStream(ctx, fields)
		}
		if service == "autoscaling" {
			if svc, ok := a.stack.services[service].(interface {
				AuthorizationResources(context.Context, map[string]any) []string
			}); ok {
				fields["ResourceArn"] = svc.AuthorizationResources(ctx, fields)
			}
		}
		resources := authorization.Resources(action, caller, fields)
		if service == "s3" {
			if resource := s3AuthorizationResource(fields); resource != "" {
				resources = []string{resource}
			}
		}
		if arn, ok := authorization.APIGatewayResource(service, operation, caller, fields); ok {
			resources = []string{arn}
		}
		if service == "kms" {
			if resolver, ok := a.stack.services[service].(interface {
				AuthorizationKey(context.Context, string) (string, error)
			}); ok {
				for _, field := range []string{"KeyId", "SourceKeyId", "DestinationKeyId", "TargetKeyId"} {
					if ref, ok := fields[field].(string); ok && ref != "" {
						arn, err := resolver.AuthorizationKey(ctx, ref)
						if err == nil {
							if len(resources) == 1 && resources[0] == "*" {
								resources = nil
							}
							for i, v := range resources {
								if v == ref || strings.HasSuffix(v, ":key/"+ref) {
									resources = append(resources[:i], resources[i+1:]...)
									break
								}
							}
							resources = append(resources, arn)
						}
					}
				}
			}
		}
		for _, resource := range resources {
			req := makeRequest(caller, principal, action, resource, scope)
			if caller.AccessKey == "" &&
				!unsignedAuthorized(service, operation) {
				req.Principal, req.PrincipalType, req.Root, req.Account = "anonymous", "Anonymous", false, ""
				req.PrincipalARN = ""
				req.Context = maps.Clone(req.Context)
				delete(req.Context, "aws:PrincipalArn")
				delete(req.Context, "aws:userid")
				req.Context["aws:PrincipalAccount"] = []string{"anonymous"}
				req.Context["aws:PrincipalType"] = []string{"Anonymous"}
			}
			var err error
			if bucket, _ := fields["Bucket"].(string); service == "s3" && bucket != "" {
				apARN, _ := fields["AccessPointArn"].(string)
				err = a.checkS3(ctx, req, principal.Policies, fields, apARN)
			} else {
				err = a.check(ctx, service, req, principal.Policies)
			}
			if err != nil {
				return err
			}
		}
		passedTo, roles := authorization.PassedRoles(service, operation, fields)
		for _, role := range roles {
			if service == "scheduler" {
				arn, err := awslocal.ParseARN(role)
				if err != nil || arn.Account != caller.Account {
					return a.failure(service, "Cross-account pass role is not allowed.")
				}
			}
			scope["iam:PassedToService"] = []string{passedTo}
			if err := a.check(ctx, service, makeRequest(caller, principal, "iam:PassRole", role, scope), principal.Policies); err != nil {
				return err
			}
		}
		return nil
	}
}

func (a iamAuthorization) principal(ctx context.Context, caller protocol.Caller) (iam.PrincipalPolicies, error) {
	principal, err := a.iam.PrincipalPolicies(ctx, caller.Arn)
	if err != nil {
		return principal, err
	}
	if session, ok := a.session(ctx, caller.AccessKey); ok {
		for k, v := range session.Tags {
			principal.Tags[k] = v
		}
		principal.Policies.Session, err = a.iam.SessionPolicies(ctx, caller.Account, session)
	}
	return principal, err
}

func (a iamAuthorization) session(ctx context.Context, key string) (awslocal.Session, bool) {
	if key == "" {
		return awslocal.Session{}, false
	}
	if session, ok := awslocal.RequestSession(ctx, key); ok {
		return session, true
	}
	id, ok := a.stack.Creds.Lookup(key)
	return id.Session, ok
}

func makeRequest(c protocol.Caller, p iam.PrincipalPolicies, action, resource string, keys map[string][]string) policy.Request {
	a, _ := awslocal.ParseARN(resource)
	return policy.Request{Action: action, Resource: resource, Principal: c.Arn, PrincipalARN: p.ARN,
		Account: c.Account, PrincipalType: p.Type, ResourceAccount: a.Account, Context: keys, Root: p.Type == "Account"}
}

func contextKeys(c protocol.Caller, p iam.PrincipalPolicies, now time.Time) map[string][]string {
	keys := map[string][]string{
		"aws:PrincipalArn": {p.ARN}, "aws:PrincipalAccount": {c.Account}, "aws:PrincipalType": {p.Type},
		"aws:userid": {c.UserID}, "aws:RequestedRegion": {c.Region},
		"aws:CurrentTime": {now.UTC().Format(time.RFC3339)}, "aws:EpochTime": {strconv.FormatInt(now.Unix(), 10)},
		"aws:MultiFactorAuthPresent": {"false"},
	}
	if p.Username != "" {
		keys["aws:username"] = []string{p.Username}
	}
	for name, value := range p.Tags {
		keys["aws:PrincipalTag/"+name] = []string{value}
	}
	return keys
}

func inputContext(service string, r *http.Request, fields map[string]any, keys map[string][]string) {
	addTag := func(name, value string) {
		keys["aws:RequestTag/"+name] = []string{value}
		keys["aws:TagKeys"] = append(keys["aws:TagKeys"], name)
	}
	for _, key := range []string{"Tags", "tags"} {
		switch tags := fields[key].(type) {
		case map[string]string:
			for name, value := range tags {
				addTag(name, value)
				if service == "s3" {
					keys["s3:RequestObjectTag/"+name] = []string{value}
					keys["s3:RequestObjectTagKeys"] = append(keys["s3:RequestObjectTagKeys"], name)
				}
			}
		case map[string]any:
			for k, v := range tags {
				if value, ok := v.(string); ok {
					addTag(k, value)
				}
			}
		case []any:
			for _, raw := range tags {
				if tag, ok := raw.(map[string]any); ok {
					name, _ := tag["Key"].(string)
					value, _ := tag["Value"].(string)
					if name != "" {
						addTag(name, value)
					}
				}
			}
		}
	}
	for _, key := range []string{"TagKeys", "tagKeys"} {
		if values, ok := fields[key].([]any); ok {
			for _, value := range values {
				if name, ok := value.(string); ok {
					keys["aws:TagKeys"] = append(keys["aws:TagKeys"], name)
				}
			}
		}
	}
	switch service {
	case "s3":
		if r.URL == nil {
			return
		}
		for _, key := range []string{"prefix", "delimiter", "max-keys"} {
			if value, ok := r.URL.Query()[key]; ok {
				keys["s3:"+key] = value
			}
		}
		if raw := r.Header.Get("X-Amz-Tagging"); raw != "" {
			if tags, err := url.ParseQuery(raw); err == nil {
				for name, values := range tags {
					keys["s3:RequestObjectTag/"+name] = values
					keys["s3:RequestObjectTagKeys"] = append(keys["s3:RequestObjectTagKeys"], name)
					if len(values) == 1 {
						addTag(name, values[0])
					}
				}
			}
		}
		for name, values := range r.Header {
			name = strings.ToLower(name)
			if strings.HasPrefix(name, "x-amz-") {
				keys["s3:"+name] = values
			}
		}
	case "kms":
		if caller, ok := protocol.LookupCaller(r.Context()); ok {
			keys["kms:CallerAccount"] = []string{caller.Account}
		}
		if encryption, ok := fields["EncryptionContext"].(map[string]any); ok {
			for name, value := range encryption {
				if text, ok := value.(string); ok {
					keys["kms:EncryptionContext:"+name] = []string{text}
					keys["kms:EncryptionContextKeys"] = append(keys["kms:EncryptionContextKeys"], name)
				}
			}
		}
		kmsGrantContext(r, fields, keys)
	}
}

func (a iamAuthorization) check(ctx context.Context, service string, req policy.Request, policies policy.Policies) error {
	arn, _ := awslocal.ParseARN(req.Resource)
	if source, ok := a.stack.services[arn.Service].(awslocal.ResourcePolicies); ok {
		binding, err := source.ResourcePolicy(ctx, req.Resource)
		if err != nil && !resourceMissing(err) {
			return a.failure(service, "aws-local couldn't evaluate the resource's policy.")
		}
		if binding.Account != "" {
			req.ResourceAccount = binding.Account
		}
		if len(binding.Tags)+len(binding.Context) > 0 {
			req.Context = maps.Clone(req.Context)
		}
		maps.Copy(req.Context, binding.Context)
		for k, v := range binding.Tags {
			req.Context["aws:ResourceTag/"+k] = []string{v}
		}
		if binding.Document != "" {
			doc, err := policy.Parse(binding.Document)
			if err != nil {
				return a.failure(service, "aws-local couldn't evaluate the resource's policy.")
			}
			if arn.Service == "kms" {
				grants, delegated := doc.KeyPolicy(req.ResourceAccount)
				delegation := req
				delegation.Principal, delegation.PrincipalARN = "arn:aws:iam::"+req.ResourceAccount+":root", ""
				delegation.PrincipalType = "Service"
				delegation.Account = req.ResourceAccount
				if err := a.organizationContext(ctx, &delegation, &policy.Policies{}); err != nil {
					return a.failure(service, "aws-local couldn't evaluate the organization policies.")
				}
				allowsIAM := req.Account == req.ResourceAccount && policy.Evaluate(delegation, policy.Policies{Resource: []policy.Document{delegated}}).Allowed
				if req.Root {
					grants = append(grants, delegated...)
				} else {
					req.RequireResource = !allowsIAM
				}
				doc = grants
			}
			policies.Resource = append(policies.Resource, doc)
		}
	}
	if err := a.organizationContext(ctx, &req, &policies); err != nil {
		return a.failure(service, "aws-local couldn't evaluate the organization policies.")
	}
	if err := a.endpointPolicy(ctx, service, req); err != nil {
		return err
	}
	result := policy.Evaluate(req, policies)
	if result.Allowed {
		return nil
	}
	if !result.Explicit && result.Policy != policy.SCP && result.Policy != policy.RCP && arn.Service == "kms" && a.kmsGrantAllows(ctx, req) {
		return nil
	}
	message := "User: " + req.Principal + " is not authorized to perform: " + req.Action + " on resource: " + req.Resource + " " + result.Reason(req.Action)
	return a.failure(service, message)
}

// endpointPolicy applies the policy of the VPC endpoint a request came
// through, on top of the other policies: it can only take access away. An
// endpoint with no policy allows everything. Passing a role isn't a call
// through the endpoint, so it isn't checked.
func (a iamAuthorization) endpointPolicy(ctx context.Context, service string, req policy.Request) error {
	endpoint, ok := awslocal.VPCEndpointFrom(ctx)
	if !ok || endpoint.Policy == "" || req.Action == "iam:PassRole" {
		return nil
	}
	doc, err := policy.Parse(endpoint.Policy)
	if err != nil {
		return a.failure(service, "aws-local couldn't evaluate the VPC endpoint's policy.")
	}
	req.Context = maps.Clone(req.Context)
	req.Context["aws:SourceVpce"] = []string{endpoint.ID}
	req.Context["aws:SourceVpc"] = []string{endpoint.VPC}
	result := policy.Evaluate(withEndpointRequest(req), policy.Policies{Resource: []policy.Document{doc}})
	if result.Allowed {
		return nil
	}
	reason := "because no VPC endpoint policy allows the " + req.Action + " action"
	if result.Explicit {
		reason = "with an explicit deny in a VPC endpoint policy"
	}
	return a.failure(service, "User: "+req.Principal+" is not authorized to perform: "+req.Action+" on resource: "+req.Resource+" "+reason)
}

// withEndpointRequest makes the endpoint policy the only grant that counts: the
// caller needs a matching statement, whatever account it is in.
func withEndpointRequest(req policy.Request) policy.Request {
	req.RequireResource, req.Root = true, true
	return req
}

func resourceMissing(err error) bool {
	api := protocol.AsError(err)
	switch api.Code {
	case "NotFoundException", "ResourceNotFoundException", "RepositoryNotFoundException", "AWS.SimpleQueueService.NonExistentQueue", "QueueDoesNotExist", "NonExistentQueue", "NotFound", "NoSuchEntity", "ResourceNotFound":
		return true
	}
	// S3 conveys a missing bucket with its REST error type.
	return strings.HasPrefix(err.Error(), "NoSuchBucket:")
}

func (a iamAuthorization) failure(service, message string) error {
	if a.mode == "log" {
		log.Print(message)
		return nil
	}
	status, code := http.StatusForbidden, "AccessDenied"
	switch service {
	case "dynamodb", "kms", "logs", "ssm", "ecr":
		status, code = http.StatusBadRequest, "AccessDeniedException"
	case "sns":
		code = "AuthorizationError"
	case "lambda", "secretsmanager", "events", "firehose", "kinesis", "states", "cognito-idp", "cognito-identity", "organizations", "sso-admin", "identitystore", "account", "scheduler", "s3tables", "servicediscovery":
		code = "AccessDeniedException"
	}
	return protocol.Errorf(status, code, "%s", message)
}

func (a iamAuthorization) trust(ctx context.Context, trust sts.TrustRequest) error {
	caller, ok := protocol.LookupCaller(ctx)
	var principal iam.PrincipalPolicies
	var err error
	if trust.PrincipalType == "" && ok {
		principal, err = a.principal(ctx, caller)
		if err != nil {
			return a.failure("sts", "aws-local couldn't evaluate the caller's IAM policies.")
		}
	} else {
		caller.Arn = trust.Principal
		principal = iam.PrincipalPolicies{ARN: trust.Principal, Type: trust.PrincipalType}
	}
	if caller.Arn == "" {
		caller.Arn = "anonymous"
	}
	keys := contextKeys(caller, principal, a.stack.Now())
	if trust.PrincipalType == "" && ok {
		// The caller's own session counts: a trust policy can require a caller
		// that signed in with MFA.
		if session, found := a.session(ctx, caller.AccessKey); found {
			a.mfaKeys(keys, session)
		}
	}
	for k, v := range trust.Context {
		keys[k] = v
	}
	req := makeRequest(caller, principal, trust.Action, trust.RoleARN, keys)
	req.RequireResource = true
	binding, err := a.iam.TrustPolicy(ctx, trust.RoleARN)
	if err == nil {
		doc, parseErr := policy.Parse(binding.Document)
		if parseErr == nil {
			principal.Policies.Resource = []policy.Document{doc}
		}
	}
	return a.check(ctx, "sts", req, principal.Policies)
}

func (a iamAuthorization) delivery(ctx context.Context, target string, message awslocal.Message) error {
	source, err := awslocal.ParseARN(message.Source)
	if err != nil {
		return nil
	}
	dest, err := awslocal.ParseARN(target)
	if err != nil {
		return err
	}
	// Systems Manager status changes are AWS service events on the local default bus.
	if source.Service == "ssm" && strings.HasPrefix(source.Resource, "command/") &&
		dest.Service == "events" && dest.Resource == "event-bus/default" &&
		source.Account == dest.Account && source.Region == dest.Region {
		return nil
	}
	// These service-linked roles can act on resources in the originating account.
	if source.Region == dest.Region && source.Account != "" {
		if source.Service == "cloudwatch" && (dest.Service == "autoscaling" && source.Account == dest.Account ||
			dest.Service == "automate" && dest.Account == "ec2") {
			return nil
		}
		if source.Service == "autoscaling" && source.Account == dest.Account && message.RoleARN == "" &&
			(dest.Service == "sns" || dest.Service == "sqs" || dest.Service == "events") {
			return nil
		}
	}
	action := message.Action
	if action == "" {
		action = map[string]string{"sqs": "sqs:SendMessage", "sns": "sns:Publish", "lambda": "lambda:InvokeFunction",
			"events": "events:PutEvents", "logs": "logs:PutLogEvents", "states": "states:StartExecution",
			"kinesis": "kinesis:PutRecord", "firehose": "firehose:PutRecord", "s3": "s3:PutObject"}[dest.Service]
	}
	if action == "" {
		return a.failure(dest.Service, "aws-local doesn't know which IAM action delivery to "+target+" needs.")
	}
	// CloudWatch's service-linked roles authorize its own account's OpsCenter
	// and Incident Manager alarm actions.
	if source.Service == "cloudwatch" && strings.HasPrefix(source.Resource, "alarm:") && source.Account != "" &&
		source.Account == dest.Account && message.RoleARN == "" {
		if (action == "ssm:CreateOpsItem" && dest.Service == "ssm" && source.Region == dest.Region && strings.HasPrefix(dest.Resource, "opsitem:")) ||
			(action == "ssm-incidents:StartIncident" && dest.Service == "ssm-incidents" && dest.Region == "" && strings.HasPrefix(dest.Resource, "responseplan/")) {
			return nil
		}
	}

	account := message.SourceAccount
	if account == "" {
		account = source.Account
	}
	if account == "" && source.Service == "s3" {
		if provider, ok := a.stack.services["s3"].(awslocal.ResourcePolicies); ok {
			if binding, err := provider.ResourcePolicy(ctx, message.Source); err == nil {
				account = binding.Account
			}
		}
	}
	service := source.Service

	if service == "monitoring" {
		service = "cloudwatch"
	}
	principal := service + ".amazonaws.com"
	if service == "s3" && strings.HasPrefix(source.Resource, "job/") {
		principal = "batchoperations.s3.amazonaws.com" // S3 Batch Operations jobs
	}
	if service == "elasticloadbalancing" && dest.Service == "s3" {
		principal = "logdelivery.elasticloadbalancing.amazonaws.com"
	}
	if service == "cloudwatch" && strings.HasPrefix(source.Resource, "metric-stream/") {
		principal = "streams.metrics.cloudwatch.amazonaws.com"
	}
	if service == "cloudwatch" && dest.Service == "lambda" {
		principal = "lambda.alarms.cloudwatch.amazonaws.com"
	}
	caller := protocol.Caller{Region: dest.Region, Arn: principal}
	p := iam.PrincipalPolicies{ARN: principal, Type: "Service"}
	keys := contextKeys(caller, p, a.stack.Now())
	keys["aws:SourceArn"] = []string{message.Source}
	if account != "" {
		keys["aws:SourceAccount"] = []string{account}
	}
	if message.RoleARN != "" {
		caller, err = a.roleCaller(ctx, message.RoleARN, serviceCall{message.Source, account, principal}, dest.Region)
		if err != nil {
			return err
		}
		p, err = a.principal(ctx, caller)
		if err != nil {
			return a.failure(dest.Service, "aws-local couldn't evaluate the delivery role's IAM policies.")
		}
		for k, v := range contextKeys(caller, p, a.stack.Now()) {
			keys[k] = v
		}
		keys["aws:CalledVia"] = []string{principal}
	}
	return a.check(ctx, dest.Service, makeRequest(caller, p, action, target, keys), p.Policies)
}

type serviceCallKey struct{}

type serviceCall struct{ arn, account, principal string }

func (a iamAuthorization) roleCaller(ctx context.Context, role string, call serviceCall, region string) (protocol.Caller, error) {
	source := call.arn
	if call.principal == "scheduler.amazonaws.com" {
		source = schedulerGroupSource(source)
	}
	credentials, err := Get[*sts.Service](a.stack, "sts").IssueServiceRoleCredentials(ctx, role, call.principal, source, call.account)
	if err != nil {
		return protocol.Caller{}, err
	}
	id, _ := a.stack.Creds.Lookup(credentials.AccessKeyId)
	return protocol.Caller{Region: region, Arn: id.Arn, Account: id.Account, UserID: id.UserID, AccessKey: id.AccessKey}, nil
}

func (a iamAuthorization) task(ctx context.Context, role, source, service string) (context.Context, protocol.Authorizer, error) {
	arn, err := awslocal.ParseARN(source)
	if err != nil {
		return ctx, nil, err
	}
	ctx, err = a.serviceRoleContext(ctx, role, serviceCall{source, arn.Account, "states.amazonaws.com"}, arn.Region)
	if err != nil {
		return ctx, nil, err
	}
	return ctx, a.serviceAuthorizer(ctx, service), nil
}

func (a iamAuthorization) serviceRoleContext(ctx context.Context, role string, call serviceCall, region string) (context.Context, error) {
	caller, err := a.roleCaller(ctx, role, call, region)
	if err != nil {
		return ctx, err
	}
	return protocol.WithCaller(context.WithValue(ctx, serviceCallKey{}, call), caller), nil
}

func (a iamAuthorization) serviceAuthorizer(ctx context.Context, service string) protocol.Authorizer {
	request := &http.Request{Header: http.Header{}}
	return a.edge(request.WithContext(ctx), service)
}

func (a iamAuthorization) mapping(ctx context.Context, role, source, account, target string, actions []string) error {
	arn, err := awslocal.ParseARN(target)
	if err != nil {
		return err
	}
	call := serviceCall{source, account, "lambda.amazonaws.com"}
	caller, err := a.roleCaller(ctx, role, call, arn.Region)
	if err != nil {
		return err
	}
	principal, err := a.principal(ctx, caller)
	if err != nil {
		return a.failure(arn.Service, "aws-local couldn't evaluate the Lambda execution role's IAM policies.")
	}
	keys := contextKeys(caller, principal, a.stack.Now())
	keys["aws:SourceArn"] = []string{source}
	keys["aws:SourceAccount"] = []string{account}
	keys["aws:CalledVia"] = []string{call.principal}
	for _, action := range actions {
		if err := a.check(ctx, arn.Service, makeRequest(caller, principal, action, target, keys), principal.Policies); err != nil {
			return err
		}
	}
	return nil
}

func (a iamAuthorization) requestContext(ctx context.Context, r *http.Request, caller protocol.Caller, principal iam.PrincipalPolicies, service string, fields map[string]any) map[string][]string {
	scope := contextKeys(caller, principal, a.stack.Now())
	if source, ok := ctx.Value(serviceCallKey{}).(serviceCall); ok {
		scope["aws:SourceArn"] = []string{source.arn}
		scope["aws:SourceAccount"] = []string{source.account}
		scope["aws:CalledVia"] = []string{source.principal}
	}
	if address, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		scope["aws:SourceIp"] = []string{address}
	}
	scope["aws:SecureTransport"] = []string{strconv.FormatBool(r.TLS != nil)}
	if endpoint, ok := awslocal.VPCEndpointFrom(ctx); ok {
		// A request through a VPC endpoint has a private source address, which
		// IAM reports as aws:VpcSourceIp, not aws:SourceIp.
		if ip, found := scope["aws:SourceIp"]; found {
			scope["aws:VpcSourceIp"] = ip
			delete(scope, "aws:SourceIp")
		}
		scope["aws:SourceVpce"] = []string{endpoint.ID}
		scope["aws:SourceVpc"] = []string{endpoint.VPC}
	}
	if session, ok := a.session(ctx, caller.AccessKey); ok {
		a.mfaKeys(scope, session)
	}
	if authType, ok := lambda.FunctionURLAuthType(ctx); service == "lambda" && ok {
		scope["lambda:FunctionUrlAuthType"] = []string{authType}
		scope["lambda:InvokedViaFunctionUrl"] = []string{"true"}
	}
	inputContext(service, r, fields, scope)

	return scope
}

// mfaKeys sets the MFA condition keys from a session: whether a one-time code
// was checked when it was issued, and how long ago.
func (a iamAuthorization) mfaKeys(keys map[string][]string, session awslocal.Session) {
	keys["aws:MultiFactorAuthPresent"] = []string{strconv.FormatBool(session.MFA)}
	if session.MFA && session.MFATime > 0 {
		keys["aws:MultiFactorAuthAge"] = []string{strconv.FormatInt(max(a.stack.Now().Unix()-session.MFATime, 0), 10)}
	}
}

// These APIs authenticate through their own token or a confirmation token.
func unsignedAuthorized(service, operation string) bool {
	switch service {
	case "sns":
		return operation == "ConfirmSubscription" || operation == "Unsubscribe"
	case "cognito-identity":
		return operation == "GetId" || operation == "GetOpenIdToken" || operation == "GetCredentialsForIdentity"
	case "cognito-idp":
		switch operation {
		case "SignUp", "ConfirmSignUp", "ResendConfirmationCode", "InitiateAuth", "RespondToAuthChallenge",
			"GetUser", "UpdateUserAttributes", "DeleteUser", "ChangePassword", "ForgotPassword", "ConfirmForgotPassword",
			"VerifyUserAttribute", "GetUserAttributeVerificationCode", "GlobalSignOut", "RevokeToken",
			"AssociateSoftwareToken", "VerifySoftwareToken", "SetUserMFAPreference", "GetTokensFromRefreshToken":
			return true
		}
	}
	return false
}

func (a iamAuthorization) iamResources(ctx context.Context, caller protocol.Caller, principal iam.PrincipalPolicies, operation string, fields map[string]any) map[string]any {
	if fields == nil {
		fields = map[string]any{}
	}
	if principal.Type == "User" {
		switch operation {
		case "GetUser", "ListAccessKeys", "CreateAccessKey", "DeleteAccessKey", "UpdateAccessKey", "ChangePassword":
			if name, _ := fields["UserName"].(string); name == "" {
				fields["UserNameWithPath"] = principal.ARN
			}
		}
	}
	for field, kind := range map[string]string{"UserName": "user", "RoleName": "role", "GroupName": "group", "InstanceProfileName": "instance-profile", "PolicyName": "policy"} {
		if name, ok := fields[field].(string); ok && name != "" {
			if arn, err := a.iam.AuthorizationARN(ctx, caller.Account, kind, name); err == nil && arn != "" {
				fields[field+"WithPath"] = arn
			}
		}
	}
	return fields
}
