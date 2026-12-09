package elbv2

import (
	"context"
	"net"
	"net/http"
	"strconv"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

type InstanceResolver interface {
	ResolveInstance(context.Context, protocol.Caller, string) (address, state string, err error)
}

func (s *Service) targetHost(ctx context.Context, caller protocol.Caller, g *resource, t TargetDescription) (string, string) {
	host := deref(t.Id)
	if g.Data.str("TargetType") != "instance" {
		return host, ""
	}
	if s.opts.Instances != nil {
		address, state, err := s.opts.Instances.ResolveInstance(ctx, caller, host)
		ip := net.ParseIP(address)
		if err == nil && state == "running" && ip != nil && (ip.IsPrivate() || ip.IsLoopback()) {
			return address, ""
		}
	}
	return "", "Target.InvalidState"
}

// ReconcileTargets applies an owner's full desired set and returns its latest drain deadline.
func (s *Service) ReconcileTargets(ctx context.Context, caller protocol.Caller, owner string, wanted []awslocal.TargetRegistration) (time.Time, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return time.Time{}, net.ErrClosed
	}
	db, err := s.dbs.For(caller.Account)
	if err != nil {
		return time.Time{}, err
	}
	items, err := load(ctx, db, caller.Region)
	if err != nil {
		return time.Time{}, err
	}
	q := session{s, ctx, caller, items}
	desired := map[string]map[string]bool{}
	dirty := false
	for _, registration := range wanted {
		g, err := q.get("TargetGroup", registration.Group)
		if err != nil {
			return time.Time{}, err
		}
		t := TargetDescription{Id: ptr(registration.ID)}
		if registration.Port != 0 {
			t.Port = ptr(registration.Port)
		}
		t = normalizedTarget(g, t)
		key := targetKey(t)
		if desired[g.ARN] == nil {
			desired[g.ARN] = map[string]bool{}
		}
		desired[g.ARN][key] = true
		before := len(g.Targets)
		if _, err := q.targetOperation("RegisterTargets", fields{"TargetGroupArn": g.ARN, "Targets": []TargetDescription{t}}); err != nil {
			return time.Time{}, err
		}
		dirty = dirty || before != len(g.Targets)
		for _, entry := range g.Targets {
			if targetKey(entry.Description) == key {
				if registration.BackendHost != "" {
					ip := net.ParseIP(registration.BackendHost)
					if ip == nil || (!ip.IsPrivate() && !ip.IsLoopback()) || registration.BackendPort < 1 || registration.BackendPort > 65535 {
						return time.Time{}, fault("InvalidTarget", "Invalid local backend")
					}
				}
				dirty = dirty || entry.Owner != owner || entry.BackendHost != registration.BackendHost || entry.BackendPort != registration.BackendPort
				entry.Owner = owner
				entry.BackendHost, entry.BackendPort = registration.BackendHost, registration.BackendPort
			}
		}
	}
	var drain time.Time
	for _, g := range items.sorted("TargetGroup") {
		for _, entry := range g.Targets {
			if entry.Owner != owner || desired[g.ARN][targetKey(entry.Description)] {
				continue
			}
			if entry.State != "draining" {
				if _, err := q.targetOperation("DeregisterTargets", fields{"TargetGroupArn": g.ARN, "Targets": []TargetDescription{entry.Description}}); err != nil {
					return time.Time{}, err
				}
				dirty = true
			}
			if entry.DrainUntil.After(drain) {
				drain = entry.DrainUntil
			}
		}
	}
	if !dirty {
		return drain, nil
	}
	return drain, save(ctx, db, caller.Region, items)
}

type instanceDialer interface {
	DialInstance(context.Context, protocol.Caller, string, string) (net.Conn, error)
}

func (s *Service) dialTarget(ctx context.Context, caller protocol.Caller, group *resource, t TargetDescription, host, port string) (net.Conn, error) {
	if group.Data.str("TargetType") == "instance" {
		if resolver, ok := s.opts.Instances.(instanceDialer); ok {
			return resolver.DialInstance(ctx, caller, deref(t.Id), port)
		}
	}
	return dialer.DialContext(ctx, "tcp", net.JoinHostPort(host, port))
}

func (s *Service) targetTransport(caller protocol.Caller, group *resource, t TargetDescription) *http.Transport {
	if group.Data.str("TargetType") != "instance" {
		return backendTransport
	}
	transport := backendTransport.Clone()
	transport.DialContext = func(ctx context.Context, _, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, err
		}
		return s.dialTarget(ctx, caller, group, t, host, port)
	}
	return transport
}

func targetPort(t TargetDescription) string { return strconv.Itoa(deref(t.Port)) }

// RegisteredTargetHealth returns the aggregate state of an owner's registrations.
func (s *Service) RegisteredTargetHealth(ctx context.Context, caller protocol.Caller, owner string) (healthy, unhealthy bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false, false
	}
	db, err := s.dbs.For(caller.Account)
	if err != nil {
		return false, false
	}
	items, err := load(ctx, db, caller.Region)
	if err != nil {
		return false, false
	}
	found := false
	healthy = true
	for _, group := range items.sorted("TargetGroup") {
		for _, t := range group.Targets {
			if t.Owner != owner || t.State == "draining" {
				continue
			}
			found = true
			healthy = healthy && t.State == "healthy"
			unhealthy = unhealthy || t.State == "unhealthy"
		}
	}
	return found && healthy, unhealthy
}

func backendAddress(t *target, host, port string) (string, string) {
	if t.BackendHost != "" && port == targetPort(t.Description) {
		return t.BackendHost, strconv.Itoa(t.BackendPort)
	}
	return host, port
}
