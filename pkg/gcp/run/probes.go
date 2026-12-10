package run

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"time"

	"cloud.google.com/go/run/apiv2/runpb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	health "google.golang.org/grpc/health/grpc_health_v1"
)

func probePort(p *runpb.Probe, fallback string) string {
	port := max(p.GetHttpGet().GetPort(), p.GetTcpSocket().GetPort(), p.GetGrpc().GetPort())
	if port == 0 {
		return fallback
	}
	return strconv.Itoa(int(port))
}

func extraProbePorts(cs []*runpb.Container, ingress string) []string {
	seen := map[string]bool{ingress: true}
	var out []string
	for _, c := range cs {
		for _, p := range []*runpb.Probe{c.StartupProbe, c.LivenessProbe} {
			if p != nil {
				port := probePort(p, ingress)
				if !seen[port] {
					out = append(out, port)
					seen[port] = true
				}
			}
		}
	}
	return out
}

func (s *Service) pauseProbe(ctx context.Context, d time.Duration) error {
	if d > 0 {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-s.opts.After(d):
		}
	}
	return ctx.Err()
}

func probePeriod(p *runpb.Probe) time.Duration {
	seconds := p.PeriodSeconds
	if seconds <= 0 {
		seconds = 10
	}
	return time.Duration(seconds) * time.Second
}

// startupWindow is how long the containers' startup probes may take: the
// initial delay, then failureThreshold attempts a period apart, each up to its
// timeout, and a minute more to start the container. Zero without a probe.
func startupWindow(cs []*runpb.Container) time.Duration {
	var longest time.Duration
	for _, c := range cs {
		p := c.GetStartupProbe()
		if p == nil {
			continue
		}
		attempt := probePeriod(p) + time.Duration(max(1, p.TimeoutSeconds))*time.Second
		longest = max(longest, time.Duration(p.InitialDelaySeconds)*time.Second+time.Duration(probeThreshold(p))*attempt)
	}
	if longest == 0 {
		return 0
	}
	return longest + time.Minute
}

func probeThreshold(p *runpb.Probe) int32 {
	if p.FailureThreshold <= 0 {
		return 3
	}
	return p.FailureThreshold
}

func runProbe(ctx context.Context, addr string, p *runpb.Probe) error {
	ctx, cancel := context.WithTimeout(ctx, time.Duration(max(1, p.TimeoutSeconds))*time.Second)
	defer cancel()
	switch {
	case p.GetHttpGet() != nil:
		get := p.GetHttpGet()
		path := get.Path
		if path == "" {
			path = "/"
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+path, nil)
		if err != nil {
			return err
		}
		for _, h := range get.HttpHeaders {
			req.Header.Add(h.Name, h.Value)
		}
		client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		res, err := client.Do(req)
		if err != nil {
			return err
		}
		res.Body.Close()
		if res.StatusCode < 200 || res.StatusCode >= 400 {
			return fmt.Errorf("HTTP probe returned %d", res.StatusCode)
		}
	case p.GetGrpc() != nil:
		conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
		if err != nil {
			return err
		}
		defer conn.Close()
		res, err := health.NewHealthClient(conn).Check(ctx, &health.HealthCheckRequest{Service: p.GetGrpc().Service})
		if err != nil {
			return err
		}
		if res.Status != health.HealthCheckResponse_SERVING {
			return fmt.Errorf("gRPC health probe returned %s", res.Status)
		}
	default:
		conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", addr)
		if err != nil {
			return err
		}
		defer conn.Close()
		// Some Docker port forwarders accept TCP before an app is listening,
		// then immediately close the connection. Check for that early close.
		conn.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
		var b [1]byte
		if _, err := conn.Read(b[:]); err != nil {
			var timeout net.Error
			if !errors.As(err, &timeout) || !timeout.Timeout() {
				return err
			}
		}
	}
	return nil
}

func (s *Service) startup(ctx context.Context, addr string, p *runpb.Probe) error {
	if err := s.pauseProbe(ctx, time.Duration(p.InitialDelaySeconds)*time.Second); err != nil {
		return err
	}
	var err error
	for i := int32(0); i < probeThreshold(p); i++ {
		if i > 0 {
			if err := s.pauseProbe(ctx, probePeriod(p)); err != nil {
				return err
			}
		}
		if err = runProbe(ctx, addr, p); err == nil {
			return nil
		}
	}
	return err
}

func (s *Service) watchLiveness(ctx context.Context, addr string, p *runpb.Probe, restart func()) {
	delay := max(probePeriod(p), time.Duration(p.InitialDelaySeconds)*time.Second)
	var failures int32
	for s.pauseProbe(ctx, delay) == nil {
		if runProbe(ctx, addr, p) == nil {
			failures = 0
		} else {
			failures++
			if failures >= probeThreshold(p) && ctx.Err() == nil {
				restart()
				return
			}
		}
		delay = probePeriod(p)
	}
}
