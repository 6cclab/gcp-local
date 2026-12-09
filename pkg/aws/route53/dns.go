package route53

import (
	"cmp"
	"maps"
	"net"
	"slices"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/local/dnsserver"

	"github.com/miekg/dns"
)

func (s *Service) ServeUDP(pc net.PacketConn) (func() error, error) {
	return dnsserver.ServeUDP(pc, s.Answer)
}

func (s *Service) Answer(query *dns.Msg) *dns.Msg {
	s.mu.Lock()
	defer s.mu.Unlock()
	source := &answerSource{s: s, accounts: map[string]*accountState{}}
	return dnsserver.Answer(source, query)
}

type answerSource struct {
	s        *Service
	accounts map[string]*accountState
}

func (a *answerSource) FindZone(name string) (dnsserver.Zone, bool) {
	if len(a.accounts) == 0 {
		accounts, _ := awslocal.ListAccounts(a.s.stateDir)
		for _, account := range accounts {
			db, err := a.s.dbs.For(account)
			if err != nil {
				continue
			}
			state, err := readState(db)
			if err == nil {
				a.accounts[account] = state
			}
		}
	}
	var best dnsserver.Zone
	for _, account := range slices.Sorted(maps.Keys(a.accounts)) {
		state := a.accounts[account]
		for _, id := range slices.Sorted(maps.Keys(state.Zones)) {
			z := state.Zones[id].Zone
			if !z.Config.PrivateZone && len(z.Name) > len(best.Name) && dnsserver.InZone(name, z.Name) {
				best = dnsserver.Zone{Owner: account, ID: id, Name: z.Name}
			}
		}
	}
	return best, best.ID != ""
}

func (a *answerSource) ListRecordSets(zone dnsserver.Zone) (map[dnsserver.Key]dnsserver.RecordSet, error) {
	state := a.accounts[zone.Owner]
	groups := map[dnsserver.Key][]ResourceRecordSet{}
	for _, r := range state.Zones[zone.ID].Records {
		key := dnsserver.Key{Name: r.Name, Type: r.Type}
		groups[key] = append(groups[key], r)
	}
	result := make(map[dnsserver.Key]dnsserver.RecordSet, len(groups))
	resolved := map[dnsserver.Key]dnsserver.RecordSet{}
	active := map[dnsserver.Key]bool{}
	// Alias health is evaluated independently of the fallback answer selection.
	// An unhealthy target can still produce a fallback answer.
	var isHealthy func(ResourceRecordSet) bool
	visiting := map[dnsserver.Key]bool{}
	isHealthy = func(r ResourceRecordSet) bool {
		if r.HealthCheckId != "" && !healthy(state, shortID(r.HealthCheckId), nil) {
			return false
		}
		target := r.AliasTarget
		if target == nil || !target.EvaluateTargetHealth {
			return true
		}
		if shortID(target.HostedZoneId) != zone.ID {
			return a.s.resolveAlias != nil && len(a.s.resolveAlias(zone.Owner, *target, r.Type)) > 0
		}
		key := dnsserver.Key{Name: target.DNSName, Type: r.Type}
		if visiting[key] {
			return false
		}
		visiting[key] = true
		defer delete(visiting, key)
		return slices.ContainsFunc(groups[key], isHealthy)
	}
	var resolve func(dnsserver.Key) dnsserver.RecordSet
	resolve = func(k dnsserver.Key) dnsserver.RecordSet {
		if out, ok := resolved[k]; ok {
			return out
		}
		out := dnsserver.RecordSet{Name: k.Name, Type: k.Type}
		if active[k] {
			return out
		}
		active[k] = true
		defer delete(active, k)
		records := groups[k]
		slices.SortFunc(records, func(a, b ResourceRecordSet) int { return cmp.Compare(a.SetIdentifier, b.SetIdentifier) })
		for _, r := range selectRecords(records, a.s.region, isHealthy, a.s.random) {
			set := dnsRecord(r)
			if target := r.AliasTarget; target != nil {
				switch {
				case shortID(target.HostedZoneId) == zone.ID:
					set = resolve(dnsserver.Key{Name: target.DNSName, Type: r.Type})
				case a.s.resolveAlias != nil:
					set.TTL = 60
					set.Rrdatas = a.s.resolveAlias(zone.Owner, *target, r.Type)
				}
			}
			if len(set.Rrdatas) > 0 {
				if len(out.Rrdatas) == 0 || set.TTL < out.TTL {
					out.TTL = set.TTL
				}
				out.Rrdatas = append(out.Rrdatas, set.Rrdatas...)
			}
		}
		resolved[k] = out
		return out
	}
	for k := range groups {
		result[k] = dnsserver.RecordSet{Name: k.Name, Type: k.Type, Select: func() dnsserver.RecordSet { return resolve(k) }}
	}

	return result, nil
}

// selectRecords chooses records from a single name/type group. The callbacks
// supply the health snapshot and the weighted draw.
func selectRecords(records []ResourceRecordSet, region string, healthy func(ResourceRecordSet) bool, draw func(int64) int64) []ResourceRecordSet {
	if len(records) == 0 {
		return nil
	}
	p := policy(records[0])
	if p == "failover" {
		var primary, secondary *ResourceRecordSet
		for i := range records {
			switch records[i].Failover {
			case "PRIMARY":
				primary = &records[i]
			case "SECONDARY":
				secondary = &records[i]
			}
		}
		if primary != nil && (healthy(*primary) || secondary == nil || !healthy(*secondary)) {
			return []ResourceRecordSet{*primary}
		}
		if secondary != nil {
			return []ResourceRecordSet{*secondary}
		}
		return nil
	}
	if p == "geolocation" {
		for _, r := range records {
			if r.GeoLocation != nil && r.GeoLocation.CountryCode == "*" {
				return []ResourceRecordSet{r}
			}
		}
		return nil
	}
	live := make([]ResourceRecordSet, 0, len(records))
	for _, r := range records {
		if healthy(r) {
			live = append(live, r)
		}
	}
	if len(live) == 0 {
		live = records
	}
	switch p {
	case "weighted":
		var total int64
		for _, r := range live {
			total += *r.Weight
		}
		if total == 0 {
			return live[draw(int64(len(live))):][:1]
		}
		pick := draw(total)
		for _, r := range live {
			pick -= *r.Weight
			if pick < 0 {
				return []ResourceRecordSet{r}
			}
		}
	case "latency":
		for _, r := range live {
			if r.Region == region {
				return []ResourceRecordSet{r}
			}
		}
		return live[:1]
	case "multivalue":
		return live[:min(len(live), 8)]
	case "simple":
		return live[:1]
	}
	return nil
}

// HasCNAME checks the most specific public hosted zone in an account.
func (s *Service) HasCNAME(account, name, value string) bool {
	db, err := s.dbs.For(account)
	if err != nil {
		return false
	}
	state, err := readState(db)
	if err != nil {
		return false
	}
	name, value = fqdn(name), fqdn(value)
	var best *zoneState
	for _, id := range slices.Sorted(maps.Keys(state.Zones)) {
		zone := state.Zones[id]
		if !zone.Zone.Config.PrivateZone && dnsserver.InZone(name, zone.Zone.Name) &&
			(best == nil || len(zone.Zone.Name) > len(best.Zone.Name)) {
			best = zone
		}
	}
	if best != nil {
		for _, record := range best.Records {
			if record.Name == name && record.Type == "CNAME" {
				for _, rr := range record.ResourceRecords {
					if fqdn(rr.Value) == value {
						return true
					}
				}
			}
		}
	}
	return false
}
