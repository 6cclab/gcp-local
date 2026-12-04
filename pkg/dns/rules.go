package dns

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"

	mdns "github.com/miekg/dns"
)

// ---- Errors ----

// apiError is an error the API returns, in Google's JSON error format.
type apiError struct {
	Code    int
	Reason  string
	Message string
}

func (e *apiError) Error() string { return fmt.Sprintf("%d %s: %s", e.Code, e.Reason, e.Message) }

func badRequest(format string, args ...any) error {
	return &apiError{http.StatusBadRequest, "invalid", fmt.Sprintf(format, args...)}
}

func notFound(format string, args ...any) error {
	return &apiError{http.StatusNotFound, "notFound", fmt.Sprintf(format, args...)}
}

func alreadyExists(format string, args ...any) error {
	return &apiError{http.StatusConflict, "alreadyExists", fmt.Sprintf(format, args...)}
}

func notEmpty(format string, args ...any) error {
	return &apiError{http.StatusBadRequest, "containerNotEmpty", fmt.Sprintf(format, args...)}
}

func notImplemented(format string, args ...any) error {
	return &apiError{http.StatusNotImplemented, "unimplemented", fmt.Sprintf(format, args...)}
}

func invalidValue(field, value string) error {
	return badRequest("Invalid value for '%s': '%s'", field, value)
}

// ---- Names ----

// resourceName is the rule for managed zone, policy and response policy names.
var resourceName = regexp.MustCompile(`^[a-z]([-a-z0-9]{0,61}[a-z0-9])?$`)

// domainName is a fully qualified name: labels of letters, digits, hyphens and
// underscores (or a "*" for a wildcard), each followed by a dot.
var domainName = regexp.MustCompile(`^([a-z0-9_*-]+\.)+$`)

// normalizeDomain checks a fully qualified domain name (it must end with a
// dot) and lowercases it.
func normalizeDomain(name string) (string, bool) {
	name = strings.ToLower(name)
	if name != "." && !domainName.MatchString(name) {
		return "", false
	}
	if _, ok := mdns.IsDomainName(name); !ok {
		return "", false
	}
	return name, true
}

// inZone reports whether name is the zone's apex or below it.
func inZone(name, zone string) bool {
	if zone == "." {
		return true
	}
	return name == zone || strings.HasSuffix(name, "."+zone)
}

// nameServers are the NS records GCP gives a public zone: four servers of one
// group, the group picked from the zone's id.
func nameServers(id int64) []string {
	group := string("abcde"[id%5])
	out := make([]string, 4)
	for i := range out {
		out[i] = "ns-cloud-" + group + strconv.Itoa(i+1) + ".googledomains.com."
	}
	return out
}

const privateNameServer = "ns-gcp-private.googledomains.com."

// soaFor returns the SOA rdata GCP puts at a zone's apex.
func soaFor(primary string, serial int) string {
	return fmt.Sprintf("%s cloud-dns-hostmaster.google.com. %d 21600 3600 259200 300", primary, serial)
}

// ---- Record sets ----

// RRSet is a resource record set.
type RRSet struct {
	Kind             string          `json:"kind,omitempty"`
	Name             string          `json:"name"`
	Type             string          `json:"type"`
	TTL              int             `json:"ttl,omitempty"`
	Rrdatas          []string        `json:"rrdatas,omitempty"`
	SignatureRrdatas []string        `json:"signatureRrdatas,omitempty"`
	RoutingPolicy    json.RawMessage `json:"routingPolicy,omitempty"`
}

const rrsetKind = "dns#resourceRecordSet"

// supportedTypes are the record types Cloud DNS accepts.
var supportedTypes = map[string]bool{
	"A": true, "AAAA": true, "CAA": true, "CNAME": true, "DNSKEY": true, "DS": true, "HTTPS": true,
	"IPSECKEY": true, "MX": true, "NAPTR": true, "NS": true, "PTR": true, "SOA": true, "SPF": true,
	"SRV": true, "SSHFP": true, "SVCB": true, "TLSA": true, "TXT": true,
}

// absoluteTargets are the types whose rdata ends with a domain name that must
// be written in full (with its final dot): DNS reads a relative one as a name
// under the root, which is never what the user meant.
var absoluteTargets = map[string]bool{"CNAME": true, "NS": true, "PTR": true, "MX": true, "SRV": true}

type rrKey struct{ name, typ string }

func (r RRSet) key() rrKey { return rrKey{r.Name, r.Type} }

// parseRRs turns a record set into DNS records, rejecting rdata DNS can't read.
func parseRRs(r RRSet) ([]mdns.RR, error) {
	var out []mdns.RR
	for _, data := range r.Rrdatas {
		if strings.ContainsAny(data, "\r\n") {
			return nil, fmt.Errorf("%q has a line break", data)
		}
		if absoluteTargets[r.Type] {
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

// normalizeAddition checks a record set a change adds, lowercasing its name
// and defaulting its TTL. field names it in errors.
func normalizeAddition(zone, field string, r *RRSet) error {
	if len(r.RoutingPolicy) > 0 {
		return notImplemented("Routing policies aren't supported by local-stack.")
	}
	name, ok := normalizeDomain(r.Name)
	if !ok {
		return invalidValue(field+".name", r.Name)
	}
	if !inZone(name, zone) {
		return invalidValue(field+".name", r.Name)
	}
	r.Name, r.Type, r.Kind = name, strings.ToUpper(r.Type), rrsetKind
	if !supportedTypes[r.Type] {
		return invalidValue(field+".type", r.Type)
	}
	if r.TTL == 0 {
		r.TTL = 300
	}
	if r.TTL < 0 {
		return invalidValue(field+".ttl", strconv.Itoa(r.TTL))
	}
	if len(r.Rrdatas) == 0 {
		return badRequest("Invalid value for '%s.rrdatas': at least one value is required.", field)
	}
	if r.Type == "CNAME" && len(r.Rrdatas) != 1 {
		return badRequest("Invalid value for '%s.rrdatas': a CNAME record has exactly one value.", field)
	}
	if _, err := parseRRs(*r); err != nil {
		return badRequest("Invalid value for '%s.rrdatas': %v.", field, err)
	}
	return nil
}

// normalizeDeletion lowercases the name and type of a record set a change
// deletes; the rest is compared as given.
func normalizeDeletion(zone, field string, r *RRSet) error {
	name, ok := normalizeDomain(r.Name)
	if !ok || !inZone(name, zone) {
		return invalidValue(field+".name", r.Name)
	}
	r.Name, r.Type, r.Kind = name, strings.ToUpper(r.Type), rrsetKind
	return nil
}

func sameData(a, b RRSet) bool {
	x, y := slices.Clone(a.Rrdatas), slices.Clone(b.Rrdatas)
	slices.Sort(x)
	slices.Sort(y)
	return a.TTL == b.TTL && slices.Equal(x, y)
}

func label(r RRSet) string { return r.Name + " (" + r.Type + ")" }

// applyChange returns the zone's record sets after a change, or the error GCP
// gives. current is not modified. A change applies as a whole: deletions
// first, then additions, so one change can replace a record set.
func applyChange(zone string, current map[rrKey]RRSet, ch *Change) (map[rrKey]RRSet, error) {
	next := make(map[rrKey]RRSet, len(current))
	for k, v := range current {
		next[k] = v
	}
	for i := range ch.Additions {
		if err := normalizeAddition(zone, fmt.Sprintf("entity.change.additions[%d]", i), &ch.Additions[i]); err != nil {
			return nil, err
		}
	}
	for i := range ch.Deletions {
		d := &ch.Deletions[i]
		field := fmt.Sprintf("entity.change.deletions[%d]", i)
		if err := normalizeDeletion(zone, field, d); err != nil {
			return nil, err
		}
		have, ok := next[d.key()]
		switch {
		case !ok:
			return nil, notFound("The '%s' resource named '%s' does not exist.", field, label(*d))
		case !sameData(have, *d):
			return nil, &apiError{http.StatusPreconditionFailed, "conditionNotMet", fmt.Sprintf("Precondition not met for '%s'", field)}
		}
		delete(next, d.key())
	}
	added := map[rrKey]bool{}
	for i, a := range ch.Additions {
		field := fmt.Sprintf("entity.change.additions[%d]", i)
		if _, exists := next[a.key()]; exists || added[a.key()] {
			return nil, alreadyExists("The resource '%s' named '%s' already exists", field, label(a))
		}
		added[a.key()] = true
		next[a.key()] = a
	}
	// A zone always has its SOA and NS records: a change may replace them, not remove them.
	for _, typ := range []string{"SOA", "NS"} {
		if _, had := current[rrKey{zone, typ}]; had {
			if _, has := next[rrKey{zone, typ}]; !has {
				return nil, badRequest("The %s record at the zone's apex can be replaced in a change, but not deleted.", typ)
			}
		}
	}
	for k, r := range next {
		if k.typ == "CNAME" {
			if k.name == zone {
				return nil, badRequest("Invalid value for 'entity.change': '%s' is a CNAME at the zone's apex.", label(r))
			}
			for other := range next {
				if other.name == k.name && other.typ != "CNAME" {
					return nil, badRequest("Invalid value for 'entity.change': '%s' conflicts with the %s records at the same name.", label(r), other.typ)
				}
			}
		}
	}
	return next, nil
}

// bumpSerial increments the serial of a SOA record set, as GCP does on each change.
func bumpSerial(soa RRSet) RRSet {
	out := soa
	out.Rrdatas = slices.Clone(soa.Rrdatas)
	for i, data := range out.Rrdatas {
		fields := strings.Fields(data)
		if len(fields) == 7 {
			if n, err := strconv.Atoi(fields[2]); err == nil {
				fields[2] = strconv.Itoa(n + 1)
				out.Rrdatas[i] = strings.Join(fields, " ")
			}
		}
	}
	return out
}

// Change is a batch of record set additions and deletions.
type Change struct {
	Kind      string  `json:"kind"`
	ID        string  `json:"id"`
	StartTime string  `json:"startTime"`
	Status    string  `json:"status"`
	Additions []RRSet `json:"additions,omitempty"`
	Deletions []RRSet `json:"deletions,omitempty"`
	IsServing bool    `json:"isServing"`
}

// mergePatch applies a PATCH body: each top-level field in the body replaces
// the stored one, and null removes it. Fields in immutable keep their value.
func mergePatch(dst, patch doc, immutable ...string) doc {
	out := doc{}
	for k, v := range dst {
		out[k] = v
	}
	for k, v := range patch {
		if slices.Contains(immutable, k) {
			continue
		}
		if v == nil {
			delete(out, k)
			continue
		}
		out[k] = v
	}
	return out
}
