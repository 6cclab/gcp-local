package s3

import (
	"context"
	"encoding/xml"
	"net/url"
	"strings"

	"gcp-local/pkg/aws/awslocal"
	"gcp-local/pkg/aws/protocol"
)

func (s *Service) ResourcePolicy(ctx context.Context, arn string) (awslocal.ResourcePolicy, error) {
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
	in := map[string]any{"Bucket": rq.bucket, "Key": rq.key, "VersionId": rq.q.Get("versionId")}
	if err := protocol.Authorize(rq.ctx, op, in); err != nil {
		return err
	}
	if op == "CopyObject" || op == "UploadPartCopy" {
		raw, query, _ := strings.Cut(rq.r.Header.Get("X-Amz-Copy-Source"), "?")
		decoded, err := url.PathUnescape(strings.TrimPrefix(raw, "/"))
		if err != nil {
			return invalidArgument("Invalid copy source")
		}
		bucket, key, _ := strings.Cut(decoded, "/")
		params, _ := url.ParseQuery(query)
		return protocol.Authorize(rq.ctx, "GetObject", map[string]any{"Bucket": bucket, "Key": key, "VersionId": params.Get("versionId")})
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
	return protocol.Authorize(rq.ctx, operation, map[string]any{
		"Bucket": rq.bucket, "Key": rq.key, "VersionId": rq.q.Get("versionId"), "Tags": fields,
	})
}
