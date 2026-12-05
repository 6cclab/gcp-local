// Package dnsserver serves authoritative answers from a supplied zone store.
package dnsserver

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"syscall"

	mdns "github.com/miekg/dns"
)

// Zone identifies an authoritative zone and the account or project that owns it.
type Zone struct {
	Owner, ID, Name string
}

// Source supplies a consistent view of zones and record sets for an answer.
type Source interface {
	FindZone(name string) (Zone, bool)
	ListRecordSets(Zone) (map[Key]RecordSet, error)
}

type Key struct{ Name, Type string }
type RecordSet struct {
	Name, Type string
	TTL        int
	Rrdatas    []string
	// Select resolves a record after its owner and type have been matched.
	// Static record sets leave it nil.
	Select func() RecordSet
}

func (r RecordSet) selected() RecordSet {
	if r.Select != nil {
		return r.Select()
	}
	return r
}

func InZone(name, zone string) bool {
	return name == zone || strings.HasSuffix(name, "."+zone) || zone == "."
}

// MaxCNAMEChain bounds how many CNAMEs one answer follows.
const MaxCNAMEChain = 8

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

// ServeUDP starts answering on pc and waits until the server is reading.
// The returned function stops the server and closes the socket.
func ServeUDP(pc net.PacketConn, answer func(*mdns.Msg) *mdns.Msg) (stop func() error, err error) {
	started := make(chan struct{})
	srv := &mdns.Server{PacketConn: pc, Handler: mdns.HandlerFunc(func(w mdns.ResponseWriter, req *mdns.Msg) { serveDNS(w, req, answer) }), NotifyStartedFunc: func() { close(started) }}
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

func serveDNS(w mdns.ResponseWriter, req *mdns.Msg, answer func(*mdns.Msg) *mdns.Msg) {
	resp := answer(req)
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
func Answer(s Source, req *mdns.Msg) *mdns.Msg {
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
	name := strings.ToLower(q.Name)
	owner := q.Name // as the client wrote it; a followed CNAME's target is owned under its own name
	for range MaxCNAMEChain {
		z, ok := s.FindZone(name)
		if !ok {
			if len(resp.Answer) == 0 {
				resp.Authoritative = false
				resp.Rcode = mdns.RcodeRefused
			}
			return resp
		}
		rrsets, err := s.ListRecordSets(z)
		if err != nil {
			resp.Rcode = mdns.RcodeServerFailure
			return resp
		}
		at, exists := Lookup(rrsets, z.Name, name)
		if !exists {
			addAuthority(resp, z, rrsets)
			if len(resp.Answer) == 0 {
				resp.Rcode = mdns.RcodeNameError
			}
			return resp
		}
		if cname, ok := at[Key{name, "CNAME"}]; ok && q.Qtype != mdns.TypeCNAME && q.Qtype != mdns.TypeANY {
			cname = cname.selected()
			if len(cname.Rrdatas) > 0 {
				resp.Answer = append(resp.Answer, toRRs(cname, name, owner)...)
				name = strings.ToLower(strings.TrimSpace(cname.Rrdatas[0]))
				owner = name
				continue
			}
		}
		matched := false
		for k, r := range at {
			if q.Qtype == mdns.TypeANY || mdns.StringToType[k.Type] == q.Qtype {
				records := toRRs(r.selected(), name, owner)
				matched = matched || len(records) > 0
				resp.Answer = append(resp.Answer, records...)
			}
		}
		if !matched {
			addAuthority(resp, z, rrsets) // the name exists, the type doesn't: NOERROR, no data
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

// Lookup finds the record sets a name has in a zone: its own, or a wildcard's
// when the name doesn't exist. exists is false for a name the zone doesn't
// have (NXDOMAIN). A name that only has names below it (an empty non-terminal)
// exists, with no records.
func Lookup(rrsets map[Key]RecordSet, apex, name string) (at map[Key]RecordSet, exists bool) {
	names := map[string]bool{}
	for k := range rrsets {
		names[k.Name] = true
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
	for encloser := parent(name); InZone(encloser, apex); encloser = parent(encloser) {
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
func at2(rrsets map[Key]RecordSet, from, owner string) map[Key]RecordSet {
	out := map[Key]RecordSet{}
	for k, r := range rrsets {
		if k.Name == from {
			out[Key{owner, k.Type}] = r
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
func addAuthority(resp *mdns.Msg, z Zone, rrsets map[Key]RecordSet) {
	if soa, ok := rrsets[Key{z.Name, "SOA"}]; ok {
		resp.Ns = append(resp.Ns, toRRs(soa.selected(), z.Name, z.Name)...)
	}
}

// toRRs builds the DNS records of a record set. They are owned by owner as
// the client wrote it (so a query for "WWW.example.com." gets "WWW.example.com."
// back); name is the lowercased owner, used to read the rdata.
func toRRs(r RecordSet, name, owner string) []mdns.RR {
	r.Name = name
	rrs, err := ParseRecords(r, false)
	if err != nil {
		return nil
	}
	for _, rr := range rrs {
		rr.Header().Name = owner
	}
	return rrs
}

var absoluteTargets = map[string]bool{"CNAME": true, "NS": true, "PTR": true, "MX": true, "SRV": true}

// ParseRecords turns a record set into DNS records, rejecting rdata DNS can't read.
func ParseRecords(r RecordSet, strictTargets bool) ([]mdns.RR, error) {
	var out []mdns.RR
	for _, data := range r.Rrdatas {
		if strings.ContainsAny(data, "\r\n") {
			return nil, fmt.Errorf("%q has a line break", data)
		}
		if strictTargets && absoluteTargets[r.Type] {
			fields := strings.Fields(data)
			if len(fields) == 0 || !strings.HasSuffix(fields[len(fields)-1], ".") {
				return nil, fmt.Errorf("%q must end with a dot", data)
			}
		}
		rr, err := mdns.NewRR(fmt.Sprintf("%s %d IN %s %s", r.Name, r.TTL, r.Type, data))
		if err != nil {
			return nil, fmt.Errorf("%q isn't valid %s data", data, r.Type)
		}
		if rr == nil || mdns.TypeToString[rr.Header().Rrtype] != r.Type {
			return nil, fmt.Errorf("%q isn't valid %s data", data, r.Type)
		}
		out = append(out, rr)
	}
	return out, nil
}
