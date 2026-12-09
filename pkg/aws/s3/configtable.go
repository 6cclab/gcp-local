package s3

import (
	"context"
	"encoding/xml"
	"net/http"
	"net/url"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

type objectVersionsInput struct {
	Bucket, Prefix, KeyMarker, VersionIdMarker string
}

type objectVersionsOutput struct {
	Versions                           []objectIn
	NextKeyMarker, NextVersionIdMarker string
	IsTruncated                        bool
}

type bucketConfigInput struct {
	Bucket                             string
	Body                               string
	ACL                                string
	TransitionDefaultMinimumObjectSize string
}

type bucketConfigOutput struct {
	Body string
}

func (s *Service) registerBucketConfigs(t *protocol.Table) {
	s.registerMetricConfigs(t)
	protocol.Register(t, "ListObjectVersions", func(ctx context.Context, in *objectVersionsInput) (*objectVersionsOutput, error) {
		q := url.Values{"versions": {""}, "prefix": {in.Prefix}, "key-marker": {in.KeyMarker}, "version-id-marker": {in.VersionIdMarker}}
		w := s.call(ctx, http.MethodGet, in.Bucket, "", q, nil, nil)
		if err := asError(w); err != nil {
			return nil, err
		}
		var raw listVersionsResult
		if err := xml.Unmarshal(w.Body.Bytes(), &raw); err != nil {
			return nil, err
		}
		out := &objectVersionsOutput{NextKeyMarker: raw.NextKeyMarker, NextVersionIdMarker: raw.NextVersionIdMarker, IsTruncated: raw.IsTruncated}
		for _, version := range raw.Entries {
			if version.XMLName.Local == "Version" {
				out.Versions = append(out.Versions, objectIn{Bucket: in.Bucket, Key: version.Key, VersionId: version.VersionId})
			}
		}
		return out, nil
	})
	protocol.Register(t, "HeadBucket", func(ctx context.Context, in *bucketIn) (*struct{}, error) {
		return nil, asError(s.call(ctx, http.MethodHead, in.Bucket, "", nil, nil, nil))
	})
	for _, sub := range bucketSubresources {
		if sub.query == "versioning" {
			continue
		}
		for _, method := range []struct{ http, name string }{{http.MethodGet, "Get"}, {http.MethodPut, "Put"}, {http.MethodDelete, "Delete"}} {
			protocol.Register(t, method.name+"Bucket"+sub.name, func(ctx context.Context, in *bucketConfigInput) (*bucketConfigOutput, error) {
				header := http.Header{}
				if in.ACL != "" {
					header.Set("X-Amz-Acl", in.ACL)
				}
				if in.TransitionDefaultMinimumObjectSize != "" {
					header.Set(minSizeHeader, in.TransitionDefaultMinimumObjectSize)
				}
				w := s.call(ctx, method.http, in.Bucket, "", url.Values{sub.query: {""}}, header, []byte(in.Body))
				if err := asError(w); err != nil {
					return nil, err
				}
				return &bucketConfigOutput{Body: w.Body.String()}, nil
			})
		}
	}
}
