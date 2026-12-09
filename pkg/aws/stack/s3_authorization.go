package stack

import (
	"context"
	"maps"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/iam/policy"
	"github.com/6cclab/stackyard/pkg/aws/s3"
)

func (a iamAuthorization) checkS3(ctx context.Context, req policy.Request, policies policy.Policies, fields map[string]any, apARN string) error {
	svc, ok := a.stack.services["s3"].(*s3.Service)
	if !ok {
		return a.check(ctx, "s3", req, policies)
	}
	bucket, _ := fields["Bucket"].(string)
	key, _ := fields["Key"].(string)
	version, _ := fields["VersionId"].(string)
	if apARN == "" {
		allowed, err := svc.ACLAllows(ctx, bucket, key, version, req.Action, req.Account)
		if err != nil && !resourceMissing(err) {
			return a.failure("s3", "aws-local couldn't evaluate the resource's ACL.")
		}
		if allowed {
			// The ACL grants the resource side. Cross-account callers still need
			// their identity-side permission and an explicit deny still wins.
			policies.Resource = append(policies.Resource, aclAllow)
		}
		return a.check(ctx, "s3", req, policies)
	}

	ap, err := svc.AccessPointAuthorization(ctx, apARN)
	if err != nil {
		return a.failure("s3", "aws-local couldn't evaluate the access point policy.")
	}
	binding, err := svc.ResourcePolicy(ctx, req.Resource)
	if err != nil {
		return a.failure("s3", "aws-local couldn't evaluate the bucket policy.")
	}
	req.Context = maps.Clone(req.Context)
	maps.Copy(req.Context, binding.Context)
	for k, v := range binding.Tags {
		req.Context["aws:ResourceTag/"+k] = []string{v}
	}
	req.Context["s3:DataAccessPointArn"] = []string{apARN}
	req.Context["s3:DataAccessPointAccount"] = []string{ap.Account}
	req.Context["s3:AccessPointNetworkOrigin"] = []string{ap.Origin}
	req.ResourceAccount = binding.Account
	if err := a.organizationContext(ctx, &req, &policies); err != nil {
		return a.failure("s3", "aws-local couldn't evaluate the organization policies.")
	}
	if result := s3ResourceDecision(req, binding.Document, policy.Policies{RCP: policies.RCP, ManagementAccount: policies.ManagementAccount}); !result.Allowed {
		return a.failure("s3", "Access denied by the bucket policy: "+result.Reason(req.Action))
	}

	req.Resource = apARN
	if key != "" {
		req.Resource += "/object/" + key
	}
	req.ResourceAccount = ap.Account
	if err := a.organizationContext(ctx, &req, &policies); err != nil {
		return a.failure("s3", "aws-local couldn't evaluate the organization policies.")
	}
	// Through an access point, a VPC endpoint policy has to allow the access point's ARN.
	if err := a.endpointPolicy(ctx, "s3", req); err != nil {
		return err
	}
	if ap.RestrictPublic && req.Account != ap.Account && req.PrincipalType != "Service" {
		return a.failure("s3", "Access denied by the access point's public access block.")
	}
	doc, err := policy.Parse(ap.Policy)
	if err != nil {
		return a.failure("s3", "The access point policy does not allow this action.")
	}
	if result := s3ResourceDecision(req, ap.Policy, policy.Policies{}); !result.Allowed {
		return a.failure("s3", "Access denied by the access point policy: "+result.Reason(req.Action))
	}
	policies.Resource = append(policies.Resource, doc)
	if result := policy.Evaluate(req, policies); !result.Allowed {
		return a.failure("s3", "Access denied through the access point: "+result.Reason(req.Action))
	}
	return nil
}

func s3ResourceDecision(req policy.Request, document string, controls policy.Policies) policy.Result {
	doc, err := policy.Parse(document)
	if err != nil {
		return policy.Result{Policy: policy.Resource}
	}
	// Both resources must independently grant access to the caller.
	req.RequireResource, req.Root = true, true
	controls.Resource = []policy.Document{doc}
	return policy.Evaluate(req, controls)
}

var aclAllow, _ = policy.Parse(`{"Statement":{"Effect":"Allow","Principal":"*","Action":"s3:*","Resource":"*"}}`)

func s3AuthorizationResource(fields map[string]any) string {
	if raw, _ := fields["ResourceArn"].(string); raw != "" {
		if arn, err := awslocal.ParseARN(raw); err == nil && (arn.Service == "s3" || arn.Service == "s3express" || arn.Service == "s3-object-lambda") {
			return raw
		}
	}
	bucket, _ := fields["Bucket"].(string)
	if bucket == "" {
		return ""
	}
	resource := "arn:aws:s3:::" + bucket
	if key, _ := fields["Key"].(string); key != "" {
		resource += "/" + key
	}
	return resource
}
