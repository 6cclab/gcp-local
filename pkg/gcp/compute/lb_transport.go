package compute

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func prepareTCPProxy(_, scope string, p *computepb.TargetTcpProxy) error {
	def(&p.ProxyHeader, "NONE")
	return requireScopedRef(p.GetService(), "backendServices", scope, "service")
}

func prepareSSLProxy(_, scope string, p *computepb.TargetSslProxy) error {
	def(&p.ProxyHeader, "NONE")
	if len(p.SslCertificates) == 0 && p.GetCertificateMap() == "" {
		return status.Error(codes.InvalidArgument, "An SSL proxy requires a certificate.")
	}
	return requireScopedRef(p.GetService(), "backendServices", scope, "service")
}

func prepareGRPCProxy(_, scope string, p *computepb.TargetGrpcProxy) error {
	return requireScopedRef(p.GetUrlMap(), "urlMaps", scope, "urlMap")
}

func preparePool(project, scope string, p *computepb.TargetPool) error {
	def(&p.SessionAffinity, "NONE")
	for i, instance := range p.Instances {
		link := canonical(project, instance)
		r, ok := parseRef(link)
		if !ok || r.Collection != "instances" || r.Project != project ||
			!strings.HasPrefix(r.Scope, "zones/"+strings.TrimPrefix(scope, "regions/")+"-") {
			return status.Error(codes.InvalidArgument, "Use a target pool instance in the same project and region.")
		}
		p.Instances[i] = link
	}
	return nil
}

func networkAffinity(mode, protocol string, client net.Addr, destination string) string {
	host, port, _ := net.SplitHostPort(client.String())
	switch mode {
	case "CLIENT_IP":
		return host
	case "CLIENT_IP_PROTO":
		return host + "|" + protocol
	case "CLIENT_IP_PORT_PROTO":
		return host + "|" + port + "|" + destination + "|" + protocol
	default:
		return ""
	}
}

func forwardingPort(rule *computepb.ForwardingRule, localPort int) int32 {
	if rule.GetAllPorts() {
		return int32(localPort)
	}
	for _, spec := range append(append([]string(nil), rule.Ports...), rule.GetPortRange()) {
		start, end, ranged := strings.Cut(spec, "-")
		first, err := strconv.ParseUint(start, 10, 16)
		if err != nil || first == 0 {
			continue
		}
		last := first
		if ranged {
			last, _ = strconv.ParseUint(end, 10, 16)
		}
		if int(first) <= localPort && localPort <= int(last) {
			return int32(localPort)
		}
	}
	for _, spec := range append(append([]string(nil), rule.Ports...), rule.GetPortRange()) {
		start, _, _ := strings.Cut(spec, "-")
		if first, err := strconv.ParseUint(start, 10, 16); err == nil && first > 0 {
			return int32(first)
		}
	}
	return int32(localPort)
}

func (s *Service) networkBackend(ctx context.Context, l *listener, client net.Addr, protocol string) (lbEndpoint, func(), string) {
	rr, _ := parseRef(l.rule)
	rule, err := s.rules.get(rr.Project, rr.region(), rr.Name)
	if err != nil {
		return lbEndpoint{}, nil, ""
	}
	target, _ := parseRef(rule.GetTarget())
	if target.Collection == "serviceAttachments" {
		return s.pscBackend(rule, target)
	}
	link, proxyHeader := rule.GetBackendService(), ""
	switch target.Collection {
	case "targetTcpProxies":
		p, err := s.tcpProxies.get(target.Project, target.region(), target.Name)
		if err != nil {
			return lbEndpoint{}, nil, ""
		}
		link, proxyHeader = p.GetService(), p.GetProxyHeader()
	case "targetSslProxies":
		p, err := s.sslProxies.get(target.Project, target.region(), target.Name)
		if err != nil {
			return lbEndpoint{}, nil, ""
		}
		link, proxyHeader = p.GetService(), p.GetProxyHeader()
	}
	port := forwardingPort(rule, l.port)
	var bs *computepb.BackendService
	var endpoints []lbEndpoint
	if target.Collection == "targetPools" {
		pool, err := s.targetPools.get(target.Project, target.region(), target.Name)
		if err != nil {
			return lbEndpoint{}, nil, ""
		}
		bs = poolBackend(pool)
		checks := s.checksFor(bs)
		for _, ep := range s.poolEndpoints(ctx, pool, port, protocol) {
			if ep.addr != "" && s.passthroughHealthy(bs, ep, checks, port) {
				endpoints = append(endpoints, ep)
			}
		}

	} else {
		b, _ := parseRef(link)
		bs, err = s.backends.get(b.Project, b.region(), b.Name)
		if err != nil {
			return lbEndpoint{}, nil, ""
		}
		checks := s.checksFor(bs)
		for _, ep := range s.endpoints(ctx, bs, false) {
			if rule.GetBackendService() != "" {
				if !s.passthroughHealthy(bs, ep, checks, port) {
					continue
				}
				ep.port, ep.addr = port, s.vmProtocolAddress(ctx, ep.instance, port, protocol)
			} else if !s.endpointHealthy(bs, ep, checks) {
				continue
			}
			if ep.addr != "" {
				endpoints = append(endpoints, ep)
			}
		}
	}
	if len(endpoints) == 0 {
		return lbEndpoint{}, nil, ""
	}
	key := networkAffinity(bs.GetSessionAffinity(), protocol, client, net.JoinHostPort(rule.GetIPAddress(), portString(port)))
	ep, done := s.chooseEndpoint(bs, endpoints, key)
	ep.tls = rule.GetBackendService() == "" && bs.GetProtocol() == "SSL"
	return ep, done, proxyHeader
}

func (s *Service) serveTCP(ctx context.Context, ln net.Listener, l *listener) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		go s.forwardTCP(ctx, conn, l)
	}
}

func (s *Service) forwardTCP(ctx context.Context, conn net.Conn, l *listener) {
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	if secure, ok := conn.(*tls.Conn); ok {
		handshake, cancel := context.WithTimeout(ctx, time.Minute)
		err := secure.HandshakeContext(handshake)
		cancel()
		if err != nil {
			return
		}
	}
	ep, done, proxyHeader := s.networkBackend(ctx, l, conn.RemoteAddr(), "TCP")
	if done == nil {
		return
	}
	defer done()
	dial := net.Dialer{Timeout: 10 * time.Second}
	backend, err := dial.DialContext(ctx, "tcp", ep.addr)
	if err == nil && ep.tls {
		secure := tls.Client(backend, &tls.Config{InsecureSkipVerify: true}) // Google accepts backend certificates without validation.
		handshake, cancel := context.WithTimeout(ctx, dial.Timeout)
		err = secure.HandshakeContext(handshake)
		cancel()
		if err != nil {
			backend.Close()
		}
		backend = secure
	}
	if err != nil {
		return
	}
	defer backend.Close()
	stopBackend := context.AfterFunc(ctx, func() { backend.Close() })
	defer stopBackend()
	if proxyHeader == "PROXY_V1" {
		src := conn.RemoteAddr().(*net.TCPAddr)
		dst := conn.LocalAddr().(*net.TCPAddr)
		family := "TCP4"
		if src.IP.To4() == nil {
			family = "TCP6"
		}
		if _, err := io.WriteString(backend, "PROXY "+family+" "+src.IP.String()+" "+dst.IP.String()+" "+strconv.Itoa(src.Port)+" "+strconv.Itoa(dst.Port)+"\r\n"); err != nil {
			return
		}
	}
	copyTo := func(dst, src net.Conn) {
		_, err := io.Copy(dst, src)
		if half, ok := dst.(interface{ CloseWrite() error }); ok && err == nil {
			_ = half.CloseWrite()
		} else {
			_ = dst.Close()
		}
	}
	var wg sync.WaitGroup
	wg.Go(func() { copyTo(backend, conn) })
	copyTo(conn, backend)
	wg.Wait()
}

func (s *Service) serveUDP(ctx context.Context, socket *net.UDPConn, l *listener) {
	slots := make(chan struct{}, 128)
	buf := make([]byte, 65535)
	for {
		n, client, err := socket.ReadFromUDP(buf)
		if err != nil {
			return
		}
		select {
		case slots <- struct{}{}:
		default:
			continue
		}
		payload := append([]byte(nil), buf[:n]...)
		go func() {
			defer func() { <-slots }()
			ep, done, _ := s.networkBackend(ctx, l, client, "UDP")
			if done == nil {
				return
			}
			defer done()
			var d net.Dialer
			backend, err := d.DialContext(ctx, "udp", ep.addr)
			if err != nil {
				return
			}
			defer backend.Close()
			stop := context.AfterFunc(ctx, func() { backend.Close() })
			defer stop()
			_ = backend.SetDeadline(time.Now().Add(5 * time.Second))
			if _, err := backend.Write(payload); err != nil {
				return
			}
			response := make([]byte, 65535)
			if n, err := backend.Read(response); err == nil {
				_, _ = socket.WriteToUDP(response[:n], client)
			}
		}()
	}
}
