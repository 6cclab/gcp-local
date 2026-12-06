package dns

import (
	"encoding/json"
	"net"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	mdns "github.com/miekg/dns"
	gdns "google.golang.org/api/dns/v1"
)

const (
	networkA = "projects/my-project/global/networks/a"
	networkB = "projects/my-project/global/networks/b"
)

func TestRoutingChoices(t *testing.T) {
	items := []routingItem{{Weight: 2, Rrdatas: []string{"first"}}, {Weight: 8, Rrdatas: []string{"second"}}}
	for _, tc := range []struct {
		draw float64
		want string
	}{{0, "first"}, {.19, "first"}, {.2, "second"}, {.99, "second"}} {
		if got := weighted(items, tc.draw); !slices.Equal(got, []string{tc.want}) {
			t.Errorf("draw %v: %v", tc.draw, got)
		}
	}
	var p routingPolicy
	if err := json.Unmarshal([]byte(failoverJSON), &p); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		healthy bool
		draw    float64
		want    string
	}{
		{true, .5, "10.0.0.10"}, {true, .1, "192.0.2.21"}, {false, .5, "192.0.2.21"},
	} {
		got := p.selectData("us-central1", tc.draw, func(LoadBalancerTarget) bool { return tc.healthy })
		if !slices.Equal(got, []string{tc.want}) {
			t.Errorf("%+v: %v", tc, got)
		}
	}
}

const failoverJSON = `{"primaryBackup":{"primaryTargets":{"internalLoadBalancers":[{"ipAddress":"10.0.0.10","region":"us-central1"}]},"trickleTraffic":0.2,"backupGeoTargets":{"items":[{"location":"us-east1","rrdatas":["192.0.2.22"]},{"location":"us-central1","rrdatas":["192.0.2.21"]}]}}}`

func TestDNSFailover(t *testing.T) {
	e := newEnv(t)
	e.zone(t, "example", "example.com.")
	window := e.clock.Now().Add(time.Second)
	e.svc.Configure(Options{
		Random: func() float64 { return .8 },
		LoadBalancerHealthy: func(target LoadBalancerTarget) bool {
			return target.Project == project && target.IPAddress == "10.0.0.10" && e.clock.Now().Before(window)
		},
	})
	r := &gdns.ResourceRecordSet{Name: "failover.example.com.", Type: "A", Ttl: 60}
	if err := json.Unmarshal([]byte(failoverJSON), &r.RoutingPolicy); err != nil {
		t.Fatal(err)
	}
	e.add(t, "example", r)
	q := serve(t, e)
	if got := answers(q.ask(r.Name, mdns.TypeA)); !slices.Equal(got, []string{"60 IN A 10.0.0.10"}) {
		t.Fatalf("primary: %v", got)
	}
	e.clock.mu.Lock()
	e.clock.t = window
	e.clock.mu.Unlock()
	if got := answers(q.ask(r.Name, mdns.TypeA)); !slices.Equal(got, []string{"60 IN A 192.0.2.21"}) {
		t.Fatalf("backup: %v", got)
	}
}

func TestReferral(t *testing.T) {
	const apex, cut, target = "example.com.", "child.example.com.", "ns.child.example.com."
	sets := answerSets(map[rrKey]RRSet{
		{cut, "NS"}:             rs(cut, "NS", 300, target, "ns.other.test."),
		{target, "A"}:           rs(target, "A", 300, "192.0.2.42"),
		{"ns.other.test.", "A"}: rs("ns.other.test.", "A", 300, "192.0.2.43"),
	})
	for _, name := range []string{cut, "www." + cut} {
		req := new(mdns.Msg).SetQuestion(name, mdns.TypeA)
		got := referral(req, apex, name, sets)
		if got == nil || got.Authoritative || len(got.Answer) != 0 || len(got.Ns) != 2 || len(got.Extra) != 1 || got.Extra[0].Header().Name != target {
			t.Fatalf("referral: %v", got)
		}
	}
	if resp := referral(new(mdns.Msg).SetQuestion(apex, mdns.TypeNS), apex, apex, sets); resp != nil {
		t.Fatalf("apex referral: %v", resp)
	}
	e := newEnv(t)
	e.zone(t, "example", apex)
	e.add(t, "example", &gdns.ResourceRecordSet{Name: cut, Type: "NS", Ttl: 300, Rrdatas: []string{target}}, a(target, "192.0.2.42"))
	if got := serve(t, e).ask("www."+cut, mdns.TypeA); got.Authoritative || len(got.Answer) != 0 || len(got.Ns) != 1 || len(got.Extra) != 1 {
		t.Fatalf("wire referral: %v", got)
	}
}

func TestDNSSECOverSharedTCP(t *testing.T) {
	e := newEnv(t)
	zone := &gdns.ManagedZone{Name: "signed", DnsName: "signed.example.", DnssecConfig: &gdns.ManagedZoneDnsSecConfig{
		State: "on", NonExistence: "nsec3",
		DefaultKeySpecs: []*gdns.DnsKeySpec{{KeyType: "keySigning", Algorithm: "ecdsap256sha256"}, {KeyType: "zoneSigning", Algorithm: "rsasha256", KeyLength: 1024}},
	}}
	if _, err := e.api.ManagedZones.Create(project, zone).Do(); err != nil {
		t.Fatal(err)
	}
	e.add(t, "signed", a("a.signed.example.", "192.0.2.1"), a("*.wild.signed.example.", "192.0.2.2"))
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	httpListener, tcpListener := ShareTCP(ln)
	api := &http.Server{Handler: e.svc.Handler()}
	go api.Serve(httpListener)
	t.Cleanup(func() { _ = api.Close() })
	stop, err := e.svc.ServeTCP(tcpListener)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stop() })
	resp, err := http.Get("http://" + ln.Addr().String() + "/dns/v1/projects/" + project)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("HTTP on DNS port: %d", resp.StatusCode)
	}
	ask := func(name string, typ uint16, dnssec bool) *mdns.Msg {
		t.Helper()
		req := new(mdns.Msg).SetQuestion(name, typ)
		if dnssec {
			req.SetEdns0(1232, true)
		}
		answer, _, err := (&mdns.Client{Net: "tcp", Timeout: 2 * time.Second}).Exchange(req, ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		return answer
	}
	keys := map[uint16]*mdns.DNSKEY{}
	for _, rr := range ask(zone.DnsName, mdns.TypeDNSKEY, false).Answer {
		key := rr.(*mdns.DNSKEY)
		keys[key.KeyTag()] = key
	}
	if len(keys) != 2 {
		t.Fatalf("keys: %v", keys)
	}
	for _, name := range []string{"A.SIGNED.EXAMPLE.", "test.wild.signed.example."} {
		answer := ask(name, mdns.TypeA, true)
		if len(answer.Answer) != 2 {
			t.Fatalf("signed answer: %v", answer)
		}
		sig := answer.Answer[1].(*mdns.RRSIG)
		if err := sig.Verify(keys[sig.KeyTag], answer.Answer[:1]); err != nil {
			t.Fatal(err)
		}
	}
	negative := ask("x.signed.example.", mdns.TypeA, true)
	if negative.Rcode != mdns.RcodeNameError || !slices.ContainsFunc(negative.Ns, func(rr mdns.RR) bool { return rr.Header().Rrtype == mdns.TypeNSEC3 }) {
		t.Fatalf("denial: %v", negative)
	}
	list, err := e.api.DnsKeys.List(project, zone.Name).Do()
	if err != nil || len(list.DnsKeys) != 2 {
		t.Fatalf("list keys: %v %v", list, err)
	}
	reopened, err := Open(e.dir, e.clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	for _, rr := range reopened.Answer(new(mdns.Msg).SetQuestion(zone.DnsName, mdns.TypeDNSKEY)).Answer {
		key := rr.(*mdns.DNSKEY)
		if keys[key.KeyTag()] == nil {
			t.Fatalf("key changed: %s", key)
		}
	}
	for _, dk := range list.DnsKeys {
		key, err := e.api.DnsKeys.Get(project, zone.Name, dk.Id).Do()
		if err != nil || key.PublicKey != dk.PublicKey || len(key.Digests) == 0 || !strings.EqualFold(key.Digests[0].Digest, keys[uint16(key.KeyTag)].ToDS(mdns.SHA256).Digest) {
			t.Fatalf("DNS key metadata: %v %v", key, err)
		}
	}
	zone.DnssecConfig.NonExistence = "nsec"
	if _, err := e.api.ManagedZones.Patch(project, zone.Name, zone).Do(); err != nil {
		t.Fatal(err)
	}
	nodata := ask("a.signed.example.", mdns.TypeAAAA, true)
	if nodata.Rcode != mdns.RcodeSuccess || len(nodata.Answer) != 0 {
		t.Fatalf("NODATA: %v", nodata)
	}
	nsec := slices.IndexFunc(nodata.Ns, func(rr mdns.RR) bool { return rr.Header().Rrtype == mdns.TypeNSEC })
	if nsec < 0 {
		t.Fatalf("NSEC proof: %v", nodata)
	}
	var verified bool
	for _, rr := range nodata.Ns {
		if sig, ok := rr.(*mdns.RRSIG); ok && sig.TypeCovered == mdns.TypeNSEC {
			if err := sig.Verify(keys[sig.KeyTag], nodata.Ns[nsec:nsec+1]); err != nil {
				t.Fatal(err)
			}
			verified = true
		}
	}
	if !verified {
		t.Fatalf("unsigned NSEC proof: %v", nodata)
	}
	if got := ask(zone.DnsName, mdns.TypeAXFR, false); got.Rcode != mdns.RcodeRefused {
		t.Fatalf("AXFR: %v", got)
	}
}

func TestDNSForwardingAndPolicy(t *testing.T) {
	e := newEnv(t)
	e.zone(t, "example", "example.com.")
	e.add(t, "example", a("www.example.com.", "192.0.2.1"))
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	pc, err := net.ListenPacket("udp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	handler := mdns.HandlerFunc(func(w mdns.ResponseWriter, q *mdns.Msg) {
		r := new(mdns.Msg).SetReply(q)
		if _, udp := w.RemoteAddr().(*net.UDPAddr); udp && strings.HasPrefix(q.Question[0].Name, "tcp.") {
			r.Truncated = true
		} else {
			r.Answer = []mdns.RR{&mdns.A{Hdr: mdns.RR_Header{Name: q.Question[0].Name, Rrtype: mdns.TypeA, Class: mdns.ClassINET, Ttl: 30}, A: net.IPv4(192, 0, 2, 53)}}
		}
		_ = w.WriteMsg(r)
	})
	for _, server := range []*mdns.Server{{Listener: ln}, {PacketConn: pc}} {
		started := make(chan struct{})
		server.Handler = handler
		server.NotifyStartedFunc = func() { close(started) }
		go server.ActivateAndServe()
		<-started
		t.Cleanup(func() { _ = server.Shutdown() })
	}
	_, err = e.api.ManagedZones.Create(project, &gdns.ManagedZone{Name: "forwarded", DnsName: "forwarded.example.", Visibility: "private",
		ForwardingConfig: &gdns.ManagedZoneForwardingConfig{TargetNameServers: []*gdns.ManagedZoneForwardingConfigNameServerTarget{{Ipv4Address: ln.Addr().String()}}}}).Do()
	if err != nil {
		t.Fatal(err)
	}
	q := serve(t, e)
	for _, name := range []string{"udp.forwarded.example.", "tcp.forwarded.example."} {
		if got := answers(q.ask(name, mdns.TypeA)); !slices.Equal(got, []string{"30 IN A 192.0.2.53"}) {
			t.Fatalf("forwarded: %v", got)
		}
	}
	if _, err := e.api.ResponsePolicies.Create(project, &gdns.ResponsePolicy{ResponsePolicyName: "override"}).Do(); err != nil {
		t.Fatal(err)
	}
	for _, rule := range []*gdns.ResponsePolicyRule{
		{RuleName: "override-www", DnsName: "www.example.com.", LocalData: &gdns.ResponsePolicyRuleLocalData{LocalDatas: []*gdns.ResourceRecordSet{a("www.example.com.", "192.0.2.99")}}},
		{RuleName: "deny-rest", DnsName: "*.example.com.", LocalData: &gdns.ResponsePolicyRuleLocalData{}},
		{RuleName: "bypass", DnsName: "skip.example.com.", Behavior: "bypassResponsePolicy"},
	} {
		if _, err := e.api.ResponsePolicyRules.Create(project, "override", rule).Do(); err != nil {
			t.Fatal(err)
		}
	}
	e.add(t, "example", a("skip.example.com.", "192.0.2.2"))
	if got := answers(q.ask("www.example.com.", mdns.TypeA)); !slices.Equal(got, []string{"300 IN A 192.0.2.99"}) {
		t.Fatalf("override: %v", got)
	}
	if got := q.ask("deny.example.com.", mdns.TypeA); got.Rcode != mdns.RcodeNameError || got.Authoritative {
		t.Fatalf("policy block: %v", got)
	}
	if got := q.ask("skip.example.com.", mdns.TypeA); len(got.Answer) != 1 || !got.Authoritative {
		t.Fatalf("policy bypass: %v", got)
	}
	_, err = e.api.Policies.Create(project, &gdns.Policy{Name: "outbound", AlternativeNameServerConfig: &gdns.PolicyAlternativeNameServerConfig{
		TargetNameServers: []*gdns.PolicyAlternativeNameServerConfigTargetNameServer{{Ipv4Address: ln.Addr().String()}},
	}}).Do()
	if err != nil {
		t.Fatal(err)
	}
	if got := answers(q.ask("www.example.com.", mdns.TypeA)); !slices.Equal(got, []string{"30 IN A 192.0.2.53"}) {
		t.Fatalf("outbound policy: %v", got)
	}
}

func TestResponseRuleMatching(t *testing.T) {
	rules := []doc{{"dnsName": "*.example."}, {"dnsName": "*.deep.example."}, {"dnsName": "skip.deep.example.", "behavior": "bypassResponsePolicy"}}
	for query, want := range map[string]string{
		"x.example.": "*.example.", "a.b.deep.example.": "*.deep.example.",
		"skip.deep.example.": "skip.deep.example.", "example.": "", "badexample.": "",
	} {
		if got := str(selectRule(rules, query), "dnsName"); got != want {
			t.Errorf("%s: %q, want %q", query, got, want)
		}
	}
}

func TestDNSPrivateNetworkPeering(t *testing.T) {
	e := newEnv(t)
	e.svc.Configure(Options{
		NetworkExists: func(link string) bool { return networkID(link) == networkA || networkID(link) == networkB },
		ClientNetwork: func(ip net.IP) string {
			if ip.String() == "192.0.2.1" {
				return networkA
			}
			return networkB
		},
	})
	_, err := e.api.Policies.Create(project, &gdns.Policy{Name: "bad-policy",
		Networks: []*gdns.PolicyNetwork{{NetworkUrl: "missing"}},
	}).Do()
	wantCode(t, err, http.StatusBadRequest, "does not exist")
	_, err = e.api.ResponsePolicies.Create(project, &gdns.ResponsePolicy{ResponsePolicyName: "bad-policy",
		Networks: []*gdns.ResponsePolicyNetwork{{NetworkUrl: "missing"}},
	}).Do()
	wantCode(t, err, http.StatusBadRequest, "does not exist")
	create := func(name, suffix, network, peer string) error {
		z := &gdns.ManagedZone{Name: name, DnsName: suffix, Visibility: "private",
			PrivateVisibilityConfig: &gdns.ManagedZonePrivateVisibilityConfig{
				Networks: []*gdns.ManagedZonePrivateVisibilityConfigNetwork{{NetworkUrl: network}},
			},
		}
		if peer != "" {
			z.PeeringConfig = &gdns.ManagedZonePeeringConfig{TargetNetwork: &gdns.ManagedZonePeeringConfigTargetNetwork{NetworkUrl: peer}}
		}
		_, err := e.api.ManagedZones.Create(project, z).Do()
		return err
	}
	wantCode(t, create("invalid", "invalid.test.", "missing", ""), http.StatusBadRequest, "does not exist")
	if err := create("producer", "producer.test.", "https://www.googleapis.com/compute/v1/"+networkB, ""); err != nil {
		t.Fatal(err)
	}
	if err := create("consumer", "peer.producer.test.", networkA, networkB); err != nil {
		t.Fatal(err)
	}
	e.add(t, "producer", a("a.producer.test.", "192.0.2.4"), a("a.peer.producer.test.", "192.0.2.5"))
	for _, tc := range []struct {
		ip, name string
		code     int
	}{
		{"192.0.2.1", "a.producer.test.", mdns.RcodeRefused},
		{"192.0.2.1", "a.peer.producer.test.", mdns.RcodeSuccess},
		{"192.0.2.2", "a.producer.test.", mdns.RcodeSuccess},
		{"127.0.0.1", "a.producer.test.", mdns.RcodeSuccess},
	} {
		r := e.svc.answer(new(mdns.Msg).SetQuestion(tc.name, mdns.TypeA), net.ParseIP(tc.ip))
		if r.Rcode != tc.code || (tc.code == mdns.RcodeSuccess && len(r.Answer) != 1) {
			t.Fatalf("%+v: %v", tc, r)
		}
	}
}

func TestDNSQuota(t *testing.T) {
	ch := &Change{Additions: []RRSet{{Rrdatas: []string{strings.Repeat("x", quotas["totalRrdataSizePerChange"])}}}}
	if err := checkChangeQuota(ch); err != nil {
		t.Fatal(err)
	}
	ch.Deletions = []RRSet{{Rrdatas: []string{"x"}}}
	if err, ok := checkChangeQuota(ch).(*apiError); !ok || err.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("quota: %v", err)
	}
	e := newEnv(t)
	project, err := e.api.Projects.Get(project).Do()
	if err != nil || project.Quota == nil || project.Quota.ManagedZones != 10000 {
		t.Fatalf("project quotas: %v %v", project, err)
	}
}
