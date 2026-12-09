package s3

import (
	"context"
	"database/sql"
	"encoding/xml"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

const metricConfigPrefix = "metrics/"

type metricFilter struct {
	Prefix         string
	Tag            *tag
	AccessPointArn string
	And            *struct {
		Prefix         string
		Tags           []tag `xml:"Tag"`
		AccessPointArn string
	}
}

type metricsConfig struct {
	XMLName xml.Name `xml:"MetricsConfiguration"`
	ID      string   `xml:"Id"`
	Filter  *metricFilter
}

func (s *Service) metricsConfiguration(w http.ResponseWriter, rq *req) error {
	b, err := s.ownedBucket(rq)
	if err != nil {
		return err
	}
	if b.Account != rq.caller.Account {
		return s3Errorf(403, "AccessDenied", "Access Denied")
	}
	id := rq.q.Get("id")
	if rq.r.Method == http.MethodGet && id == "" {
		token := rq.q.Get("continuation-token")
		configs, err := s.metricConfigs(rq.ctx, rq.bucket, token, 101)
		if err != nil {
			return err
		}
		out := struct {
			XMLName               xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ ListMetricsConfigurationsResult"`
			ContinuationToken     string   `xml:",omitempty"`
			NextContinuationToken string   `xml:",omitempty"`
			IsTruncated           bool
			Configs               []metricsConfig `xml:"MetricsConfiguration"`
		}{ContinuationToken: token, Configs: configs}
		if len(configs) > 100 {
			out.IsTruncated = true
			out.NextContinuationToken = configs[99].ID
			out.Configs = configs[:100]
		}
		writeXML(w, 200, out)
		return nil
	}
	if len(id) < 1 || len(id) > 64 {
		return invalidArgument("Invalid metrics configuration ID.")
	}
	kind := metricConfigPrefix + id
	switch rq.r.Method {
	case http.MethodGet:
		body, found, err := s.st.config(rq.ctx, s.st.db, rq.bucket, kind)
		if err != nil {
			return err
		}
		if !found {
			return s3Errorf(404, "NoSuchConfiguration", "The specified configuration does not exist.")
		}
		writeRaw(w, body)
	case http.MethodPut:
		body, err := io.ReadAll(io.LimitReader(bodyReader(rq.r), 1<<20))
		var cfg metricsConfig
		if err != nil || xml.Unmarshal(body, &cfg) != nil {
			return malformedXML()
		}
		if cfg.ID != id {
			return invalidArgument("The configuration ID must match the id in the request URI.")
		}
		if err := s.st.setConfig(rq.ctx, s.st.db, rq.bucket, kind, body); err != nil {
			return err
		}
		w.WriteHeader(200)
	case http.MethodDelete:
		if err := s.st.deleteConfig(rq.ctx, s.st.db, rq.bucket, kind); err != nil {
			return err
		}
		w.WriteHeader(204)
	}
	return nil
}

func (s *Service) metricConfigs(ctx context.Context, bucket, after string, limit int) ([]metricsConfig, error) {
	return queryRows(ctx, s.st.db, `SELECT body FROM s3_configs WHERE bucket=? AND kind>? AND kind LIKE 'metrics/%' ORDER BY kind LIMIT ?`,
		func(rows *sql.Rows) (metricsConfig, error) {
			var cfg metricsConfig
			var raw []byte
			if err := rows.Scan(&raw); err != nil {
				return cfg, err
			}
			err := xml.Unmarshal(raw, &cfg)
			return cfg, err
		}, bucket, metricConfigPrefix+after, limit)
}

func (s *Service) registerMetricConfigs(t *protocol.Table) {
	for _, method := range []struct{ verb, name string }{
		{http.MethodGet, "GetBucketMetricsConfiguration"}, {http.MethodGet, "ListBucketMetricsConfigurations"},
		{http.MethodPut, "PutBucketMetricsConfiguration"}, {http.MethodDelete, "DeleteBucketMetricsConfiguration"},
	} {
		protocol.Register(t, method.name, func(ctx context.Context, in *struct{ Bucket, Id, Body, ContinuationToken string }) (*bucketConfigOutput, error) {
			q := url.Values{"metrics": {""}, "id": {in.Id}, "continuation-token": {in.ContinuationToken}}
			w := s.call(ctx, method.verb, in.Bucket, "", q, nil, []byte(in.Body))
			if err := asError(w); err != nil {
				return nil, err
			}
			return &bucketConfigOutput{Body: w.Body.String()}, nil
		})
	}
}

func (s *Service) requestMetrics(rq *req, w http.ResponseWriter, op string, start time.Time, requestErr error) {
	if s.metricSink == nil || rq.bucket == "" || strings.Contains(op, "MetricsConfiguration") {
		return
	}
	ctx := context.WithoutCancel(rq.ctx)
	configs, err := s.metricConfigs(ctx, rq.bucket, "", -1)
	if err != nil || len(configs) == 0 {
		return
	}
	b, err := s.st.bucket(ctx, s.st.db, rq.bucket)
	if err != nil {
		return
	}
	status := 0
	if requestErr != nil {
		status = protocol.AsError(requestErr).Status
		if e, ok := requestErr.(*s3Error); ok {
			status = e.status
		}
	}
	var out []awslocal.Metric
	for _, cfg := range configs {
		if !s.metricFilterMatches(ctx, cfg.Filter, rq) {
			continue
		}
		dims := map[string]string{"BucketName": b.Name, "FilterId": cfg.ID}
		add := func(name, unit string, v float64) {
			out = append(out, awslocal.Metric{Namespace: "AWS/S3", Name: name, Unit: unit, Dimensions: dims, Timestamp: start, Value: v})
		}
		add("AllRequests", "Count", 1)
		if op == "ListObjects" || op == "ListObjectsV2" || op == "ListObjectVersions" {
			add("ListRequests", "Count", 1)
		} else {
			method := rq.r.Method
			add(method[:1]+strings.ToLower(method[1:])+"Requests", "Count", 1)
		}
		clientError, serverError := 0.0, 0.0
		if status >= 500 {
			serverError = 1
		} else if status >= 400 {
			clientError = 1
		}
		add("4xxErrors", "Count", clientError)
		add("5xxErrors", "Count", serverError)
		add("TotalRequestLatency", "Milliseconds", max(0, float64(s.now().Sub(start))/float64(time.Millisecond)))
		if status == 0 && rq.r.Method == http.MethodGet {
			if length, err := strconv.ParseInt(w.Header().Get("Content-Length"), 10, 64); err == nil {
				add("BytesDownloaded", "Bytes", float64(length))
			}
		}
		if status == 0 && (op == "PutObject" || op == "UploadPart") {
			if rq.r.ContentLength >= 0 {
				add("BytesUploaded", "Bytes", float64(rq.r.ContentLength))
			}
		}
	}
	if len(out) > 0 {
		_ = s.metricSink.EmitMetrics(ctx, b.Account, b.Region, out...)
	}
}

func (s *Service) metricFilterMatches(ctx context.Context, f *metricFilter, rq *req) bool {
	if f == nil {
		return true
	}
	prefix, accessPoint := f.Prefix, f.AccessPointArn
	var tags []tag
	if f.Tag != nil {
		tags = append(tags, *f.Tag)
	}
	if f.And != nil {
		prefix, accessPoint, tags = f.And.Prefix, f.And.AccessPointArn, f.And.Tags
	}
	if !strings.HasPrefix(rq.key, prefix) || accessPoint != "" && (rq.accessPoint == nil || rq.accessPoint.arn() != accessPoint) {
		return false
	}
	if len(tags) > 0 {
		o, err := s.st.getObject(ctx, s.st.db, rq.bucket, rq.key, rq.q.Get("versionId"))
		if err != nil {
			return false
		}
		for _, tag := range tags {
			v, ok := o.Tags[tag.Key]
			if !ok || v != tag.Value {
				return false
			}
		}
	}
	return true
}
