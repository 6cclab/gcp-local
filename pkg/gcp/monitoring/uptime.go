package monitoring

import (
	"bytes"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"cloud.google.com/go/monitoring/apiv3/v2/monitoringpb"
	"google.golang.org/genproto/googleapis/api/distribution"
	"google.golang.org/genproto/googleapis/api/metric"
	"google.golang.org/genproto/googleapis/api/monitoredres"
	ltype "google.golang.org/genproto/googleapis/logging/type"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Uptime checks run from gcp-local itself, on their period, against the
// host and port they name. Each run records Cloud Monitoring's two uptime
// metrics, so alert policies on them work.
const (
	checkPassedType    = "monitoring.googleapis.com/uptime_check/check_passed"
	requestLatencyType = "monitoring.googleapis.com/uptime_check/request_latency"
	checkerLocation    = "gcp-local"
)

func (s *Service) runUptimeChecks(project string, now time.Time) {
	s.mu.Lock()
	checks, err := listLocked(s, project, kindUptime, "projects/"+project+"/uptimeCheckConfigs/", func() *monitoringpb.UptimeCheckConfig { return &monitoringpb.UptimeCheckConfig{} })
	s.mu.Unlock()
	if err != nil {
		return
	}
	var wg sync.WaitGroup
	for _, c := range checks {
		if last, ok := s.lastRun[c.Name]; ok && now.Sub(last) < c.Period.AsDuration() {
			continue
		}
		s.lastRun[c.Name] = now
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.runUptime(project, c, now)
		}()
	}
	wg.Wait()
}

func (s *Service) runUptime(project string, c *monitoringpb.UptimeCheckConfig, now time.Time) {
	port := max(c.GetHttpCheck().GetPort(), c.GetTcpCheck().GetPort())
	for _, resource := range s.uptimeResources(project, c) {
		addresses := s.uptimeAddresses(project, resource, port)
		if len(addresses) == 0 {
			s.warnOnce(project, c.Name+seriesKey(nil, resource), fmt.Sprintf("Uptime check %q has no local address for %s.", c.DisplayName, resource.Type))
		}
		for _, address := range addresses {
			config, host := uptimeTarget(c, address)
			if config == nil {
				s.warnOnce(project, c.Name, fmt.Sprintf("Uptime check %q checks %s, which isn't on this machine.", c.DisplayName, address))
				continue
			}
			s.recordUptime(project, config, resource, host, address, len(addresses) > 1, now)
		}
	}
}

func (s *Service) recordUptime(project string, c *monitoringpb.UptimeCheckConfig, res *monitoredres.MonitoredResource, host, address string, multiple bool, now time.Time) {
	passed, latency, responded := probe(c, host)
	id := path.Base(c.Name)
	labels := map[string]string{"project_id": project}
	for k, v := range res.Labels {
		labels[k] = v
	}
	if multiple {
		labels["endpoint"] = address
	}
	resource := &monitoredres.MonitoredResource{Type: res.Type, Labels: labels}
	met := func(t string) *metric.Metric {
		return &metric.Metric{Type: t, Labels: map[string]string{"check_id": id, "checker_location": checkerLocation}}
	}
	iv := &monitoringpb.TimeInterval{EndTime: timestamppb.New(now)}
	series := []*monitoringpb.TimeSeries{{
		Metric: met(checkPassedType), Resource: resource, MetricKind: metric.MetricDescriptor_GAUGE, ValueType: metric.MetricDescriptor_BOOL,
		Points: []*monitoringpb.Point{{Interval: iv, Value: &monitoringpb.TypedValue{Value: &monitoringpb.TypedValue_BoolValue{BoolValue: passed}}}},
	}}
	if responded {
		ms := float64(latency) / float64(time.Millisecond)
		buckets := &distribution.Distribution_BucketOptions{Options: &distribution.Distribution_BucketOptions_ExponentialBuckets{
			ExponentialBuckets: &distribution.Distribution_BucketOptions_Exponential{NumFiniteBuckets: 64, GrowthFactor: 1.4, Scale: 1}}}
		series = append(series, &monitoringpb.TimeSeries{
			Metric: met(requestLatencyType), Resource: resource, MetricKind: metric.MetricDescriptor_GAUGE, ValueType: metric.MetricDescriptor_DISTRIBUTION,
			Points: []*monitoringpb.Point{{Interval: iv, Value: &monitoringpb.TypedValue{Value: &monitoringpb.TypedValue_DistributionValue{DistributionValue: newDistribution([]float64{ms}, buckets)}}}},
		})
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return
	}
	for _, ts := range series {
		if err := s.writeLocked(project, db, seriesKey(ts.Metric, ts.Resource), ts); err != nil {
			s.logEvent(project, ltype.LogSeverity_ERROR, "uptime_failed", nil, fmt.Sprintf("Uptime check %q: its result wasn't recorded. %s", c.DisplayName, status0(err)))
		}
	}
}

// probe runs a check once: whether it passed, how long the request took,
// and whether the host answered at all.
func probe(c *monitoringpb.UptimeCheckConfig, host string) (passed bool, latency time.Duration, responded bool) {
	timeout := c.Timeout.AsDuration()
	begin := time.Now()
	if tcp := c.GetTcpCheck(); tcp != nil {
		conn, err := net.DialTimeout("tcp", uptimeDialAddress(net.JoinHostPort(host, strconv.Itoa(int(tcp.Port)))), timeout)
		if err != nil {
			return false, 0, false
		}
		conn.Close()
		return true, time.Since(begin), true
	}
	h := c.GetHttpCheck()
	scheme := "http"
	if h.UseSsl {
		scheme = "https"
	}
	u, err := url.Parse(scheme + "://" + net.JoinHostPort(host, strconv.Itoa(int(h.Port))) + h.Path)
	if err != nil {
		return false, 0, false
	}
	method := http.MethodGet
	if h.RequestMethod == monitoringpb.UptimeCheckConfig_HttpCheck_POST {
		method = http.MethodPost
	}
	req, err := http.NewRequest(method, u.String(), bytes.NewReader(h.Body))
	if err != nil {
		return false, 0, false
	}
	for k, v := range h.Headers {
		req.Header.Set(k, v)
	}
	if h.ContentType == monitoringpb.UptimeCheckConfig_HttpCheck_URL_ENCODED {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	} else if h.CustomContentType != "" {
		req.Header.Set("Content-Type", h.CustomContentType)
	}
	if a := h.AuthInfo; a != nil {
		req.SetBasicAuth(a.Username, a.Password)
	}
	dialer := &net.Dialer{Timeout: timeout}
	transport := &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: !h.ValidateSsl},
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			return dialer.DialContext(ctx, network, uptimeDialAddress(address))
		},
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{Timeout: timeout, Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return http.ErrUseLastResponse
			}
			if c, _ := uptimeTarget(c, req.URL.String()); c == nil {
				return http.ErrUseLastResponse
			}
			return nil
		}}
	res, err := client.Do(req)
	if err != nil {
		return false, 0, false
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(res.Body, 4<<20))
	latency = time.Since(begin)
	return statusAccepted(h, res.StatusCode) && contentMatches(c.ContentMatchers, string(body)), latency, true
}

// statusAccepted applies accepted_response_status_codes: any 2xx without
// them.
func statusAccepted(h *monitoringpb.UptimeCheckConfig_HttpCheck, code int) bool {
	if len(h.AcceptedResponseStatusCodes) == 0 {
		return code/100 == 2
	}
	for _, a := range h.AcceptedResponseStatusCodes {
		if v := a.GetStatusValue(); v != 0 && int(v) == code {
			return true
		}
		switch cl := a.GetStatusClass(); cl {
		case monitoringpb.UptimeCheckConfig_HttpCheck_ResponseStatusCode_STATUS_CLASS_ANY:
			return true
		case monitoringpb.UptimeCheckConfig_HttpCheck_ResponseStatusCode_STATUS_CLASS_UNSPECIFIED:
		default:
			if int(cl) == code/100*100 {
				return true
			}
		}
	}
	return false
}

// contentMatches applies content matchers to a response body: all must
// hold. A matcher gcp-local can't evaluate (JSON path) fails the check.
func contentMatches(ms []*monitoringpb.UptimeCheckConfig_ContentMatcher, body string) bool {
	for _, m := range ms {
		switch m.Matcher {
		case monitoringpb.UptimeCheckConfig_ContentMatcher_CONTAINS_STRING, monitoringpb.UptimeCheckConfig_ContentMatcher_CONTENT_MATCHER_OPTION_UNSPECIFIED:
			if !strings.Contains(body, m.Content) {
				return false
			}
		case monitoringpb.UptimeCheckConfig_ContentMatcher_NOT_CONTAINS_STRING:
			if strings.Contains(body, m.Content) {
				return false
			}
		case monitoringpb.UptimeCheckConfig_ContentMatcher_MATCHES_REGEX, monitoringpb.UptimeCheckConfig_ContentMatcher_NOT_MATCHES_REGEX:
			re, err := regexp.Compile(m.Content)
			if err != nil || re.MatchString(body) != (m.Matcher == monitoringpb.UptimeCheckConfig_ContentMatcher_MATCHES_REGEX) {
				return false
			}
		default:
			return false
		}
	}
	return true
}
