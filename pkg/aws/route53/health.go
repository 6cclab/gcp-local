package route53

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
	"github.com/google/uuid"
)

type healthState struct {
	Check       HealthCheck
	Original    HealthCheckConfig
	Checked     time.Time
	Failed      bool
	Consecutive int
	Report      string
}

func findHealth(st *accountState, id string) (*healthState, error) {
	if h := st.Health[shortID(id)]; h != nil {
		return h, nil
	}
	return nil, protocol.NotFound("NoSuchHealthCheck", "The health check with ID %s does not exist.", shortID(id))
}

func (s *Service) createHealthCheck(st *accountState, in *CreateHealthCheckRequest) (*CreateHealthCheckResponse, error) {
	c := in.HealthCheckConfig
	if in.CallerReference == "" || c.Type == "" {
		return nil, protocol.Errorf(400, "InvalidInput", "CallerReference and HealthCheckConfig.Type are required.")
	}
	if c.RequestInterval == 0 {
		c.RequestInterval = 30
	}
	if c.FailureThreshold == 0 {
		c.FailureThreshold = 3
	}
	if c.Type != "CALCULATED" {
		if c.Port == 0 {
			switch c.Type {
			case "HTTP", "HTTP_STR_MATCH":
				c.Port = 80
			case "HTTPS", "HTTPS_STR_MATCH":
				c.Port = 443
			}
		}
		if c.ResourcePath == "" && strings.HasPrefix(c.Type, "HTTP") {
			c.ResourcePath = "/"
		}
	}
	for _, h := range st.Health {
		if h.Check.CallerReference == in.CallerReference && reflect.DeepEqual(h.Original, c) {
			return &CreateHealthCheckResponse{HealthCheck: h.Check, Location: PathPrefix + "healthcheck/" + h.Check.Id}, nil
		}
	}
	if st.HealthRefs[in.CallerReference] {
		return nil, protocol.Conflict("HealthCheckAlreadyExists", "A health check already exists with the specified caller reference.")
	}

	h := HealthCheck{Id: uuid.NewString(), CallerReference: in.CallerReference, HealthCheckConfig: c, HealthCheckVersion: 1}
	if err := validateHealth(h.Id, c); err != nil {
		return nil, err
	}
	st.Health[h.Id] = &healthState{Check: h, Original: c}
	st.HealthRefs[in.CallerReference] = true
	return &CreateHealthCheckResponse{HealthCheck: h, Location: PathPrefix + "healthcheck/" + h.Id}, nil
}

func validateHealth(id string, c HealthCheckConfig) error {
	if c.RequestInterval < 0 || c.FailureThreshold < 1 || c.FailureThreshold > 10 || c.Port < 0 || c.Port > 65535 {
		return protocol.Errorf(400, "InvalidInput", "The health check interval, failure threshold, or port is invalid.")
	}
	switch c.Type {
	case "HTTP", "HTTPS", "TCP", "HTTP_STR_MATCH", "HTTPS_STR_MATCH":
		if c.Port == 0 || (c.IPAddress == "" && c.FullyQualifiedDomainName == "") {
			return protocol.Errorf(400, "InvalidInput", "Specify an endpoint and port for the health check.")
		}
		if c.IPAddress != "" {
			if _, err := netip.ParseAddr(c.IPAddress); err != nil {
				return protocol.Errorf(400, "InvalidInput", "The health check IPAddress is invalid.")
			}
		}
	case "CALCULATED":
		if c.HealthThreshold == nil || *c.HealthThreshold < 0 || slices.Contains(c.ChildHealthChecks, id) {
			return protocol.Errorf(400, "InvalidInput", "The calculated health check threshold or child checks are invalid.")
		}
	}
	return nil
}

func (s *Service) getHealthCheck(st *accountState, in *GetHealthCheckRequest) (*GetHealthCheckResponse, error) {
	h, err := findHealth(st, in.HealthCheckId)
	if err != nil {
		return nil, err
	}
	return &GetHealthCheckResponse{HealthCheck: h.Check}, nil
}

func (s *Service) listHealthChecks(st *accountState, in *ListHealthChecksRequest) (*ListHealthChecksResponse, error) {
	var checks []HealthCheck
	for _, id := range slices.Sorted(maps.Keys(st.Health)) {
		checks = append(checks, st.Health[id].Check)
	}
	n := limit(in.MaxItems, 100)
	checks, next := page(checks, in.Marker, n, func(h HealthCheck) string { return h.Id })
	return &ListHealthChecksResponse{HealthChecks: checks, MaxItems: n, Marker: in.Marker, NextMarker: next, IsTruncated: next != ""}, nil
}

func (s *Service) getHealthCheckCount(st *accountState, _ *GetHealthCheckCountRequest) (*GetHealthCheckCountResponse, error) {
	return &GetHealthCheckCountResponse{HealthCheckCount: int64(len(st.Health))}, nil
}

func (s *Service) deleteHealthCheck(st *accountState, in *DeleteHealthCheckRequest) (*DeleteHealthCheckResponse, error) {
	h, err := findHealth(st, in.HealthCheckId)
	if err != nil {
		return nil, err
	}
	delete(st.Health, h.Check.Id)
	delete(st.Tags, "healthcheck/"+h.Check.Id)
	return &DeleteHealthCheckResponse{}, nil
}

func (s *Service) updateHealthCheck(st *accountState, in *UpdateHealthCheckRequest) (*UpdateHealthCheckResponse, error) {
	h, err := findHealth(st, in.HealthCheckId)
	if err != nil {
		return nil, err
	}
	if in.HealthCheckVersion != nil && *in.HealthCheckVersion != h.Check.HealthCheckVersion {
		return nil, protocol.Conflict("HealthCheckVersionMismatch", "The health check version does not match the current version.")
	}
	c := &h.Check.HealthCheckConfig
	update(&c.IPAddress, in.IPAddress)
	update(&c.Port, in.Port)
	update(&c.ResourcePath, in.ResourcePath)
	update(&c.FullyQualifiedDomainName, in.FullyQualifiedDomainName)
	update(&c.SearchString, in.SearchString)
	update(&c.FailureThreshold, in.FailureThreshold)
	update(&c.Inverted, in.Inverted)
	update(&c.Disabled, in.Disabled)
	update(&c.EnableSNI, in.EnableSNI)
	if in.HealthThreshold != nil {
		c.HealthThreshold = in.HealthThreshold
	}
	if in.ChildHealthChecks != nil {
		c.ChildHealthChecks = in.ChildHealthChecks
	}
	if in.Regions != nil {
		c.Regions = in.Regions
	}
	if in.AlarmIdentifier != nil {
		c.AlarmIdentifier = in.AlarmIdentifier
	}
	if in.InsufficientDataHealthStatus != "" {
		c.InsufficientDataHealthStatus = in.InsufficientDataHealthStatus
	}
	for _, element := range in.ResetElements {
		switch element {
		case "IPAddress":
			c.IPAddress = ""
		case "FullyQualifiedDomainName":
			c.FullyQualifiedDomainName = ""
		case "Regions":
			c.Regions = nil
		case "ChildHealthChecks":
			c.ChildHealthChecks = nil
		case "ResourcePath":
			c.ResourcePath = "/"
		}
	}
	if err := validateHealth(h.Check.Id, *c); err != nil {
		return nil, err
	}
	h.Check.HealthCheckVersion++
	h.Checked = time.Time{}
	h.Consecutive = 0
	return &UpdateHealthCheckResponse{HealthCheck: h.Check}, nil
}

func update[T any](dst *T, src *T) {
	if src != nil {
		*dst = *src
	}
}

func healthy(st *accountState, id string, active map[string]bool) bool {
	h := st.Health[id]
	if h == nil || active[id] {
		return false
	}
	c := h.Check.HealthCheckConfig
	if c.Disabled {
		return true
	}
	ok := !h.Failed
	if c.Type == "CALCULATED" {
		if active == nil {
			active = map[string]bool{}
		}
		active[id] = true
		defer delete(active, id)
		count := 0
		for _, child := range c.ChildHealthChecks {
			if healthy(st, shortID(child), active) {
				count++
			}
		}
		ok = c.HealthThreshold != nil && count >= *c.HealthThreshold
	}
	return ok != c.Inverted
}

func (s *Service) observations(st *accountState, id string, failures bool) ([]HealthCheckObservation, error) {
	h, err := findHealth(st, id)
	if err != nil {
		return nil, err
	}
	ok := healthy(st, h.Check.Id, nil)
	if failures && ok {
		return nil, nil
	}
	report := "Success: Health check is healthy"
	if !ok {
		report = h.Report
		if report == "" {
			report = "Failure: Health check is unhealthy"
		}
	}
	checked := h.Checked
	if checked.IsZero() {
		checked = s.now().UTC()
	}
	return []HealthCheckObservation{{Region: "us-east-1", IPAddress: h.Check.HealthCheckConfig.IPAddress, StatusReport: &StatusReport{Status: report, CheckedTime: checked}}}, nil
}

func (s *Service) getHealthCheckStatus(st *accountState, in *GetHealthCheckStatusRequest) (*GetHealthCheckStatusResponse, error) {
	items, err := s.observations(st, in.HealthCheckId, false)
	return &GetHealthCheckStatusResponse{HealthCheckObservations: items}, err
}

func (s *Service) getHealthCheckLastFailureReason(st *accountState, in *GetHealthCheckLastFailureReasonRequest) (*GetHealthCheckLastFailureReasonResponse, error) {
	items, err := s.observations(st, in.HealthCheckId, true)
	return &GetHealthCheckLastFailureReasonResponse{HealthCheckObservations: items}, err
}

type healthJob struct {
	check   HealthCheck
	failure error
}

func (s *Service) Tick(ctx context.Context) {
	now := s.now().UTC()
	accounts, _ := awslocal.ListAccounts(s.stateDir)
	for _, account := range accounts {
		jobs := s.dueHealth(account, now)
		for i := range jobs {
			c := jobs[i].check.HealthCheckConfig
			if !c.Disabled && c.Type != "CALCULATED" {
				jobs[i].failure = probe(ctx, c)
			}
		}
		if ctx.Err() != nil {
			return
		}
		if len(jobs) == 0 {
			continue
		}
		metrics := s.finishHealth(ctx, account, now, jobs)
		if len(metrics) > 0 && s.metricSink != nil {
			_ = s.metricSink.EmitMetrics(ctx, account, "us-east-1", metrics...)
		}
	}
}

func (s *Service) dueHealth(account string, now time.Time) []healthJob {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.dbs.For(account)
	if err != nil {
		return nil
	}
	st, err := readState(db)
	if err != nil {
		return nil
	}
	var jobs []healthJob
	for _, key := range slices.Sorted(maps.Keys(st.Health)) {
		h := st.Health[key]
		c := h.Check.HealthCheckConfig
		switch c.Type {
		case "HTTP", "HTTPS", "TCP", "HTTP_STR_MATCH", "HTTPS_STR_MATCH", "CALCULATED":
		default:
			continue
		}
		if h.Checked.IsZero() || !now.Before(h.Checked.Add(time.Duration(c.RequestInterval)*time.Second)) {
			jobs = append(jobs, healthJob{check: h.Check})
		}
	}
	return jobs
}

func (s *Service) finishHealth(ctx context.Context, account string, now time.Time, jobs []healthJob) []awslocal.Metric {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.dbs.For(account)
	if err != nil {
		return nil
	}
	var metrics []awslocal.Metric
	err = mutateState(ctx, db, func(st *accountState) error {
		var checked []string
		for _, job := range jobs {
			key := job.check.Id
			h := st.Health[key]
			if h == nil || h.Check.HealthCheckVersion != job.check.HealthCheckVersion || !now.After(h.Checked) {
				continue
			}
			h.Checked = now
			if job.failure != nil {
				h.Report = "Failure: " + job.failure.Error()
				h.Consecutive = min(0, h.Consecutive) - 1
				if -h.Consecutive >= h.Check.HealthCheckConfig.FailureThreshold {
					h.Failed = true
				}
			} else {
				h.Consecutive = max(0, h.Consecutive) + 1
				if h.Consecutive >= h.Check.HealthCheckConfig.FailureThreshold {
					h.Failed = false
					h.Report = ""
				}
			}
			checked = append(checked, key)
		}
		metrics = make([]awslocal.Metric, 0, len(checked))
		for _, key := range checked {
			value := 0.0
			if healthy(st, key, nil) {
				value = 1
			}
			metrics = append(metrics, awslocal.Metric{
				Namespace: "AWS/Route53", Name: "HealthCheckStatus", Unit: "None",
				Dimensions: map[string]string{"HealthCheckId": key}, Timestamp: now, Value: value,
			})
		}
		return nil
	})
	if err != nil {
		return nil
	}
	return metrics
}

func allowedProbeIP(ip netip.Addr) bool {
	ip = ip.Unmap()
	return ip.IsLoopback() || ip.IsPrivate()
}

// probe resolves a hostname once, pins the connection to an allowed address,
// and disables proxies and redirects so it cannot reach a public endpoint.
func probe(ctx context.Context, c HealthCheckConfig) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	switch c.Type {
	case "HTTP", "HTTPS", "TCP", "HTTP_STR_MATCH", "HTTPS_STR_MATCH":
	default:
		return fmt.Errorf("health check type %s is stored only", c.Type)
	}
	host := c.FullyQualifiedDomainName
	if host == "" {
		host = c.IPAddress
	}
	var ips []netip.Addr
	if ip, err := netip.ParseAddr(c.IPAddress); err == nil {
		ips = []netip.Addr{ip}
	} else {
		answers, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		if err != nil {
			return err
		}
		ips = answers
	}
	dial := func(ctx context.Context, network, _ string) (net.Conn, error) {
		var last error = fmt.Errorf("no local or private address for %s", host)
		for _, ip := range ips {
			if !allowedProbeIP(ip) {
				continue
			}
			conn, err := (&net.Dialer{}).DialContext(ctx, network, net.JoinHostPort(ip.String(), strconv.Itoa(c.Port)))
			if err == nil {
				return conn, nil
			}
			last = err
		}
		return nil, last
	}
	if c.Type == "TCP" {
		conn, err := dial(ctx, "tcp", "")
		if err == nil {
			conn.Close()
		}
		return err
	}
	scheme := "http"
	if strings.HasPrefix(c.Type, "HTTPS") {
		scheme = "https"
	}
	transport := &http.Transport{DialContext: dial, DisableKeepAlives: true}
	if scheme == "https" {
		transport.DialTLSContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			conn, err := dial(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			// Route 53 evaluates HTTPS status even for self-signed certificates.
			config := &tls.Config{InsecureSkipVerify: true}
			if c.EnableSNI {
				config.ServerName = strings.TrimSuffix(host, ".")
			}
			client := tls.Client(conn, config)
			if err := client.HandshakeContext(ctx); err != nil {
				conn.Close()
				return nil, err
			}
			return client, nil
		}
	}
	client := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, scheme+"://"+net.JoinHostPort(host, strconv.Itoa(c.Port))+"/"+strings.TrimPrefix(c.ResourcePath, "/"), nil)
	if err != nil {
		return err
	}
	res, err := client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 400 {
		return fmt.Errorf("HTTP status %d", res.StatusCode)
	}
	if strings.HasSuffix(c.Type, "_STR_MATCH") {
		body, err := io.ReadAll(io.LimitReader(res.Body, 5120))
		if err != nil {
			return err
		}
		if !strings.Contains(string(body), c.SearchString) {
			return fmt.Errorf("search string was not found")
		}
	}
	return nil
}
