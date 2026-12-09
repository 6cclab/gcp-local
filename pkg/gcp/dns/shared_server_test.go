package dns

import "github.com/6cclab/stackyard/pkg/local/dnsserver"

const maxCNAMEChain = dnsserver.MaxCNAMEChain

// The existing Cloud DNS wildcard tests exercise the shared lookup.
func lookup(records map[rrKey]RRSet, apex, name string) (map[rrKey]dnsserver.RecordSet, bool) {
	matched, exists := dnsserver.Lookup(answerSets(records), apex, name)
	out := make(map[rrKey]dnsserver.RecordSet, len(matched))
	for key, record := range matched {
		out[rrKey{key.Name, key.Type}] = record
	}
	return out, exists
}
