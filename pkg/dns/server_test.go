package dns

import (
	"context"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	mdns "github.com/miekg/dns"
	gdns "google.golang.org/api/dns/v1"
)

// queryer sends real DNS queries over UDP to a running server.
type queryer struct {
	t    *testing.T
	addr string
}

func (q queryer) ask(name string, qtype uint16) *mdns.Msg {
	q.t.Helper()
	m := new(mdns.Msg)
	m.SetQuestion(name, qtype)
	c := &mdns.Client{Net: "udp", Timeout: 10 * time.Second} // a backstop for a server that doesn't answer
	r, _, err := c.Exchange(m, q.addr)
	if err != nil {
		q.t.Fatalf("query %s: %v", name, err)
	}
	return r
}

func answers(m *mdns.Msg) []string {
	var out []string
	for _, rr := range m.Answer {
		// Drop the owner and class, which the test knows; keep "TYPE data" and the TTL.
		out = append(out, strings.Join(strings.Fields(rr.String())[1:], " "))
	}
	return out
}

func serve(t *testing.T, e *env) queryer {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	stop, err := e.svc.ServeUDP(pc)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stop() })
	return queryer{t, pc.LocalAddr().String()}
}

// TestDNSOnEveryLoopback: "localhost" means 127.0.0.1 and ::1, and a
// resolver asks the first address it gets, so both answer, on one port.
func TestDNSOnEveryLoopback(t *testing.T) {
	e := newEnv(t)
	e.zone(t, "example", "example.com.")
	e.add(t, "example", a("www.example.com.", "192.0.2.1"))
	pcs, err := ListenUDP(context.Background(), "localhost", "0")
	if err != nil {
		t.Fatal(err)
	}
	var addrs []string
	for _, pc := range pcs {
		stop, err := e.svc.ServeUDP(pc)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { stop() })
		addrs = append(addrs, pc.LocalAddr().String())
	}
	_, port, _ := net.SplitHostPort(addrs[0])
	if want := []string{"127.0.0.1:" + port, "[::1]:" + port}; !slices.Equal(sorted(addrs), want) {
		t.Fatalf("listening on %v, want %v", addrs, want)
	}
	for _, addr := range addrs {
		if got := answers(queryer{t, addr}.ask("www.example.com.", mdns.TypeA)); len(got) != 1 || !strings.HasSuffix(got[0], "192.0.2.1") {
			t.Errorf("%s answered %v", addr, got)
		}
	}
}

func sorted(s []string) []string {
	s = slices.Clone(s)
	slices.Sort(s)
	return s
}

func TestDNSAnswersFromZoneRecords(t *testing.T) {
	e := newEnv(t)
	e.zone(t, "example", "example.com.")
	e.add(t, "example",
		a("www.example.com.", "192.0.2.1", "192.0.2.2"),
		&gdns.ResourceRecordSet{Name: "example.com.", Type: "MX", Ttl: 600, Rrdatas: []string{"10 mail.example.com.", "20 mail2.example.com."}},
		&gdns.ResourceRecordSet{Name: "example.com.", Type: "TXT", Ttl: 60, Rrdatas: []string{`"v=spf1 -all"`}},
		&gdns.ResourceRecordSet{Name: "_sip._tcp.example.com.", Type: "SRV", Ttl: 300, Rrdatas: []string{"10 5 5060 sip.example.com."}},
		&gdns.ResourceRecordSet{Name: "example.com.", Type: "CAA", Ttl: 300, Rrdatas: []string{`0 issue "letsencrypt.org"`}},
		&gdns.ResourceRecordSet{Name: "v6.example.com.", Type: "AAAA", Ttl: 300, Rrdatas: []string{"2001:db8::1"}},
		&gdns.ResourceRecordSet{Name: "app.example.com.", Type: "CNAME", Ttl: 300, Rrdatas: []string{"www.example.com."}},
		&gdns.ResourceRecordSet{Name: "ptr.example.com.", Type: "PTR", Ttl: 300, Rrdatas: []string{"www.example.com."}},
		&gdns.ResourceRecordSet{Name: "deep.sub.example.com.", Type: "A", Ttl: 300, Rrdatas: []string{"192.0.2.9"}},
		a("*.wild.example.com.", "192.0.2.77"),
	)
	q := serve(t, e)
	zone, _ := e.api.ManagedZones.Get(project, "example").Do()

	tests := []struct {
		name  string
		qtype uint16
		want  []string
	}{
		{"www.example.com.", mdns.TypeA, []string{"300 IN A 192.0.2.1", "300 IN A 192.0.2.2"}},
		{"WWW.Example.COM.", mdns.TypeA, []string{"300 IN A 192.0.2.1", "300 IN A 192.0.2.2"}},
		{"example.com.", mdns.TypeMX, []string{"600 IN MX 10 mail.example.com.", "600 IN MX 20 mail2.example.com."}},
		{"example.com.", mdns.TypeTXT, []string{`60 IN TXT "v=spf1 -all"`}},
		{"_sip._tcp.example.com.", mdns.TypeSRV, []string{"300 IN SRV 10 5 5060 sip.example.com."}},
		{"example.com.", mdns.TypeCAA, []string{`300 IN CAA 0 issue "letsencrypt.org"`}},
		{"v6.example.com.", mdns.TypeAAAA, []string{"300 IN AAAA 2001:db8::1"}},
		{"ptr.example.com.", mdns.TypePTR, []string{"300 IN PTR www.example.com."}},
		// A CNAME is followed to the address records.
		{"app.example.com.", mdns.TypeA, []string{"300 IN CNAME www.example.com.", "300 IN A 192.0.2.1", "300 IN A 192.0.2.2"}},
		{"app.example.com.", mdns.TypeCNAME, []string{"300 IN CNAME www.example.com."}},
		{"anything.wild.example.com.", mdns.TypeA, []string{"300 IN A 192.0.2.77"}},
	}
	for _, tt := range tests {
		r := q.ask(tt.name, tt.qtype)
		if r.Rcode != mdns.RcodeSuccess || !r.Authoritative {
			t.Errorf("%s %s: rcode %s, authoritative %v", tt.name, mdns.TypeToString[tt.qtype], mdns.RcodeToString[r.Rcode], r.Authoritative)
		}
		got := answers(r)
		// Multiple records in one set come back in any order.
		if len(got) != len(tt.want) || !sameElements(got, tt.want) {
			t.Errorf("%s %s: got %v, want %v", tt.name, mdns.TypeToString[tt.qtype], got, tt.want)
		}
	}

	// The answer keeps the owner name as the client wrote it.
	if r := q.ask("WWW.Example.COM.", mdns.TypeA); r.Answer[0].Header().Name != "WWW.Example.COM." {
		t.Errorf("owner: %s", r.Answer[0].Header().Name)
	}

	// The zone's own NS and SOA records are served.
	ns := q.ask("example.com.", mdns.TypeNS)
	if len(ns.Answer) != 4 || ns.Answer[0].(*mdns.NS).Ns != zone.NameServers[0] && ns.Answer[1].(*mdns.NS).Ns != zone.NameServers[0] {
		t.Errorf("NS: %v", answers(ns))
	}
	soa := q.ask("example.com.", mdns.TypeSOA)
	if len(soa.Answer) != 1 || soa.Answer[0].(*mdns.SOA).Serial != 2 {
		t.Errorf("SOA: %v", answers(soa))
	}

	// A name inside the zone that doesn't exist is NXDOMAIN, with the SOA in the authority section.
	r := q.ask("missing.example.com.", mdns.TypeA)
	if r.Rcode != mdns.RcodeNameError || !r.Authoritative || len(r.Answer) != 0 || len(r.Ns) != 1 || r.Ns[0].Header().Rrtype != mdns.TypeSOA {
		t.Errorf("NXDOMAIN: rcode %s, answers %v, authority %v", mdns.RcodeToString[r.Rcode], answers(r), r.Ns)
	}
	// A name that exists without that type is NOERROR with no answer.
	if r := q.ask("www.example.com.", mdns.TypeMX); r.Rcode != mdns.RcodeSuccess || len(r.Answer) != 0 || len(r.Ns) != 1 {
		t.Errorf("no data: rcode %s, answers %v", mdns.RcodeToString[r.Rcode], answers(r))
	}
	// So does a name with names below it.
	if r := q.ask("sub.example.com.", mdns.TypeA); r.Rcode != mdns.RcodeSuccess || len(r.Answer) != 0 {
		t.Errorf("empty non-terminal: rcode %s", mdns.RcodeToString[r.Rcode])
	}
	// A name in no zone is refused, and not authoritative.
	if r := q.ask("www.example.org.", mdns.TypeA); r.Rcode != mdns.RcodeRefused || r.Authoritative {
		t.Errorf("outside every zone: rcode %s, authoritative %v", mdns.RcodeToString[r.Rcode], r.Authoritative)
	}
	// ANY returns every record set at the name.
	if r := q.ask("example.com.", mdns.TypeANY); len(r.Answer) != 4+1+2+1+1 {
		t.Errorf("ANY: %v", answers(r))
	}
}

func sameElements(a, b []string) bool {
	count := map[string]int{}
	for _, s := range a {
		count[s]++
	}
	for _, s := range b {
		count[s]--
	}
	for _, n := range count {
		if n != 0 {
			return false
		}
	}
	return true
}

func TestDNSLongestZoneWinsAcrossProjectsAndVisibility(t *testing.T) {
	e := newEnv(t)
	e.zone(t, "parent", "example.com.")
	e.add(t, "parent", a("www.example.com.", "192.0.2.1"), a("www.sub.example.com.", "192.0.2.2"))
	// A private zone for a sub-domain, in another project.
	if _, err := e.api.ManagedZones.Create("other-project", &gdns.ManagedZone{Name: "child", DnsName: "sub.example.com.", Visibility: "private",
		PrivateVisibilityConfig: &gdns.ManagedZonePrivateVisibilityConfig{}}).Do(); err != nil {
		t.Fatal(err)
	}
	if _, err := e.api.Changes.Create("other-project", "child", &gdns.Change{Additions: []*gdns.ResourceRecordSet{a("www.sub.example.com.", "10.0.0.2")}}).Do(); err != nil {
		t.Fatal(err)
	}
	q := serve(t, e)

	if got := answers(q.ask("www.example.com.", mdns.TypeA)); len(got) != 1 || got[0] != "300 IN A 192.0.2.1" {
		t.Errorf("parent zone: %v", got)
	}
	// The child zone is the longest match for names under it, so the parent's record for the same name is hidden.
	if got := answers(q.ask("www.sub.example.com.", mdns.TypeA)); len(got) != 1 || got[0] != "300 IN A 10.0.0.2" {
		t.Errorf("child zone: %v", got)
	}
	// Names the child zone lacks are NXDOMAIN there, not answered from the parent.
	if r := q.ask("other.sub.example.com.", mdns.TypeA); r.Rcode != mdns.RcodeNameError {
		t.Errorf("rcode %s", mdns.RcodeToString[r.Rcode])
	}
}

func TestDNSFollowsChangesAndDeletes(t *testing.T) {
	e := newEnv(t)
	e.zone(t, "example", "example.com.")
	q := serve(t, e)
	if r := q.ask("www.example.com.", mdns.TypeA); r.Rcode != mdns.RcodeNameError {
		t.Fatalf("before: %s", mdns.RcodeToString[r.Rcode])
	}
	e.add(t, "example", a("www.example.com.", "192.0.2.1"))
	if got := answers(q.ask("www.example.com.", mdns.TypeA)); len(got) != 1 {
		t.Fatalf("after add: %v", got)
	}
	if _, err := e.api.ResourceRecordSets.Delete(project, "example", "www.example.com.", "A").Do(); err != nil {
		t.Fatal(err)
	}
	if r := q.ask("www.example.com.", mdns.TypeA); r.Rcode != mdns.RcodeNameError {
		t.Errorf("after delete: %s", mdns.RcodeToString[r.Rcode])
	}
	if err := e.api.ManagedZones.Delete(project, "example").Do(); err == nil {
		// The zone still has no records other than NS and SOA, so it goes; then its names are refused.
		if r := q.ask("example.com.", mdns.TypeSOA); r.Rcode != mdns.RcodeRefused {
			t.Errorf("after zone delete: %s", mdns.RcodeToString[r.Rcode])
		}
	} else {
		t.Error(err)
	}
}

func TestDNSRefusesWhatItCannotAnswer(t *testing.T) {
	e := newEnv(t)
	e.zone(t, "example", "example.com.")
	for name, m := range map[string]*mdns.Msg{
		"update opcode": func() *mdns.Msg {
			m := new(mdns.Msg)
			m.SetQuestion("example.com.", mdns.TypeA)
			m.Opcode = mdns.OpcodeUpdate
			return m
		}(),
		"no question": new(mdns.Msg),
		"chaos class": func() *mdns.Msg {
			m := new(mdns.Msg)
			m.SetQuestion("example.com.", mdns.TypeTXT)
			m.Question[0].Qclass = mdns.ClassCHAOS
			return m
		}(),
	} {
		got := e.svc.Answer(m).Rcode
		want := map[string]int{"update opcode": mdns.RcodeNotImplemented, "no question": mdns.RcodeFormatError, "chaos class": mdns.RcodeRefused}[name]
		if got != want {
			t.Errorf("%s: rcode %s, want %s", name, mdns.RcodeToString[got], mdns.RcodeToString[want])
		}
	}
}

func TestDNSCNAMELoopStops(t *testing.T) {
	e := newEnv(t)
	e.zone(t, "example", "example.com.")
	e.add(t, "example",
		&gdns.ResourceRecordSet{Name: "a.example.com.", Type: "CNAME", Ttl: 300, Rrdatas: []string{"b.example.com."}},
		&gdns.ResourceRecordSet{Name: "b.example.com.", Type: "CNAME", Ttl: 300, Rrdatas: []string{"a.example.com."}})
	m := new(mdns.Msg)
	m.SetQuestion("a.example.com.", mdns.TypeA)
	r := e.svc.Answer(m)
	if r.Rcode != mdns.RcodeServerFailure || len(r.Answer) != maxCNAMEChain {
		t.Errorf("rcode %s, %d answers", mdns.RcodeToString[r.Rcode], len(r.Answer))
	}
}

func TestDNSTruncatesLargeAnswers(t *testing.T) {
	e := newEnv(t)
	e.zone(t, "example", "example.com.")
	var data []string
	for i := range 60 {
		data = append(data, `"`+strings.Repeat("x", 40)+string(rune('a'+i%26))+`"`)
	}
	e.add(t, "example", &gdns.ResourceRecordSet{Name: "big.example.com.", Type: "TXT", Ttl: 300, Rrdatas: data})
	q := serve(t, e)
	r := q.ask("big.example.com.", mdns.TypeTXT)
	if !r.Truncated {
		t.Errorf("a %d-record answer over UDP wasn't truncated", len(r.Answer))
	}
}
