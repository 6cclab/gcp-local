package stack

import (
	"context"
	"errors"
	"net"
	"strconv"

	"github.com/6cclab/stackyard/pkg/aws/apigateway"
	"github.com/6cclab/stackyard/pkg/aws/cloudwatch"
	"github.com/6cclab/stackyard/pkg/aws/route53"
	"github.com/6cclab/stackyard/pkg/aws/s3"
	"github.com/6cclab/stackyard/pkg/local/dnsserver"
)

func init() {
	register("route53", 71, func(s *Stack) error {
		svc := route53.Open(s.StateDir(), s.Clock())
		svc.SetDefaultRegion(s.cfg.DefaultRegion)
		svc.SetAliasResolver(s.route53Alias)
		if s.cfg.Enabled("monitoring") {
			svc.SetMetricSink(Get[*cloudwatch.Service](s, "monitoring"))
		}
		s.OnClose(svc.Close)
		if s.cfg.Enabled("route53") {
			s.OnTick(svc)
		}
		s.Add("route53", svc.Table(), svc.Handler())
		s.Provide("route53", svc)
		return nil
	})
}

// ListenDNS opens the Route 53 UDP listener and arranges to stop it before the
// service's database closes. A disabled service leaves the port unused.
func (s *Stack) ListenDNS(ctx context.Context) (string, error) {
	if !s.cfg.Enabled("route53") {
		return "", nil
	}
	conns, err := dnsserver.ListenUDP(ctx, s.cfg.Listen, strconv.Itoa(s.cfg.DNSPort))
	if err != nil {
		return "", err
	}
	svc := Get[*route53.Service](s, "route53")
	var stops []func() error
	stop := func() error {
		var errs []error
		for _, f := range stops {
			errs = append(errs, f())
		}
		return errors.Join(errs...)
	}
	for i, conn := range conns {
		f, err := svc.ServeUDP(conn)
		if err != nil {
			_ = stop()
			for _, pending := range conns[i+1:] {
				pending.Close()
			}
			return "", err
		}
		stops = append(stops, f)
	}
	s.OnClose(stop)
	_, port, _ := net.SplitHostPort(conns[0].LocalAddr().String())
	return port, nil
}

func (s *Stack) route53Alias(account string, target route53.AliasTarget, typ string) []string {
	if typ != "A" && typ != "AAAA" {
		return nil
	}
	gateway := Get[*apigateway.Service](s, "apigateway")
	buckets := Get[*s3.Service](s, "s3")
	if !gateway.HasDNSAlias(account, target.DNSName, target.HostedZoneId, s.cfg.Enabled("apigateway"), s.cfg.Enabled("apigatewayv2")) &&
		!(s.cfg.Enabled("s3") && buckets.HasWebsiteEndpoint(account, target.DNSName)) {
		return nil
	}
	host := s.cfg.Listen
	if host == "" || host == "localhost" {
		host = "127.0.0.1"
		if typ == "AAAA" {
			host = "::1"
		}
	}
	ip := net.ParseIP(host)
	if ip == nil || (ip.To4() != nil) != (typ == "A") {
		return nil
	}
	if ip.IsUnspecified() {
		if typ == "A" {
			return []string{"127.0.0.1"}
		}
		return []string{"::1"}
	}
	return []string{ip.String()}
}
