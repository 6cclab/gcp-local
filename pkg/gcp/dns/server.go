package dns

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"math/rand/v2"
	"net"
	"slices"
	"strings"

	"github.com/6cclab/stackyard/pkg/local/dnsserver"

	mdns "github.com/miekg/dns"
)

type Options struct {
	ClientLocation      string
	Random              func() float64 // returns a value in [0, 1)
	NetworkExists       func(string) bool
	ClientNetwork       func(net.IP) string
	LoadBalancerHealthy func(LoadBalancerTarget) bool
}

// Configure supplies the local network and health integrations.
func (s *Service) Configure(options Options) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.options = options
}

func ListenUDP(ctx context.Context, host, port string) ([]net.PacketConn, error) {
	return dnsserver.ListenUDP(ctx, host, port)
}

func (s *Service) ServeUDP(pc net.PacketConn) (func() error, error) {
	return s.serve(&mdns.Server{PacketConn: pc})
}

func (s *Service) ServeTCP(ln net.Listener) (func() error, error) {
	return s.serve(&mdns.Server{Listener: ln})
}

func (s *Service) serve(server *mdns.Server) (func() error, error) {
	started := make(chan struct{})
	server.NotifyStartedFunc = func() { close(started) }
	server.Handler = mdns.HandlerFunc(func(w mdns.ResponseWriter, req *mdns.Msg) {
		host, _, _ := net.SplitHostPort(w.RemoteAddr().String())
		resp := s.answer(req, net.ParseIP(host))
		if _, udp := w.RemoteAddr().(*net.UDPAddr); udp {
			size := 512
			if opt := req.IsEdns0(); opt != nil {
				size = min(1440, max(size, int(opt.UDPSize())))
			}
			resp.Truncate(size)
		}
		_ = w.WriteMsg(resp)
	})
	done := make(chan error, 1)
	go func() { done <- server.ActivateAndServe() }()
	select {
	case <-started:
		return func() error { err := server.Shutdown(); <-done; return err }, nil
	case err := <-done:
		return nil, err
	}
}

func (s *Service) Answer(req *mdns.Msg) *mdns.Msg { return s.answer(req, nil) }

type answerSource struct {
	s       *Service
	network string
}

func answerSet(r RRSet) dnsserver.RecordSet {
	return dnsserver.RecordSet{Name: r.Name, Type: r.Type, TTL: r.TTL, Rrdatas: r.Rrdatas}
}

func (src answerSource) find(name string, privateOnly bool) (dnsserver.Zone, doc) {
	var best dnsserver.Zone
	var selected doc
	for _, project := range slices.Sorted(maps.Keys(src.s.dbs)) {
		zones, err := listDocs(src.s.dbs[project], "zone", "")
		if err != nil {
			continue
		}
		for _, z := range zones {
			private := str(z, "visibility") == "private"
			if private && !networkMatches(object(z, "privateVisibilityConfig"), src.network) || !private && privateOnly {
				continue
			}
			dnsName := str(z, "dnsName")
			bestPrivate := str(selected, "visibility") == "private"
			if !inZone(name, dnsName) || (best.ID != "" && (bestPrivate && !private || bestPrivate == private && len(dnsName) <= len(best.Name))) {
				continue
			}
			best = dnsserver.Zone{Owner: project, ID: str(z, "name"), Name: dnsName}
			selected = z
		}
	}
	return best, selected
}

func (src answerSource) FindZone(name string) (dnsserver.Zone, bool) {
	z, _ := src.find(name, false)
	return z, z.ID != ""
}

func (src answerSource) ListRecordSets(z dnsserver.Zone) (map[dnsserver.Key]dnsserver.RecordSet, error) {
	db := src.s.dbs[z.Owner]
	records, err := loadRRSets(db, z.ID)
	if err != nil {
		return nil, err
	}
	sets := answerSets(records)
	for key, record := range records {
		if len(record.RoutingPolicy) == 0 {
			continue
		}
		var p routingPolicy
		if err := json.Unmarshal(record.RoutingPolicy, &p); err != nil {
			return nil, err
		}
		set := answerSet(record)
		set.Select = func() dnsserver.RecordSet {
			location := src.s.options.ClientLocation
			if location == "" {
				location = "us-central1"
			}
			draw := src.s.options.Random
			if draw == nil {
				draw = rand.Float64
			}
			set := answerSet(record)
			healthy := src.s.options.LoadBalancerHealthy
			set.Rrdatas = p.selectData(location, draw(), func(target LoadBalancerTarget) bool {
				if target.Project == "" {
					target.Project = z.Owner
				}
				return healthy != nil && healthy(target)
			})
			return set
		}
		sets[dnsserver.Key{Name: key.name, Type: key.typ}] = set
	}
	zone, err := getDoc(db, "zone", "", z.ID)
	if err != nil {
		return nil, err
	}
	keys, err := storedKeys(db, zone)
	if err != nil {
		return nil, err
	}
	if len(keys) > 0 {
		set := dnsserver.RecordSet{Name: z.Name, Type: "DNSKEY", TTL: 300}
		for _, key := range keys {
			flags, algorithm := mdns.ZONE, uint8(mdns.RSASHA256)
			if str(key, "keyType") == "keySigning" {
				flags |= mdns.SEP
			}
			if str(key, "algorithm") == "ecdsap256sha256" {
				algorithm = mdns.ECDSAP256SHA256
			}
			set.Rrdatas = append(set.Rrdatas, fmt.Sprintf("%d 3 %d %s", flags, algorithm, str(key, "publicKey")))
		}
		sets[dnsserver.Key{Name: z.Name, Type: "DNSKEY"}] = set
		if str(object(zone, "dnssecConfig"), "nonExistence") != "nsec" {
			sets[dnsserver.Key{Name: z.Name, Type: "NSEC3PARAM"}] = dnsserver.RecordSet{Name: z.Name, Type: "NSEC3PARAM", TTL: 300, Rrdatas: []string{"1 0 0 -"}}
		}
	}
	return sets, nil
}

func answerSets(records map[rrKey]RRSet) map[dnsserver.Key]dnsserver.RecordSet {
	sets := make(map[dnsserver.Key]dnsserver.RecordSet, len(records))
	for key, record := range records {
		sets[dnsserver.Key{Name: key.name, Type: key.typ}] = answerSet(record)
	}
	return sets
}

func (s *Service) answer(req *mdns.Msg, ip net.IP) *mdns.Msg {
	s.mu.Lock()
	defer s.mu.Unlock()
	src := answerSource{s: s}
	if ip != nil && !ip.IsLoopback() && s.options.ClientNetwork != nil {
		src.network = networkID(s.options.ClientNetwork(ip))
	}
	if req.Opcode != mdns.OpcodeQuery || len(req.Question) != 1 {
		return dnsserver.Answer(src, req)
	}
	q := req.Question[0]
	if q.Qclass != mdns.ClassINET && q.Qclass != mdns.ClassANY {
		return dnsserver.Answer(src, req)
	}
	name := strings.ToLower(q.Name)
	if q.Qtype == mdns.TypeAXFR || q.Qtype == mdns.TypeIXFR {
		return replyCode(req, mdns.RcodeRefused)
	}
	seen := map[dnsserver.Zone]bool{}
	for {
		policies := src.policies("policy")
		for _, p := range policies {
			if targets := upstreams(object(p.doc, "alternativeNameServerConfig")); len(targets) != 0 {
				return s.forward(req, targets)
			}
		}
		if answer := src.responsePolicy(req, name); answer != nil {
			return answer
		}
		z, zone := src.find(name, len(seen) != 0)
		if zone == nil {
			for _, p := range policies {
				if enabled, _ := p.doc["enableInboundForwarding"].(bool); enabled && req.RecursionDesired {
					return s.forward(req, hostResolvers())
				}
			}
			return replyCode(req, mdns.RcodeRefused)
		}
		if seen[z] {
			return replyCode(req, mdns.RcodeServerFailure)
		}
		if config := object(zone, "peeringConfig"); config != nil {
			seen[z] = true
			src.network = networkID(str(object(config, "targetNetwork"), "networkUrl"))
			if src.network == "" {
				return replyCode(req, mdns.RcodeServerFailure)
			}
			continue
		}
		if config := object(zone, "forwardingConfig"); config != nil {
			return s.forward(req, upstreams(config))
		}
		return src.authoritative(req, z, zone, name)
	}
}

func (src answerSource) authoritative(req *mdns.Msg, z dnsserver.Zone, zone doc, name string) *mdns.Msg {
	sets, err := src.ListRecordSets(z)
	if err != nil {
		return replyCode(req, mdns.RcodeServerFailure)
	}
	opt := req.IsEdns0()
	do := opt != nil && opt.Do()
	signed := str(object(zone, "dnssecConfig"), "state") == "on"
	cut := delegation(z.Name, name, sets)
	parentDS := req.Question[0].Qtype == mdns.TypeDS && name == cut.Name
	if cut.Name != "" && !parentDS {
		resp := referral(req, z.Name, name, sets)
		if do && signed {
			resp.SetEdns0(opt.UDPSize(), true)
			keys, err := zoneKeys(src.s.dbs[z.Owner], zone)
			if err != nil {
				return replyCode(req, mdns.RcodeServerFailure)
			}
			records, _ := dnsserver.ParseRecords(sets[dnsserver.Key{Name: cut.Name, Type: "DS"}], false)
			if len(records) == 0 {
				records = denial(z.Name, cut.Name, sets, str(object(zone, "dnssecConfig"), "nonExistence") != "nsec")
			}
			signedRecords, err := signRecords(records, z.Name, sets, keys, src.s.now())
			if err != nil {
				return replyCode(req, mdns.RcodeServerFailure)
			}
			resp.Ns = append(resp.Ns, signedRecords...)
		}
		return resp
	}
	resp := dnsserver.Answer(initialZone{answerSource: src, zone: z, sets: sets, name: name, signed: signed && do}, req)
	if do {
		resp.SetEdns0(opt.UDPSize(), true)
		if signed {
			if err := src.signResponse(resp, z, zone, sets, name); err != nil {
				return replyCode(req, mdns.RcodeServerFailure)
			}
		}
	}
	return resp
}

type initialZone struct {
	answerSource
	zone   dnsserver.Zone
	sets   map[dnsserver.Key]dnsserver.RecordSet
	name   string
	signed bool
}

func (i initialZone) FindZone(name string) (dnsserver.Zone, bool) {
	if name == i.name {
		return i.zone, true
	}
	z, ok := i.answerSource.FindZone(name)
	if !ok || (i.signed && z != i.zone) || (z == i.zone && delegation(i.zone.Name, name, i.sets).Name != "") {
		return dnsserver.Zone{}, false
	}
	return z, true
}
func (i initialZone) ListRecordSets(z dnsserver.Zone) (map[dnsserver.Key]dnsserver.RecordSet, error) {
	if z == i.zone {
		return i.sets, nil
	}
	return i.answerSource.ListRecordSets(z)
}

func delegation(apex, name string, sets map[dnsserver.Key]dnsserver.RecordSet) dnsserver.RecordSet {
	var cut dnsserver.RecordSet
	for key, set := range sets {
		if key.Type == "NS" && key.Name != apex && inZone(name, key.Name) && (cut.Name == "" || len(key.Name) < len(cut.Name)) {
			cut = set
		}
	}
	return cut
}

func referral(req *mdns.Msg, apex, name string, sets map[dnsserver.Key]dnsserver.RecordSet) *mdns.Msg {
	cut := delegation(apex, name, sets)
	if cut.Name == "" {
		return nil
	}
	resp := replyCode(req, mdns.RcodeSuccess)
	resp.Ns, _ = dnsserver.ParseRecords(cut, false)
	seen := map[string]bool{}
	for _, record := range resp.Ns {
		target := strings.ToLower(record.(*mdns.NS).Ns)
		if !inZone(target, apex) || seen[target] {
			continue
		}
		seen[target] = true
		for _, typ := range []string{"A", "AAAA"} {
			glue, _ := dnsserver.ParseRecords(sets[dnsserver.Key{Name: target, Type: typ}], false)
			resp.Extra = append(resp.Extra, glue...)
		}
	}
	return resp
}

func replyCode(req *mdns.Msg, code int) *mdns.Msg {
	resp := new(mdns.Msg)
	resp.SetRcode(req, code)
	return resp
}

type storedPolicy struct {
	db  *sql.DB
	doc doc
}

func (src answerSource) policies(kind string) []storedPolicy {
	var out []storedPolicy
	for _, project := range slices.Sorted(maps.Keys(src.s.dbs)) {
		db := src.s.dbs[project]
		policies, _ := listDocs(db, kind, "")
		for _, p := range policies {
			if networkMatches(p, src.network) {
				out = append(out, storedPolicy{db, p})
			}
		}
	}
	return out
}
