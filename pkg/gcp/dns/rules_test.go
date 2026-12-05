package dns

import (
	"net/http"
	"slices"
	"strings"
	"testing"
)

const apex = "example.com."

func rs(name, typ string, ttl int, data ...string) RRSet {
	return RRSet{Name: name, Type: typ, TTL: ttl, Rrdatas: data}
}

// zoneRecords is what a new public zone holds.
func zoneRecords() map[rrKey]RRSet {
	ns, soa := rs(apex, "NS", 21600, nameServers(1)...), rs(apex, "SOA", 21600, soaFor(nameServers(1)[0], 1))
	return map[rrKey]RRSet{ns.key(): ns, soa.key(): soa}
}

func withRecords(extra ...RRSet) map[rrKey]RRSet {
	m := zoneRecords()
	for _, r := range extra {
		m[r.key()] = r
	}
	return m
}

func TestApplyChange(t *testing.T) {
	www := rs("www.example.com.", "A", 300, "192.0.2.1")
	tests := []struct {
		name     string
		current  map[rrKey]RRSet
		change   Change
		wantCode int    // 0 means success
		wantMsg  string // substring of the error message
	}{
		{name: "add", current: zoneRecords(), change: Change{Additions: []RRSet{www}}},
		{name: "add with upper case and no TTL", current: zoneRecords(),
			change: Change{Additions: []RRSet{{Name: "WWW.Example.com.", Type: "a", Rrdatas: []string{"192.0.2.1"}}}}},
		{name: "add a record that exists", current: withRecords(www), change: Change{Additions: []RRSet{www}},
			wantCode: http.StatusConflict, wantMsg: "'www.example.com. (A)' already exists"},
		{name: "add the same record twice", current: zoneRecords(), change: Change{Additions: []RRSet{www, www}},
			wantCode: http.StatusConflict, wantMsg: "additions[1]"},
		{name: "add outside the zone", current: zoneRecords(), change: Change{Additions: []RRSet{rs("www.example.org.", "A", 300, "192.0.2.1")}},
			wantCode: http.StatusBadRequest, wantMsg: "additions[0].name"},
		{name: "add a name without the final dot", current: zoneRecords(), change: Change{Additions: []RRSet{rs("www.example.com", "A", 300, "192.0.2.1")}},
			wantCode: http.StatusBadRequest, wantMsg: "additions[0].name"},
		{name: "a name that only ends like the zone", current: zoneRecords(), change: Change{Additions: []RRSet{rs("wwwexample.com.", "A", 300, "192.0.2.1")}},
			wantCode: http.StatusBadRequest, wantMsg: "additions[0].name"},
		{name: "unknown type", current: zoneRecords(), change: Change{Additions: []RRSet{rs("www.example.com.", "BOGUS", 300, "x")}},
			wantCode: http.StatusBadRequest, wantMsg: "additions[0].type"},
		{name: "bad address", current: zoneRecords(), change: Change{Additions: []RRSet{rs("www.example.com.", "A", 300, "999.1.1.1")}},
			wantCode: http.StatusBadRequest, wantMsg: "isn't valid A data"},
		{name: "AAAA data in an A record", current: zoneRecords(), change: Change{Additions: []RRSet{rs("www.example.com.", "A", 300, "2001:db8::1")}},
			wantCode: http.StatusBadRequest, wantMsg: "isn't valid A data"},
		{name: "no data", current: zoneRecords(), change: Change{Additions: []RRSet{rs("www.example.com.", "A", 300)}},
			wantCode: http.StatusBadRequest, wantMsg: "rrdatas"},
		{name: "target without the final dot", current: zoneRecords(), change: Change{Additions: []RRSet{rs("app.example.com.", "CNAME", 300, "www.example.com")}},
			wantCode: http.StatusBadRequest, wantMsg: "must end with a dot"},
		{name: "MX host without the final dot", current: zoneRecords(), change: Change{Additions: []RRSet{rs(apex, "MX", 300, "10 mail.example.com")}},
			wantCode: http.StatusBadRequest, wantMsg: "must end with a dot"},
		{name: "line break in data", current: zoneRecords(), change: Change{Additions: []RRSet{rs("t.example.com.", "TXT", 300, "\"a\"\nwww A 1.1.1.1")}},
			wantCode: http.StatusBadRequest, wantMsg: "line break"},
		{name: "two CNAME targets", current: zoneRecords(), change: Change{Additions: []RRSet{rs("app.example.com.", "CNAME", 300, "a.example.com.", "b.example.com.")}},
			wantCode: http.StatusBadRequest, wantMsg: "exactly one value"},
		{name: "CNAME beside another type", current: withRecords(www), change: Change{Additions: []RRSet{rs("www.example.com.", "CNAME", 300, "x.example.com.")}},
			wantCode: http.StatusBadRequest, wantMsg: "conflicts with the A records"},
		{name: "a record beside a CNAME", current: withRecords(rs("app.example.com.", "CNAME", 300, "x.example.com.")),
			change:   Change{Additions: []RRSet{rs("app.example.com.", "TXT", 300, `"hi"`)}},
			wantCode: http.StatusBadRequest, wantMsg: "conflicts"},
		{name: "CNAME at the apex", current: zoneRecords(), change: Change{Additions: []RRSet{rs(apex, "CNAME", 300, "x.example.com.")}},
			wantCode: http.StatusBadRequest, wantMsg: "apex"},
		{name: "routing policy", current: zoneRecords(),
			change:   Change{Additions: []RRSet{{Name: "w.example.com.", Type: "A", RoutingPolicy: []byte(`{"wrr":{}}`)}}},
			wantCode: http.StatusNotImplemented, wantMsg: "Routing policies"},
		{name: "delete", current: withRecords(www), change: Change{Deletions: []RRSet{www}}},
		{name: "replace in one change", current: withRecords(www),
			change: Change{Deletions: []RRSet{www}, Additions: []RRSet{rs("www.example.com.", "A", 60, "192.0.2.9")}}},
		{name: "delete a record that isn't there", current: zoneRecords(), change: Change{Deletions: []RRSet{www}},
			wantCode: http.StatusNotFound, wantMsg: "deletions[0]"},
		{name: "delete with another TTL", current: withRecords(www), change: Change{Deletions: []RRSet{rs("www.example.com.", "A", 60, "192.0.2.1")}},
			wantCode: http.StatusPreconditionFailed, wantMsg: "Precondition not met for 'entity.change.deletions[0]'"},
		{name: "delete with other data", current: withRecords(www), change: Change{Deletions: []RRSet{rs("www.example.com.", "A", 300, "192.0.2.2")}},
			wantCode: http.StatusPreconditionFailed},
		{name: "delete data in another order", current: withRecords(rs("m.example.com.", "A", 300, "192.0.2.1", "192.0.2.2")),
			change: Change{Deletions: []RRSet{rs("m.example.com.", "A", 300, "192.0.2.2", "192.0.2.1")}}},
		{name: "delete the apex SOA", current: zoneRecords(), change: Change{Deletions: []RRSet{zoneRecords()[rrKey{apex, "SOA"}]}},
			wantCode: http.StatusBadRequest, wantMsg: "SOA record at the zone's apex"},
		{name: "replace the apex NS", current: zoneRecords(),
			change: Change{Deletions: []RRSet{zoneRecords()[rrKey{apex, "NS"}]}, Additions: []RRSet{rs(apex, "NS", 300, "ns1.example.net.")}}},
		{name: "wildcard", current: zoneRecords(), change: Change{Additions: []RRSet{rs("*.example.com.", "A", 300, "192.0.2.5")}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before := len(tt.current)
			next, err := applyChange(apex, tt.current, &tt.change)
			if len(tt.current) != before {
				t.Fatal("applyChange changed its input")
			}
			if tt.wantCode == 0 {
				if err != nil {
					t.Fatal(err)
				}
				if next == nil {
					t.Fatal("no result")
				}
				return
			}
			ae, ok := err.(*apiError)
			if !ok {
				t.Fatalf("want an API error with code %d, got %v", tt.wantCode, err)
			}
			if ae.Code != tt.wantCode || !strings.Contains(ae.Message, tt.wantMsg) {
				t.Errorf("got %d %q, want %d containing %q", ae.Code, ae.Message, tt.wantCode, tt.wantMsg)
			}
		})
	}
}

func TestApplyChangeNormalizesAdditions(t *testing.T) {
	ch := Change{Additions: []RRSet{{Name: "WWW.Example.com.", Type: "a", Rrdatas: []string{"192.0.2.1"}}}}
	next, err := applyChange(apex, zoneRecords(), &ch)
	if err != nil {
		t.Fatal(err)
	}
	got, ok := next[rrKey{"www.example.com.", "A"}]
	if !ok || got.TTL != 300 || got.Kind != rrsetKind {
		t.Errorf("stored %+v", next)
	}
}

func TestBumpSerial(t *testing.T) {
	soa := rs(apex, "SOA", 21600, soaFor("ns-cloud-a1.googledomains.com.", 7))
	got := bumpSerial(soa)
	if want := soaFor("ns-cloud-a1.googledomains.com.", 8); got.Rrdatas[0] != want {
		t.Errorf("got %q, want %q", got.Rrdatas[0], want)
	}
	if soa.Rrdatas[0] != soaFor("ns-cloud-a1.googledomains.com.", 7) {
		t.Error("bumpSerial changed its input")
	}
}

func TestNameServers(t *testing.T) {
	got := nameServers(7)
	want := []string{"ns-cloud-c1.googledomains.com.", "ns-cloud-c2.googledomains.com.", "ns-cloud-c3.googledomains.com.", "ns-cloud-c4.googledomains.com."}
	if !slices.Equal(got, want) {
		t.Errorf("got %v", got)
	}
}

func TestMergePatch(t *testing.T) {
	old := doc{"name": "z", "description": "old", "labels": doc{"a": "b"}, "id": "1"}
	got := mergePatch(old, doc{"name": "other", "id": "2", "description": "new", "labels": nil}, "name", "id")
	if got["name"] != "z" || got["id"] != "1" || got["description"] != "new" {
		t.Errorf("got %v", got)
	}
	if _, ok := got["labels"]; ok {
		t.Errorf("null should remove labels: %v", got)
	}
	if old["description"] != "old" {
		t.Error("mergePatch changed its input")
	}
}

func TestNormalizeDomain(t *testing.T) {
	for in, want := range map[string]string{"Example.COM.": "example.com.", "*.example.com.": "*.example.com."} {
		if got, ok := normalizeDomain(in); !ok || got != want {
			t.Errorf("%q: got %q %v", in, got, ok)
		}
	}
	for _, in := range []string{"example.com", "", "a..b.", "exa mple.com."} {
		if got, ok := normalizeDomain(in); ok {
			t.Errorf("%q should be invalid, got %q", in, got)
		}
	}
}

func TestLookup(t *testing.T) {
	records := withRecords(
		rs("www.example.com.", "A", 300, "192.0.2.1"),
		rs("a.b.example.com.", "A", 300, "192.0.2.2"),
		rs("*.example.com.", "TXT", 300, `"wild"`),
		rs("*.deep.example.com.", "A", 300, "192.0.2.3"),
		rs("x.deep.example.com.", "A", 300, "192.0.2.4"),
	)
	tests := []struct {
		name       string
		wantExists bool
		wantTypes  []string
	}{
		{"www.example.com.", true, []string{"A"}},
		{"example.com.", true, []string{"NS", "SOA"}},
		{"b.example.com.", true, nil}, // empty non-terminal: a.b exists below it
		{"nothing.example.com.", true, []string{"TXT"}},
		{"y.nothing.example.com.", true, []string{"TXT"}}, // the closest encloser is the apex; its wildcard covers any depth
		{"y.deep.example.com.", true, []string{"A"}},
		// a.b.example.com. exists and has no wildcard below it, so the apex wildcard doesn't apply.
		{"z.a.b.example.com.", false, nil},
	}
	for _, tt := range tests {
		at, exists := lookup(records, apex, tt.name)
		if exists != tt.wantExists {
			t.Errorf("%s: exists = %v, want %v", tt.name, exists, tt.wantExists)
			continue
		}
		var types []string
		for k := range at {
			types = append(types, k.typ)
		}
		slices.Sort(types)
		if !slices.Equal(types, tt.wantTypes) && !(len(types) == 0 && len(tt.wantTypes) == 0) {
			t.Errorf("%s: types %v, want %v", tt.name, types, tt.wantTypes)
		}
	}
}
