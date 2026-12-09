package s3

import (
	"context"
	"encoding/xml"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

func (s *Service) ResourcePolicy(ctx context.Context, arn string) (awslocal.ResourcePolicy, error) {
	if !strings.HasPrefix(arn, "arn:aws:s3:::") {
		// Control-plane access uses the access point ARN and identity policy.
		return awslocal.ResourcePolicy{}, nil
	}
	name := strings.TrimPrefix(arn, "arn:aws:s3:::")
	name, key, _ := strings.Cut(name, "/")
	bucket, err := s.st.bucket(ctx, s.st.db, name)
	if err != nil {
		return awslocal.ResourcePolicy{}, err
	}
	raw, _, err := s.st.config(ctx, s.st.db, name, "policy")
	if err != nil {
		return awslocal.ResourcePolicy{}, err
	}
	result := awslocal.ResourcePolicy{Account: bucket.Account, Document: string(raw), Tags: map[string]string{}}
	tags, exists, err := s.st.config(ctx, s.st.db, name, "tagging")
	if err != nil {
		return result, err
	}
	if exists {
		var doc struct {
			Tags []tag `xml:"TagSet>Tag"`
		}
		if err := xml.Unmarshal(tags, &doc); err != nil {
			return result, err
		}
		for _, tag := range doc.Tags {
			result.Tags[tag.Key] = tag.Value
		}
	}
	if key != "" {
		result.Tags = nil
		object, err := s.st.getObject(ctx, s.st.db, name, key, "")
		if err == nil {
			result.Context = map[string][]string{}
			for key, value := range object.Tags {
				result.Context["s3:ExistingObjectTag/"+key] = []string{value}
			}
			result.Tags = object.Tags
		}
	}
	result.Context = addResourceAccount(result.Context, bucket.Account)
	return result, nil
}

func addResourceAccount(keys map[string][]string, account string) map[string][]string {
	if keys == nil {
		keys = make(map[string][]string)
	}
	keys["s3:ResourceAccount"] = []string{account}
	return keys
}

func authorizeRequest(op string, rq *req) error {
	if !protocol.HasAuthorizer(rq.ctx) || op == "DeleteObjects" || op == "PutBucketTagging" || op == "PutObjectTagging" {
		return nil
	}
	in := rq.authorizationFields(rq.key, rq.q.Get("versionId"))
	if isDirectoryBucketName(rq.bucket) {
		// A session covers what it reads and writes: IAM checks the bucket's
		// s3express actions, not the object operations.
		delete(in, "Bucket")
		delete(in, "Key")
		delete(in, "VersionId")
		in["ResourceArn"] = awslocal.MakeARN("s3express", rq.caller.Region, rq.caller.Account, "bucket/"+rq.bucket)
		return protocol.Authorize(rq.ctx, directoryOperation(op), in)
	}
	if err := protocol.Authorize(rq.ctx, op, in); err != nil {
		return err
	}
	if (op == "PutObject" || op == "CopyObject" || op == "CreateMultipartUpload") && hasACL(rq.r) {
		if err := protocol.Authorize(rq.ctx, "PutObjectAcl", in); err != nil {
			return err
		}
	}

	return nil
}

func authorizeTags(rq *req, operation string, tags []tag) error {
	if !protocol.HasAuthorizer(rq.ctx) {
		return nil
	}
	fields := make(map[string]string, len(tags))
	for _, tag := range tags {
		fields[tag.Key] = tag.Value
	}
	input := rq.authorizationFields(rq.key, rq.q.Get("versionId"))
	input["Tags"] = fields
	return protocol.Authorize(rq.ctx, operation, input)
}

func (rq *req) authorizationFields(key, version string) map[string]any {
	fields := map[string]any{"Bucket": rq.bucket, "Key": key, "VersionId": version}
	if rq.accessPoint != nil {
		fields["AccessPointArn"] = rq.accessPoint.arn()
	}
	return fields
}
