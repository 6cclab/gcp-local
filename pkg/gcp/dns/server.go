package dns

import (
	"context"
	"maps"
	"net"
	"slices"

	"gcp-local/pkg/local/dnsserver"

	mdns "github.com/miekg/dns"
)

func ListenUDP(ctx context.Context, host, port string) ([]net.PacketConn, error) {
	return dnsserver.ListenUDP(ctx, host, port)
}

func (s *Service) ServeUDP(pc net.PacketConn) (func() error, error) {
	return dnsserver.ServeUDP(pc, s.Answer)
}

func (s *Service) Answer(req *mdns.Msg) *mdns.Msg {
	s.mu.Lock()
	defer s.mu.Unlock()
	return dnsserver.Answer(answerSource{s}, req)
}

type answerSource struct{ s *Service }

func answerSet(r RRSet) dnsserver.RecordSet {
	return dnsserver.RecordSet{Name: r.Name, Type: r.Type, TTL: r.TTL, Rrdatas: r.Rrdatas}
}

// findZone returns the zone with the longest dnsName that name falls in.
// Callers hold s.mu.
func (src answerSource) FindZone(name string) (dnsserver.Zone, bool) {
	s := src.s
	var best dnsserver.Zone
	for _, project := range slices.Sorted(maps.Keys(s.dbs)) {
		zones, err := listDocs(s.dbs[project], "zone", "")
		if err != nil {
			continue
		}
		for _, z := range zones {
			dnsName := str(z, "dnsName")
			if inZone(name, dnsName) && len(dnsName) > len(best.Name) {
				best = dnsserver.Zone{Owner: project, ID: str(z, "name"), Name: dnsName}
			}
		}
	}
	return best, best.ID != ""
}

func (src answerSource) ListRecordSets(z dnsserver.Zone) (map[dnsserver.Key]dnsserver.RecordSet, error) {
	records, err := loadRRSets(src.s.dbs[z.Owner], z.ID)
	if err != nil {
		return nil, err
	}
	return answerSets(records), nil
}

func answerSets(records map[rrKey]RRSet) map[dnsserver.Key]dnsserver.RecordSet {
	sets := make(map[dnsserver.Key]dnsserver.RecordSet, len(records))
	for key, record := range records {
		sets[dnsserver.Key{Name: key.name, Type: key.typ}] = answerSet(record)
	}
	return sets
}
