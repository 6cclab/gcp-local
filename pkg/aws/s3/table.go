package s3

import (
	"bytes"
	"context"
	"encoding/xml"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

// The console and other services call S3 through the same HTTP handler the
// SDKs use: call builds the request a client would send and serves it, so
// there's one implementation of each operation.

func (s *Service) call(ctx context.Context, method, bucket, key string, query url.Values, header http.Header, body []byte) *httptest.ResponseRecorder {
	u := &url.URL{Path: "/" + bucket}
	if key != "" {
		u.Path += "/" + key
	}
	u.RawQuery = query.Encode()
	r := httptest.NewRequestWithContext(ctx, method, u.String(), bytes.NewReader(body))
	r.Host = "s3.localhost"
	for k, v := range header {
		r.Header[k] = v
	}
	w := httptest.NewRecorder()
	s.serve(w, r)
	return w
}

// asError turns a failed call's response into an error.
func asError(w *httptest.ResponseRecorder) error {
	if w.Code < 300 {
		return nil
	}
	var e struct {
		Code    string `xml:"Code"`
		Message string `xml:"Message"`
	}
	xml.Unmarshal(w.Body.Bytes(), &e)
	if e.Code == "" {
		e.Code, e.Message = http.StatusText(w.Code), http.StatusText(w.Code)
	}
	return protocol.Errorf(w.Code, e.Code, "%s", e.Message)
}

// PutObject stores an object as account, for other services: Firehose
// deliveries, Lambda's packages.
func (s *Service) PutObject(ctx context.Context, account, region, bucket, key string, body []byte) error {
	ctx = protocol.WithCaller(ctx, protocol.Caller{Account: account, Region: region, Arn: "arn:aws:iam::" + account + ":root"})
	return asError(s.call(ctx, http.MethodPut, bucket, key, nil, nil, body))
}

// GetObject reads an object's body, for other services.
func (s *Service) GetObject(ctx context.Context, account, region, bucket, key, versionID string) ([]byte, error) {
	ctx = protocol.WithCaller(ctx, protocol.Caller{Account: account, Region: region, Arn: "arn:aws:iam::" + account + ":root"})
	q := url.Values{}
	if versionID != "" {
		q.Set("versionId", versionID)
	}
	w := s.call(ctx, http.MethodGet, bucket, key, q, nil, nil)
	if err := asError(w); err != nil {
		return nil, err
	}
	return w.Body.Bytes(), nil
}

type bucketIn struct {
	Bucket string `json:"Bucket"`
}

type createBucketIn struct {
	Bucket                     string `json:"Bucket"`
	ObjectLockEnabledForBucket bool   `json:"ObjectLockEnabledForBucket"`
	CreateBucketConfiguration  *struct {
		LocationConstraint string `json:"LocationConstraint"`
	} `json:"CreateBucketConfiguration"`
}

type listObjectsIn struct {
	Bucket            string `json:"Bucket"`
	Prefix            string `json:"Prefix"`
	Delimiter         string `json:"Delimiter"`
	MaxKeys           int    `json:"MaxKeys"`
	ContinuationToken string `json:"ContinuationToken"`
}

type objectIn struct {
	Bucket    string `json:"Bucket"`
	Key       string `json:"Key"`
	VersionId string `json:"VersionId"`
}

type headObjectOut struct {
	ContentType   string            `json:"ContentType"`
	ContentLength int64             `json:"ContentLength"`
	ETag          string            `json:"ETag"`
	LastModified  string            `json:"LastModified"`
	VersionId     string            `json:"VersionId,omitempty"`
	StorageClass  string            `json:"StorageClass"`
	Metadata      map[string]string `json:"Metadata,omitempty"`
	TagSet        []tag             `json:"TagSet"`
}

type versioningOut struct {
	Status string `json:"Status,omitempty"`
}

func (s *Service) newTable() *protocol.Table {
	t := protocol.NewTable("s3")
	request := func(ctx context.Context, bucket string) *req {
		return &req{ctx: ctx, caller: protocol.CallerFrom(ctx), bucket: bucket, q: url.Values{}}
	}
	protocol.Register(t, "ListBuckets", func(ctx context.Context, _ *struct{}) (*listBucketsResult, error) {
		return s.bucketsOf(request(ctx, ""))
	})
	protocol.Register(t, "CreateBucket", func(ctx context.Context, in *createBucketIn) (*struct{}, error) {
		var body []byte
		if in.CreateBucketConfiguration != nil && in.CreateBucketConfiguration.LocationConstraint != "" {
			body = []byte(`<CreateBucketConfiguration xmlns="` + XMLNS + `"><LocationConstraint>` + xmlEscape(in.CreateBucketConfiguration.LocationConstraint) + `</LocationConstraint></CreateBucketConfiguration>`)
		}
		header := http.Header{}
		if in.ObjectLockEnabledForBucket {
			header.Set("X-Amz-Bucket-Object-Lock-Enabled", "true")
		}
		return nil, asError(s.call(ctx, http.MethodPut, in.Bucket, "", nil, header, body))
	})
	protocol.Register(t, "DeleteBucket", func(ctx context.Context, in *bucketIn) (*struct{}, error) {
		return nil, asError(s.call(ctx, http.MethodDelete, in.Bucket, "", nil, nil, nil))
	})
	protocol.Register(t, "GetBucketVersioning", func(ctx context.Context, in *bucketIn) (*versioningOut, error) {
		b, err := s.st.bucket(ctx, s.st.db, in.Bucket)
		if err != nil {
			return nil, err
		}
		return &versioningOut{Status: b.Versioning}, nil
	})
	protocol.Register(t, "PutBucketVersioning", func(ctx context.Context, in *struct {
		Bucket                  string        `json:"Bucket"`
		VersioningConfiguration versioningOut `json:"VersioningConfiguration"`
	}) (*struct{}, error) {
		body := []byte(`<VersioningConfiguration xmlns="` + XMLNS + `"><Status>` + xmlEscape(in.VersioningConfiguration.Status) + `</Status></VersioningConfiguration>`)
		return nil, asError(s.call(ctx, http.MethodPut, in.Bucket, "", url.Values{"versioning": {""}}, nil, body))
	})
	protocol.Register(t, "ListObjectsV2", func(ctx context.Context, in *listObjectsIn) (*listV2Result, error) {
		rq := request(ctx, in.Bucket)
		rq.q.Set("prefix", in.Prefix)
		rq.q.Set("delimiter", in.Delimiter)
		if in.MaxKeys > 0 {
			rq.q.Set("max-keys", strconv.Itoa(in.MaxKeys))
		}
		if in.ContinuationToken != "" {
			rq.q.Set("continuation-token", in.ContinuationToken)
		}
		return s.listV2(rq)
	})
	protocol.Register(t, "HeadObject", func(ctx context.Context, in *objectIn) (*headObjectOut, error) {
		if _, err := s.st.bucket(ctx, s.st.db, in.Bucket); err != nil {
			return nil, err
		}
		o, err := s.st.getObject(ctx, s.st.db, in.Bucket, in.Key, in.VersionId)
		if err != nil {
			return nil, err
		}
		out := &headObjectOut{ContentType: o.Meta["Content-Type"], ContentLength: o.Size, ETag: o.ETag, LastModified: iso(o.Modified),
			StorageClass: o.StorageClass, Metadata: map[string]string{}, TagSet: sortedTags(o.Tags)}
		if o.VersionID != "null" {
			out.VersionId = o.VersionID
		}
		for k, v := range o.Meta {
			if len(k) > len("x-amz-meta-") && k[:len("x-amz-meta-")] == "x-amz-meta-" {
				out.Metadata[k[len("x-amz-meta-"):]] = v
			}
		}
		return out, nil
	})
	protocol.Register(t, "DeleteObject", func(ctx context.Context, in *objectIn) (*struct{}, error) {
		q := url.Values{}
		if in.VersionId != "" {
			q.Set("versionId", in.VersionId)
		}
		return nil, asError(s.call(ctx, http.MethodDelete, in.Bucket, in.Key, q, nil, nil))
	})
	s.registerObjectBodies(t)
	s.registerBucketConfigs(t)
	return t
}

type putObjectIn struct {
	Bucket      string `json:"Bucket"`
	Key         string `json:"Key"`
	Body        []byte `json:"Body"`
	ContentType string `json:"ContentType"`
}

type putObjectOut struct {
	ETag string `json:"ETag,omitempty"`
}

type getObjectOut struct {
	Body          []byte `json:"Body"`
	ContentType   string `json:"ContentType,omitempty"`
	ContentLength int64  `json:"ContentLength"`
	ETag          string `json:"ETag,omitempty"`
}

// registerObjectBodies adds the console's upload and download. Bodies are
// base64 in JSON, as SDK blobs are.
func (s *Service) registerObjectBodies(t *protocol.Table) {
	protocol.Register(t, "PutObject", func(ctx context.Context, in *putObjectIn) (*putObjectOut, error) {
		header := http.Header{}
		if in.ContentType != "" {
			header.Set("Content-Type", in.ContentType)
		}
		w := s.call(ctx, http.MethodPut, in.Bucket, in.Key, nil, header, in.Body)
		if err := asError(w); err != nil {
			return nil, err
		}
		return &putObjectOut{ETag: w.Header().Get("ETag")}, nil
	})
	protocol.Register(t, "GetObject", func(ctx context.Context, in *objectIn) (*getObjectOut, error) {
		q := url.Values{}
		if in.VersionId != "" {
			q.Set("versionId", in.VersionId)
		}
		w := s.call(ctx, http.MethodGet, in.Bucket, in.Key, q, nil, nil)
		if err := asError(w); err != nil {
			return nil, err
		}
		return &getObjectOut{Body: w.Body.Bytes(), ContentType: w.Header().Get("Content-Type"), ContentLength: int64(w.Body.Len()), ETag: w.Header().Get("ETag")}, nil
	})
}
