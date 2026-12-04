package tasks

// The dispatcher: one loop that sends due tasks while each queue's rate and
// concurrency allow, and an attempt goroutine per request in flight.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"cloud.google.com/go/cloudtasks/apiv2/cloudtaskspb"
	"google.golang.org/genproto/googleapis/rpc/code"
	statuspb "google.golang.org/genproto/googleapis/rpc/status"
)

func (s *Service) dispatchLoop() {
	defer s.wg.Done()
	for {
		s.mu.Lock()
		if s.ctx.Err() != nil {
			s.mu.Unlock()
			return
		}
		now := s.now()
		next := s.dispatchDueLocked(now)
		changed := s.changed
		s.mu.Unlock()

		var ready <-chan time.Time
		var timer *time.Timer
		if !next.IsZero() {
			timer = time.NewTimer(max(next.Sub(now), time.Millisecond))
			ready = timer.C
		}
		select {
		case <-changed:
		case <-ready:
		case <-s.ctx.Done():
		}
		if timer != nil {
			timer.Stop()
		}
	}
}

// dispatchDueLocked starts every attempt that's due and allowed, and returns
// when the dispatcher should look again (zero: only on a change).
func (s *Service) dispatchDueLocked(now time.Time) time.Time {
	var next time.Time
	later := func(t time.Time) {
		if next.IsZero() || t.Before(next) {
			next = t
		}
	}
	for _, qs := range s.queues {
		var due []*taskState
		for _, ts := range qs.tasks {
			if ts.running {
				continue
			}
			if at := ts.t.GetScheduleTime().AsTime(); at.After(now) && !ts.force {
				later(at)
				continue
			}
			due = append(due, ts)
		}
		// Forced tasks first, then the earliest.
		sort.Slice(due, func(i, j int) bool {
			if due[i].force != due[j].force {
				return due[i].force
			}
			return due[i].t.GetScheduleTime().AsTime().Before(due[j].t.GetScheduleTime().AsTime())
		})
		rl := qs.q.GetRateLimits()
		for _, ts := range due {
			if !ts.force {
				if qs.q.State != cloudtaskspb.Queue_RUNNING || qs.inflight >= int(rl.GetMaxConcurrentDispatches()) {
					continue
				}
				ok, wait := qs.bucket.take(now, rl.GetMaxDispatchesPerSecond(), rl.GetMaxBurstSize())
				if !ok {
					later(now.Add(wait))
					continue
				}
			}
			ts.running, ts.force = true, false
			qs.inflight++
			req := s.buildRequest(qs, ts, now)
			s.wg.Add(1)
			go s.attempt(qs, ts, req, now)
		}
	}
	return next
}

// attemptRequest is what one attempt sends.
type attemptRequest struct {
	method, url string
	header      http.Header
	body        []byte
	deadline    time.Duration
}

// buildRequest applies the queue's HTTP target overrides and Cloud Tasks'
// headers to a task's request. Callers hold s.mu.
func (s *Service) buildRequest(qs *queueState, ts *taskState, now time.Time) attemptRequest {
	t := ts.t
	hr := t.GetHttpRequest()
	target := qs.q.GetHttpTarget()
	req := attemptRequest{method: hr.GetHttpMethod().String(), url: hr.GetUrl(), header: http.Header{}, body: hr.GetBody(),
		deadline: t.GetDispatchDeadline().AsDuration()}
	if target != nil {
		if target.HttpMethod != cloudtaskspb.HttpMethod_HTTP_METHOD_UNSPECIFIED {
			req.method = target.HttpMethod.String()
		}
		req.url = overrideURL(req.url, target.GetUriOverride())
	}
	for k, v := range hr.GetHeaders() {
		req.header.Set(k, v)
	}
	for _, ho := range target.GetHeaderOverrides() {
		req.header.Set(ho.GetHeader().GetKey(), ho.GetHeader().GetValue())
	}
	if len(req.body) > 0 && req.header.Get("Content-Type") == "" {
		req.header.Set("Content-Type", "application/octet-stream")
	}
	oidc, oauth := hr.GetOidcToken(), hr.GetOauthToken()
	if oidc == nil && oauth == nil && target != nil {
		oidc, oauth = target.GetOidcToken(), target.GetOauthToken()
	}
	switch {
	case oidc != nil:
		aud := oidc.GetAudience()
		if aud == "" {
			aud = req.url
		}
		req.header.Set("Authorization", "Bearer "+idToken(oidc.GetServiceAccountEmail(), aud, now))
	case oauth != nil:
		req.header.Set("Authorization", "Bearer local-stack-oauth-token")
	}
	_, id, _ := parseTaskName(t.Name)
	retries := t.GetDispatchCount()
	for k, v := range queueHeaders(qs.name, id, t, retries, ts.previous) {
		req.header.Set(k, v)
	}
	return req
}

// overrideURL applies a queue's URI override to a task's URL.
func overrideURL(raw string, o *cloudtaskspb.UriOverride) string {
	if o == nil {
		return raw
	}
	if o.GetUriOverrideEnforceMode() == cloudtaskspb.UriOverride_IF_NOT_EXISTS && raw != "" {
		return raw
	}
	u, err := url.Parse(raw)
	if err != nil || raw == "" {
		u = &url.URL{Scheme: "https"}
	}
	switch o.GetScheme() {
	case cloudtaskspb.UriOverride_HTTP:
		u.Scheme = "http"
	case cloudtaskspb.UriOverride_HTTPS:
		u.Scheme = "https"
	}
	host := u.Hostname()
	if o.Host != nil {
		host = o.GetHost()
	}
	port := u.Port()
	if o.Port != nil {
		port = strconv.FormatInt(o.GetPort(), 10)
	}
	u.Host = host
	if port != "" {
		u.Host += ":" + port
	}
	if p := o.GetPathOverride(); p != nil {
		u.Path = p.GetPath()
	}
	if q := o.GetQueryOverride(); q != nil {
		u.RawQuery = q.GetQueryParams()
	}
	return u.String()
}

// idToken is a Google-style OIDC ID token for a service account. It isn't
// signed by Google, so apps that verify tokens should skip that check
// locally; its claims are what Google's would carry.
func idToken(email, audience string, now time.Time) string {
	enc := base64.RawURLEncoding
	header, _ := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT", "kid": "local-stack"})
	sum := sha256.Sum256([]byte(email))
	claims, _ := json.Marshal(map[string]any{
		"iss": "https://accounts.google.com", "aud": audience, "azp": email, "email": email, "email_verified": true,
		"sub": fmt.Sprintf("1%020d", binary.BigEndian.Uint64(sum[:8])), "iat": now.Unix(), "exp": now.Add(time.Hour).Unix(),
	})
	return enc.EncodeToString(header) + "." + enc.EncodeToString(claims) + "." + enc.EncodeToString([]byte("local-stack"))
}

// attempt sends one request and records the outcome.
func (s *Service) attempt(qs *queueState, ts *taskState, req attemptRequest, started time.Time) {
	defer s.wg.Done()
	ctx, cancel := context.WithTimeout(s.ctx, req.deadline)
	defer cancel()
	respCode, gotResponse := 0, false
	if r, err := http.NewRequestWithContext(ctx, req.method, req.url, bytes.NewReader(req.body)); err == nil {
		r.Header = req.header
		if res, err := s.client.Do(r); err == nil {
			io.Copy(io.Discard, io.LimitReader(res.Body, 1<<20))
			res.Body.Close()
			respCode, gotResponse = res.StatusCode, true
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	defer s.notifyLocked()
	qs.inflight--
	if s.ctx.Err() != nil && !gotResponse {
		ts.running = false // stopped by Close: the task runs again after a restart
		return
	}
	_, id, _ := parseTaskName(ts.t.Name)
	if cur, ok := s.queues[qs.q.Name]; !ok || cur != qs || qs.tasks[id] != ts {
		return // the task or its queue was deleted meanwhile
	}
	now := s.now()
	t := ts.t
	att := &cloudtaskspb.Attempt{ScheduleTime: t.ScheduleTime, DispatchTime: timestamp(started)}
	if gotResponse {
		att.ResponseTime = timestamp(now)
		att.ResponseStatus = httpStatus(respCode)
		t.ResponseCount++
	} else {
		att.ResponseStatus = &statuspb.Status{Code: int32(code.Code_UNAVAILABLE), Message: "The request didn't get a response before the dispatch deadline, or couldn't connect."}
	}
	t.DispatchCount++
	if t.FirstAttempt == nil {
		t.FirstAttempt = &cloudtaskspb.Attempt{DispatchTime: att.DispatchTime}
	}
	t.LastAttempt = att
	ts.running = false
	ts.previous = int32(respCode)

	if gotResponse && respCode >= 200 && respCode < 300 {
		s.removeTaskLocked(qs, id)
		return
	}
	rc := qs.q.GetRetryConfig()
	if !shouldRetry(t.DispatchCount, t.FirstAttempt.DispatchTime.AsTime(), now, rc) {
		s.removeTaskLocked(qs, id) // out of attempts: Cloud Tasks drops it
		return
	}
	t.ScheduleTime = timestamp(now.Add(backoff(int(t.DispatchCount), rc)))
	s.saveTaskLocked(qs, t)
}

// httpStatus maps an HTTP response code to the status an attempt records.
func httpStatus(httpCode int) *statuspb.Status {
	c := code.Code_UNKNOWN
	switch {
	case httpCode >= 200 && httpCode < 300:
		c = code.Code_OK
	case httpCode == 400:
		c = code.Code_INVALID_ARGUMENT
	case httpCode == 401:
		c = code.Code_UNAUTHENTICATED
	case httpCode == 403:
		c = code.Code_PERMISSION_DENIED
	case httpCode == 404:
		c = code.Code_NOT_FOUND
	case httpCode == 409:
		c = code.Code_ABORTED
	case httpCode == 429:
		c = code.Code_RESOURCE_EXHAUSTED
	case httpCode == 501:
		c = code.Code_UNIMPLEMENTED
	case httpCode == 503:
		c = code.Code_UNAVAILABLE
	case httpCode == 504:
		c = code.Code_DEADLINE_EXCEEDED
	case httpCode >= 500:
		c = code.Code_INTERNAL
	}
	return &statuspb.Status{Code: int32(c), Message: strings.TrimSpace(fmt.Sprintf("HTTP %d %s", httpCode, http.StatusText(httpCode)))}
}
