package elbv2

import (
	"context"
	"database/sql"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

func httpProtocol(p string) bool   { return p == "HTTP" || p == "HTTPS" }
func duration(n int) time.Duration { return time.Duration(n) * time.Second }

func validateHealth(d fields) error {
	if d.str("TargetType") != "lambda" && !d.flag("HealthCheckEnabled") {
		return invalid("Health checks are required for non-Lambda target groups")
	}
	if httpProtocol(d.str("Protocol")) && d.str("HealthCheckProtocol") == "TCP" {
		return fault("IncompatibleProtocols", "TCP health checks are incompatible with HTTP and HTTPS target groups")
	}
	if !httpProtocol(d.str("HealthCheckProtocol")) && d.str("HealthCheckProtocol") != "TCP" {
		return invalid("Invalid health check protocol")
	}
	if p := d.str("HealthCheckPort"); p != "" && p != "traffic-port" {
		if n, err := strconv.Atoi(p); err != nil || n < 1 || n > 65535 {
			return invalid("Invalid health check port")
		}
	}
	if path := d.str("HealthCheckPath"); path != "" && !strings.HasPrefix(path, "/") {
		return invalid("Health check path must start with '/'")
	}
	for k, bounds := range map[string][2]int{"HealthCheckIntervalSeconds": {5, 300}, "HealthCheckTimeoutSeconds": {2, 120}, "HealthyThresholdCount": {2, 10}, "UnhealthyThresholdCount": {2, 10}} {
		if n := d.num(k); n < bounds[0] || n > bounds[1] {
			return invalid("%s must be between %d and %d", k, bounds[0], bounds[1])
		}
	}
	return nil
}

func targetKey(t TargetDescription) string {
	return deref(t.Id) + ":" + strconv.Itoa(deref(t.Port)) + ":" + deref(t.AvailabilityZone) + ":" + deref(t.QuicServerId)
}

func ptr[T any](t T) *T { return &t }
func deref[T any](t *T) (v T) {
	if t != nil {
		return *t
	}
	return v
}

func normalizedTarget(group *resource, t TargetDescription) TargetDescription {
	if t.Port == nil && group.Data.str("TargetType") != "lambda" {
		t.Port = ptr(group.Data.num("Port"))
	}
	return t
}

func (q session) targetOperation(op string, d fields) (fields, error) {
	group, err := q.get("TargetGroup", d.str("TargetGroupArn"))
	if err != nil {
		return nil, err
	}
	var requested []TargetDescription
	if err := convert(d["Targets"], &requested); err != nil {
		return nil, err
	}
	now := q.now()
	var out []TargetHealthDescription
	if op == "DescribeTargetHealth" && len(requested) == 0 {
		for _, t := range group.Targets {
			requested = append(requested, t.Description)
		}
	}
	for _, t := range requested {
		t = normalizedTarget(group, t)
		var existing *target
		for _, item := range group.Targets {
			if targetKey(t) == targetKey(item.Description) {
				existing = item
				break
			}
		}
		switch op {
		case "RegisterTargets":
			switch group.Data.str("TargetType") {
			case "ip":
				ip := net.ParseIP(deref(t.Id))
				if ip == nil || !ip.IsPrivate() && !ip.IsLoopback() {
					return nil, fault("InvalidTarget", "The IP address '%s' is outside local and private networks", deref(t.Id))
				}
			case "instance":
				if !strings.HasPrefix(deref(t.Id), "i-") {
					return nil, fault("InvalidTarget", "Invalid instance ID '%s'", deref(t.Id))
				}
			case "lambda":
				a, e := awslocal.ParseARN(deref(t.Id))
				if e != nil || a.Service != "lambda" || a.Region != q.Region || a.Account != q.Account || !strings.HasPrefix(a.Resource, "function:") {
					return nil, fault("InvalidTarget", "Invalid Lambda function ARN '%s'", deref(t.Id))
				}
				if existing == nil && len(group.Targets) > 0 {
					return nil, fault("TooManyRegistrationsForTargetId", "A Lambda target group supports one function")
				}
				if e := q.authorizeLambda(q.ctx, group.ARN, deref(t.Id)); e != nil {
					return nil, e
				}
			}
			if t.Port != nil && (*t.Port < 1 || *t.Port > 65535) {
				return nil, fault("InvalidTarget", "Invalid target port %d", *t.Port)
			}
			if existing == nil || existing.State == "draining" {
				next := target{Description: t, Registration: id(), State: "initial", Reason: "Elb.RegistrationInProgress", Next: now}
				if !group.Data.flag("HealthCheckEnabled") {
					next.State = "unavailable"
					next.Reason = "Target.HealthCheckDisabled"
				}
				if existing == nil {
					group.Targets = append(group.Targets, &next)
				} else {
					*existing = next
				}
			}
		case "DeregisterTargets":
			if existing != nil && existing.State != "draining" {
				n, _ := strconv.Atoi(group.Attributes["deregistration_delay.timeout_seconds"])
				existing.State, existing.Reason, existing.DrainUntil = "draining", "Target.DeregistrationInProgress", now.Add(duration(n))
			}
		case "DescribeTargetHealth":
			state, reason := "unused", "Target.NotRegistered"
			if existing != nil {
				state, reason = existing.State, existing.Reason
				if state == "draining" && !now.Before(existing.DrainUntil) {
					state, reason = "unused", "Target.NotRegistered"
				}
				if state != "draining" && reason != "Target.NotRegistered" && (len(q.groupData(group)["LoadBalancerArns"].([]string)) == 0) {
					state, reason = "unused", "Target.NotInUse"
				} else if state != "draining" && reason != "Target.NotRegistered" {
					if _, invalid := q.targetHost(q.ctx, q.Caller, group, t); invalid != "" {
						state, reason = "unused", invalid
					}
				}
			}
			h := TargetHealth{State: ptr(state)}
			if reason != "" {
				h.Reason = ptr(reason)
			}
			out = append(out, TargetHealthDescription{Target: &t, TargetHealth: &h, HealthCheckPort: groupHealthPort(group, t)})
		}
	}
	return fields{"TargetHealthDescriptions": out}, nil
}

func groupHealthPort(group *resource, t TargetDescription) *string {
	p := group.Data.str("HealthCheckPort")
	if p == "traffic-port" && t.Port != nil {
		p = strconv.Itoa(*t.Port)
	}
	if p == "" {
		return nil
	}
	return &p
}

type probe struct {
	caller protocol.Caller
	group  *resource
	target target
	ok     bool
	reason string
}

// Tick snapshots due checks, probes outside the control-plane lock, and
// applies each result only if its registration and health configuration match.
func (s *Service) Tick(ctx context.Context) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	now := s.now()
	for id, f := range s.authFlows {
		if !now.Before(f.expires) {
			delete(s.authFlows, id)
		}
	}
	for id, f := range s.authSessions {
		if !now.Before(f.expires) {
			delete(s.authSessions, id)
		}
	}
	var probes []probe
	err := s.eachRegion(ctx, func(q session, db *sql.DB) error {
		dirty := false
		for _, g := range q.items.sorted("TargetGroup") {
			active := len(q.groupData(g)["LoadBalancerArns"].([]string)) != 0
			kept := g.Targets[:0]
			for _, t := range g.Targets {
				if t.State == "draining" && !now.Before(t.DrainUntil) {
					dirty = true
					continue
				}
				kept = append(kept, t)
				if !active || t.State == "draining" || t.Next.After(now) || !g.Data.flag("HealthCheckEnabled") {
					continue
				}
				probes = append(probes, probe{caller: q.Caller, group: g, target: *t})
			}
			g.Targets = kept
		}
		if dirty {
			return save(ctx, db, q.Region, q.items)
		}
		return nil
	})
	s.mu.Unlock()
	s.report(err)
	// Bound the number of network probes in flight. No API or data-plane lock
	// is held while a target answers.
	var checks sync.WaitGroup
	for worker := 0; worker < min(8, len(probes)); worker++ {
		checks.Go(func() {
			for i := worker; i < len(probes) && ctx.Err() == nil; i += min(8, len(probes)) {
				p := probes[i]
				p.ok, p.reason = s.check(ctx, p.caller, p.group, &p.target)
				s.report(s.applyProbe(ctx, p, now))
			}
		})
	}
	checks.Wait()
	s.flushAccessLogs(ctx, now)
}

func (s *Service) check(ctx context.Context, caller protocol.Caller, g *resource, registration *target) (bool, string) {
	t := registration.Description
	ctx, cancel := context.WithTimeout(ctx, duration(g.Data.num("HealthCheckTimeoutSeconds")))
	defer cancel()
	p := g.Data.str("HealthCheckProtocol")
	var status int
	if g.Data.str("TargetType") == "lambda" {
		r, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://localhost"+g.Data.str("HealthCheckPath"), nil)
		if err != nil {
			return false, "Target.FailedHealthChecks"
		}
		r.Header.Set("User-Agent", "ELB-HealthChecker/2.0")
		response, err := s.invokeLambda(r, g, deref(t.Id))
		if err != nil {
			return false, "Target.FailedHealthChecks"
		}
		status = response.StatusCode
	} else {
		host, reason := s.targetHost(ctx, caller, g, t)
		if reason != "" {
			return false, reason
		}
		host, port := backendAddress(registration, host, deref(groupHealthPort(g, t)))
		address := net.JoinHostPort(host, port)
		if p == "TCP" {
			conn, err := s.dialTarget(ctx, caller, g, t, host, port)
			if err != nil {
				return false, "Target.FailedHealthChecks"
			}
			conn.Close()
			return true, ""
		}
		r, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.ToLower(p)+"://"+address+g.Data.str("HealthCheckPath"), nil)
		if err != nil {
			return false, "Target.FailedHealthChecks"
		}
		r.Header.Set("User-Agent", "ELB-HealthChecker/2.0")
		client := *backendClient
		client.Transport = s.targetTransport(caller, g, t)
		response, err := client.Do(r)
		if err != nil {
			if ctx.Err() != nil {
				return false, "Target.Timeout"
			}
			return false, "Target.FailedHealthChecks"
		}
		response.Body.Close()
		status = response.StatusCode
	}
	if matchStatus(g.Data.obj("Matcher").str("HttpCode"), status) {
		return true, ""
	}
	return false, "Target.ResponseCodeMismatch"
}

func matchStatus(matcher string, status int) bool {
	for _, part := range strings.Split(matcher, ",") {
		lo, hi, ranged := strings.Cut(strings.TrimSpace(part), "-")
		n, e := strconv.Atoi(lo)
		if e != nil {
			continue
		}
		if !ranged && status == n {
			return true
		}
		if end, err := strconv.Atoi(hi); ranged && err == nil && n <= status && status <= end {
			return true
		}
	}
	return false
}

func (s *Service) applyProbe(ctx context.Context, p probe, now time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	db, err := s.dbs.For(p.caller.Account)
	if err != nil {
		return err
	}
	items, err := load(ctx, db, p.caller.Region)
	if err != nil {
		return err
	}
	g := items[p.group.ARN]
	if g == nil {
		return nil
	}
	for _, key := range []string{"HealthCheckEnabled", "HealthCheckProtocol", "HealthCheckPort", "HealthCheckPath", "Matcher", "HealthCheckIntervalSeconds", "HealthCheckTimeoutSeconds", "HealthyThresholdCount", "UnhealthyThresholdCount"} {
		if !sameJSON(g.Data[key], p.group.Data[key]) {
			return nil
		}
	}
	for _, t := range g.Targets {
		if t.State == "draining" || t.Registration != p.target.Registration || targetKey(t.Description) != targetKey(p.target.Description) || !t.Next.Equal(p.target.Next) || t.BackendHost != p.target.BackendHost || t.BackendPort != p.target.BackendPort {
			continue
		}
		t.Next = now.Add(duration(g.Data.num("HealthCheckIntervalSeconds")))
		if p.ok {
			t.Successes++
			t.Failures = 0
			if t.State == "initial" || t.State == "unavailable" || t.Successes >= g.Data.num("HealthyThresholdCount") {
				t.State, t.Reason = "healthy", ""
			}
		} else {
			t.Successes = 0
			t.Failures++
			if p.reason == "Target.InvalidState" || t.Failures >= g.Data.num("UnhealthyThresholdCount") {
				t.State, t.Reason = "unhealthy", p.reason
			}
		}
		return save(ctx, db, p.caller.Region, items)
	}
	return nil
}
