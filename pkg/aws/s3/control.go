package s3

import (
	"bytes"
	"encoding/xml"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
	"net/http"
	"net/url"
	"strings"
)

// S3 Control shares S3's signing name, so its requests reach this handler,
// under /v20180820/. The AWS provider reads and writes bucket tags through
// its tag operations (ListTagsForResource and friends, by bucket ARN); they
// work on the same tags as GetBucketTagging and PutBucketTagging.

const controlPrefix = "/v20180820/"

type controlTags struct {
	Tags []tag `xml:"Tags>Tag"`
}

type listTagsResult struct {
	XMLName xml.Name `xml:"http://awss3control.amazonaws.com/doc/2018-08-20/ ListTagsForResourceResult"`
	Tags    []tag    `xml:"Tags>Tag"`
}

func (s *Service) serveControl(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.EscapedPath(), controlPrefix)
	if rest == "accesspoint" || strings.HasPrefix(rest, "accesspoint/") {
		if err := s.controlAccessPoint(w, r, rest); err != nil {
			writeControlError(w, err)
		}
		return
	}
	if s.controlAdvanced(w, r, rest) {
		return
	}
	escapedArn, ok := strings.CutPrefix(rest, "tags/")
	if !ok {
		writeControlError(w, s3Errorf(501, "NotImplemented", "aws-local doesn't emulate S3 Control %s %s yet.", r.Method, r.URL.Path))
		return
	}
	arn, err := url.PathUnescape(escapedArn)
	if err != nil {
		writeControlError(w, invalidArgument("The resource ARN isn't URL-encoded correctly."))
		return
	}
	if ap, err := s.resolveAccessPoint(r.Context(), arn, ""); err != nil || ap != nil {
		if err == nil {
			err = s.controlAccessPointTags(w, r, ap)
		}
		if err != nil {
			writeControlError(w, err)
		}
		return
	}
	bucketName, ok := strings.CutPrefix(arn, "arn:aws:s3:::")
	if !ok || strings.Contains(bucketName, "/") {
		writeControlError(w, invalidArgument("Invalid S3 resource ARN: %s", arn))
		return
	}
	rq := &req{r: r, ctx: r.Context(), bucket: bucketName, q: r.URL.Query()}
	if _, err := s.ownedBucket(rq); err != nil {
		writeControlError(w, err)
		return
	}
	tags, err := s.bucketTags(rq)
	if err != nil {
		writeControlError(w, err)
		return
	}
	fields := map[string]any{"Bucket": bucketName}
	switch r.Method {
	case http.MethodGet:
		if err := protocol.Authorize(r.Context(), "ListTagsForResource", fields); err != nil {
			writeControlError(w, err)
			return
		}
		writeXML(w, 200, listTagsResult{Tags: sortedTags(tags)})
		return
	case http.MethodPost:
		var in controlTags
		if err := readXML(r.Body, &in); err != nil {
			writeControlError(w, err)
			return
		}
		if err := authorizeTags(rq, "TagResource", in.Tags); err != nil {
			writeControlError(w, err)
			return
		}
		for _, t := range in.Tags {
			tags[t.Key] = t.Value
		}
	case http.MethodDelete:
		fields["TagKeys"] = rq.q["tagKeys"]
		if err := protocol.Authorize(r.Context(), "UntagResource", fields); err != nil {
			writeControlError(w, err)
			return
		}
		for _, k := range rq.q["tagKeys"] {
			delete(tags, k)
		}
	default:
		writeControlError(w, s3Errorf(405, "MethodNotAllowed", "The specified method is not allowed against this resource."))
		return
	}
	if err := s.setBucketTags(rq, tags); err != nil {
		writeControlError(w, err)
		return
	}
	w.WriteHeader(204)
}

// bucketTags reads the tags stored as the bucket's tagging setting.
func (s *Service) bucketTags(rq *req) (map[string]string, error) {
	data, ok, err := s.st.config(rq.ctx, s.st.db, rq.bucket, "tagging")
	tags := map[string]string{}
	if err != nil || !ok {
		return tags, err
	}
	var t tagging
	if err := xml.Unmarshal(data, &t); err != nil {
		return nil, err
	}
	for _, x := range t.TagSet {
		tags[x.Key] = x.Value
	}
	return tags, nil
}

func (s *Service) setBucketTags(rq *req, tags map[string]string) error {
	if len(tags) == 0 {
		return s.st.deleteConfig(rq.ctx, s.st.db, rq.bucket, "tagging")
	}
	t := tagging{TagSet: sortedTags(tags)}
	t.XMLName.Space = XMLNS
	data, err := xml.Marshal(t)
	if err != nil {
		return err
	}
	return s.st.setConfig(rq.ctx, s.st.db, rq.bucket, "tagging", data)
}

// writeControlError writes an S3 Control error, which nests the error in an
// ErrorResponse, unlike S3's.
func writeControlError(w http.ResponseWriter, err error) {
	e, ok := err.(*s3Error)
	if !ok {
		api := protocol.AsError(err)
		e = s3Errorf(api.Status, api.Code, "%s", api.Message)
	}
	var b bytes.Buffer
	b.WriteString(xml.Header + "<ErrorResponse><Error><Code>")
	xml.EscapeText(&b, []byte(e.code))
	b.WriteString("</Code><Message>")
	xml.EscapeText(&b, []byte(e.message))
	b.WriteString("</Message></Error></ErrorResponse>")
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(e.status)
	w.Write(b.Bytes())
}
