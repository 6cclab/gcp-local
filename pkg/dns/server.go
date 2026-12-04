package dns

import (
	"context"
	"errors"
	"maps"
	"net"
	"slices"
	"strings"
	"syscall"

	mdns "github.com/miekg/dns"
)

// zoneRef is a managed zone found for a name.
type zoneRef struct {
	project, name, dnsName string
}

// maxCNAMEChain bounds how many CNAMEs one answer follows.
const maxCNAMEChain = 8

// ListenUDP opens a UDP socket on port of every address host resolves to,
// so "localhost" answers on 127.0.0.1 and ::1 alike: resolvers such as dig
// ask the first address and wait, where TCP clients would try the next.
// Port 0 picks a free port on the first address and uses it for the rest.
// An address the machine can't bind, such as ::1 without IPv6, is skipped.
func ListenUDP(ctx context.Context, host, port string) ([]net.PacketConn, error) {
	hosts := []string{host}
	if host != "" && net.ParseIP(host) == nil {
		ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
		if err != nil {
			return nil, err
		}
		hosts = hosts[:0]
		for _, ip := range ips {
			hosts = append(hosts, ip.IP.String())
		}
	}
	var pcs []net.PacketConn
	for _, h := range hosts {
		pc, err := net.ListenPacket("udp", net.JoinHostPort(h, port))
		if errors.Is(err, syscall.EADDRNOTAVAIL) && len(hosts) > 1 {
			continue
		}
		if err != nil {
			for _, pc := range pcs {
				pc.Close()
			}
			return nil, err
		}
		pcs = append(pcs, pc)
		_, port, _ = net.SplitHostPort(pc.LocalAddr().String())
	}
	if len(pcs) == 0 {
		return nil, errors.New("none of the addresses " + strings.Join(hosts, ", ") + " can be used")
	}
	return pcs, nil
}

// ServeUDP answers DNS queries on a UDP socket from the records of every zone,
// public and private, in every project. It returns once the server is
// reading; the returned function stops it and closes the socket.
func (s *Service) ServeUDP(pc net.PacketConn) (stop func() error, err error) {
	started := make(chan struct{})
	srv := &mdns.Server{PacketConn: pc, Handler: mdns.HandlerFunc(s.serveDNS), NotifyStartedFunc: func() { close(started) }}
	done := make(chan error, 1)
	go func() { done <- srv.ActivateAndServe() }()
	select {
	case <-started:
	case err := <-done:
		pc.Close()
		return nil, err
	}
	return func() error {
		err := srv.Shutdown()
		<-done
		return err
	}, nil
}

func (s *Service) serveDNS(w mdns.ResponseWriter, req *mdns.Msg) {
	resp := s.Answer(req)
	if _, udp := w.RemoteAddr().(*net.UDPAddr); udp {
		size := 512
		if opt := req.IsEdns0(); opt != nil {
			size = max(size, int(opt.UDPSize()))
		}
		resp.Truncate(size)
	}
	w.WriteMsg(resp)
}

// Answer builds the response to one query. It is authoritative for the names
// in the zones it holds, and refuses the rest.
func (s *Service) Answer(req *mdns.Msg) *mdns.Msg {
	resp := new(mdns.Msg)
	resp.SetReply(req)
	resp.Authoritative = true
	if req.Opcode != mdns.OpcodeQuery {
		resp.Rcode = mdns.RcodeNotImplemented
		return resp
	}
	if len(req.Question) != 1 {
		resp.Rcode = mdns.RcodeFormatError
		return resp
	}
	q := req.Question[0]
	if q.Qclass != mdns.ClassINET && q.Qclass != mdns.ClassANY {
		resp.Rcode = mdns.RcodeRefused
		return resp
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	name := strings.ToLower(q.Name)
	owner := q.Name // as the client wrote it; a followed CNAME's target is owned under its own name
	for range maxCNAMEChain {
		z, ok := s.findZone(name)
		if !ok {
			if len(resp.Answer) == 0 {
				resp.Authoritative = false
				resp.Rcode = mdns.RcodeRefused
			}
			return resp
		}
		rrsets, err := s.zoneRRSets(z)
		if err != nil {
			resp.Rcode = mdns.RcodeServerFailure
			return resp
		}
		at, exists := lookup(rrsets, z.dnsName, name)
		if !exists {
			s.addAuthority(resp, z, rrsets)
			if len(resp.Answer) == 0 {
				resp.Rcode = mdns.RcodeNameError
			}
			return resp
		}
		if cname, ok := at[rrKey{name, "CNAME"}]; ok && q.Qtype != mdns.TypeCNAME && q.Qtype != mdns.TypeANY {
			resp.Answer = append(resp.Answer, toRRs(cname, name, owner)...)
			name = strings.ToLower(strings.TrimSpace(cname.Rrdatas[0]))
			owner = name
			continue
		}
		matched := false
		for k, r := range at {
			if q.Qtype == mdns.TypeANY || mdns.StringToType[k.typ] == q.Qtype {
				matched = true
				resp.Answer = append(resp.Answer, toRRs(r, name, owner)...)
			}
		}
		if !matched {
			s.addAuthority(resp, z, rrsets) // the name exists, the type doesn't: NOERROR, no data
		}
		sortAnswer(resp)
		return resp
	}
	resp.Rcode = mdns.RcodeServerFailure
	return resp
}

// sortAnswer makes ANY answers come out in a stable order.
func sortAnswer(m *mdns.Msg) {
	slices.SortStableFunc(m.Answer, func(a, b mdns.RR) int {
		return int(a.Header().Rrtype) - int(b.Header().Rrtype)
	})
}

// findZone returns the zone with the longest dnsName that name falls in.
// Callers hold s.mu.
func (s *Service) findZone(name string) (zoneRef, bool) {
	var best zoneRef
	for _, project := range slices.Sorted(maps.Keys(s.dbs)) {
		zones, err := listDocs(s.dbs[project], "zone", "")
		if err != nil {
			continue
		}
		for _, z := range zones {
			dnsName := str(z, "dnsName")
			if inZone(name, dnsName) && len(dnsName) > len(best.dnsName) {
				best = zoneRef{project, str(z, "name"), dnsName}
			}
		}
	}
	return best, best.name != ""
}

func (s *Service) zoneRRSets(z zoneRef) (map[rrKey]RRSet, error) {
	return loadRRSets(s.dbs[z.project], z.name)
}

// lookup finds the record sets a name has in a zone: its own, or a wildcard's
// when the name doesn't exist. exists is false for a name the zone doesn't
// have (NXDOMAIN). A name that only has names below it (an empty non-terminal)
// exists, with no records.
func lookup(rrsets map[rrKey]RRSet, apex, name string) (at map[rrKey]RRSet, exists bool) {
	names := map[string]bool{}
	for k := range rrsets {
		names[k.name] = true
	}
	has := func(n string) bool {
		if names[n] {
			return true
		}
		for other := range names {
			if strings.HasSuffix(other, "."+n) {
				return true
			}
		}
		return false
	}
	if has(name) {
		return at2(rrsets, name, name), true
	}
	// The closest ancestor that exists; a wildcard under it answers for the name.
	for encloser := parent(name); inZone(encloser, apex); encloser = parent(encloser) {
		if has(encloser) {
			wildcard := "*." + encloser
			if names[wildcard] {
				return at2(rrsets, wildcard, name), true
			}
			return nil, false
		}
		if encloser == apex {
			break
		}
	}
	return nil, false
}

// at2 returns the record sets at from, keyed as if they were at as.
func at2(rrsets map[rrKey]RRSet, from, as string) map[rrKey]RRSet {
	out := map[rrKey]RRSet{}
	for k, r := range rrsets {
		if k.name == from {
			out[rrKey{as, k.typ}] = r
		}
	}
	return out
}

func parent(name string) string {
	_, rest, _ := strings.Cut(name, ".")
	if rest == "" {
		return "."
	}
	return rest
}

// addAuthority puts the zone's SOA in the authority section, as a negative
// answer does.
func (s *Service) addAuthority(resp *mdns.Msg, z zoneRef, rrsets map[rrKey]RRSet) {
	if soa, ok := rrsets[rrKey{z.dnsName, "SOA"}]; ok {
		resp.Ns = append(resp.Ns, toRRs(soa, z.dnsName, z.dnsName)...)
	}
}

// toRRs builds the DNS records of a record set. They are owned by owner as
// the client wrote it (so a query for "WWW.example.com." gets "WWW.example.com."
// back); name is the lowercased owner, used to read the rdata.
func toRRs(r RRSet, name, owner string) []mdns.RR {
	r.Name = name
	rrs, err := parseRRs(r)
	if err != nil {
		return nil
	}
	for _, rr := range rrs {
		rr.Header().Name = owner
	}
	return rrs
}
