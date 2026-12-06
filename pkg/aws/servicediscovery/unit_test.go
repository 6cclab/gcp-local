package servicediscovery

import (
	"slices"
	"testing"
)

func inst(id, health string, attrs ...string) instanceRec {
	r := instanceRec{ID: id, Health: health, Attributes: map[string]string{}}
	for i := 0; i < len(attrs); i += 2 {
		r.Attributes[attrs[i]] = attrs[i+1]
	}
	return r
}

func ids(list []instanceRec) []string {
	out := []string{}
	for _, i := range list {
		out = append(out, i.ID)
	}
	return out
}

func TestSelectInstances(t *testing.T) {
	all := []instanceRec{
		inst("a", "HEALTHY", "stage", "prod", "az", "1"),
		inst("b", "UNHEALTHY", "stage", "prod", "az", "2"),
		inst("c", "HEALTHY", "stage", "dev", "az", "2"),
	}
	for _, tc := range []struct {
		name     string
		checks   bool
		status   string
		query    map[string]string
		optional map[string]string
		want     []string
	}{
		{"healthy by default", true, "", nil, nil, []string{"a", "c"}},
		{"healthy", true, "HEALTHY", nil, nil, []string{"a", "c"}},
		{"unhealthy", true, "UNHEALTHY", nil, nil, []string{"b"}},
		{"all", true, "ALL", nil, nil, []string{"a", "b", "c"}},
		{"healthy or else all, with healthy ones", true, "HEALTHY_OR_ELSE_ALL", nil, nil, []string{"a", "c"}},
		{"no health check returns everything", false, "HEALTHY", nil, nil, []string{"a", "b", "c"}},
		{"query is exact", true, "ALL", map[string]string{"stage": "prod"}, nil, []string{"a", "b"}},
		{"query with no match", true, "ALL", map[string]string{"stage": "qa"}, nil, []string{}},
		{"query and health", true, "", map[string]string{"stage": "prod"}, nil, []string{"a"}},
		{"optional prefers matches", true, "ALL", nil, map[string]string{"az": "2"}, []string{"b", "c"}},
		{"optional with no match is ignored", true, "ALL", nil, map[string]string{"az": "9"}, []string{"a", "b", "c"}},
		{"optional after health", true, "", nil, map[string]string{"az": "2"}, []string{"c"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ids(selectInstances(all, tc.checks, tc.status, tc.query, tc.optional)); !slices.Equal(got, tc.want) {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}
	t.Run("healthy or else all, with none healthy", func(t *testing.T) {
		down := []instanceRec{inst("x", "UNHEALTHY"), inst("y", "UNHEALTHY")}
		if got := ids(selectInstances(down, true, "HEALTHY_OR_ELSE_ALL", nil, nil)); !slices.Equal(got, []string{"x", "y"}) {
			t.Errorf("got %v", got)
		}
		if got := ids(selectInstances(down, true, "HEALTHY", nil, nil)); len(got) != 0 {
			t.Errorf("healthy only = %v", got)
		}
	})
}

func TestInstanceRecords(t *testing.T) {
	ns := namespaceRec{Name: "example.local", Type: "DNS_PRIVATE"}
	svc := serviceRec{Name: "web", DnsConfig: &DnsConfig{RoutingPolicy: "MULTIVALUE", DnsRecords: []DnsRecord{{"A", 60}, {"SRV", 30}}}}
	i := inst("i-1", "UNKNOWN", attrIPv4, "10.0.0.5", attrPort, "8080")
	got := instanceRecords(ns, svc, i)
	want := []Record{
		{Name: "web.example.local", Type: "A", TTL: 60, SetID: "i-1", Values: []string{"10.0.0.5"}},
		{Name: "web.example.local", Type: "SRV", TTL: 30, SetID: "i-1", Values: []string{"1 1 8080 i-1.web.example.local"}},
		{Name: "i-1.web.example.local", Type: "A", TTL: 30, Values: []string{"10.0.0.5"}},
	}
	if len(got) != len(want) {
		t.Fatalf("records = %+v", got)
	}
	for k := range want {
		if recordKey(got[k]) != recordKey(want[k]) || !slices.Equal(got[k].Values, want[k].Values) || got[k].TTL != want[k].TTL {
			t.Errorf("record %d = %+v, want %+v", k, got[k], want[k])
		}
	}
	svc.DnsConfig.RoutingPolicy = "WEIGHTED"
	if r := instanceRecords(ns, svc, i); !r[0].Weighted {
		t.Errorf("a weighted service's records = %+v", r[0])
	}
	if r := instanceRecords(namespaceRec{Name: "http", Type: "HTTP"}, serviceRec{Name: "web"}, i); len(r) != 0 {
		t.Errorf("an HTTP namespace has no DNS records, got %+v", r)
	}
}

func TestDiffRecords(t *testing.T) {
	a := Record{Name: "web.x", Type: "A", SetID: "1", TTL: 60, Values: []string{"10.0.0.1"}}
	b := Record{Name: "web.x", Type: "A", SetID: "2", TTL: 60, Values: []string{"10.0.0.2"}}
	changed := a
	changed.Values = []string{"10.0.0.9"}
	upsert, remove := diffRecords([]Record{a, b}, []Record{changed, b})
	if len(upsert) != 1 || upsert[0].Values[0] != "10.0.0.9" || len(remove) != 0 {
		t.Errorf("a changed record: upsert %+v remove %+v", upsert, remove)
	}
	upsert, remove = diffRecords([]Record{a, b}, []Record{b})
	if len(upsert) != 0 || len(remove) != 1 || remove[0].SetID != "1" {
		t.Errorf("a dropped record: upsert %+v remove %+v", upsert, remove)
	}
}

func TestValidateInstance(t *testing.T) {
	a := serviceRec{DnsConfig: &DnsConfig{DnsRecords: []DnsRecord{{"A", 60}}}}
	srv := serviceRec{DnsConfig: &DnsConfig{DnsRecords: []DnsRecord{{"SRV", 60}}}}
	http := serviceRec{}
	custom := serviceRec{CustomHealth: &HealthCheckCustomConfig{}}
	for _, tc := range []struct {
		name  string
		svc   serviceRec
		attrs map[string]string
		ok    bool
	}{
		{"A needs an address", a, map[string]string{}, false},
		{"A with an address", a, map[string]string{attrIPv4: "10.0.0.1"}, true},
		{"bad IPv4", a, map[string]string{attrIPv4: "nope"}, false},
		{"IPv6 in the IPv4 attribute", a, map[string]string{attrIPv4: "::1"}, false},
		{"SRV needs a port", srv, map[string]string{attrIPv4: "10.0.0.1"}, false},
		{"SRV needs an address", srv, map[string]string{attrPort: "80"}, false},
		{"SRV with both", srv, map[string]string{attrIPv4: "10.0.0.1", attrPort: "80"}, true},
		{"port out of range", http, map[string]string{attrPort: "70000"}, false},
		{"custom attributes only", http, map[string]string{"color": "blue"}, true},
		{"unknown reserved name", http, map[string]string{"AWS_NOPE": "1"}, false},
		{"init health needs a custom health check", http, map[string]string{attrInitHealth: "HEALTHY"}, false},
		{"init health", custom, map[string]string{attrInitHealth: "UNHEALTHY"}, true},
		{"init health value", custom, map[string]string{attrInitHealth: "MAYBE"}, false},
	} {
		if err := validateInstance(tc.svc, "i-1", tc.attrs); (err == nil) != tc.ok {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
}

func TestInitialHealth(t *testing.T) {
	if got := initialHealth(serviceRec{}, nil); got != "UNKNOWN" {
		t.Errorf("no health check = %s", got)
	}
	if got := initialHealth(serviceRec{HealthCheck: &HealthCheckConfig{Type: "HTTP"}}, nil); got != "HEALTHY" {
		t.Errorf("Route 53 health check = %s", got)
	}
	custom := serviceRec{CustomHealth: &HealthCheckCustomConfig{}}
	if got := initialHealth(custom, nil); got != "HEALTHY" {
		t.Errorf("custom health check = %s", got)
	}
	if got := initialHealth(custom, map[string]string{attrInitHealth: "UNHEALTHY"}); got != "UNHEALTHY" {
		t.Errorf("custom health check, unhealthy at the start = %s", got)
	}
}

func TestPaginate(t *testing.T) {
	items := []int{1, 2, 3, 4, 5}
	two := 2
	page, next, err := paginate(items, "", &two)
	if err != nil || !slices.Equal(page, []int{1, 2}) || next == "" {
		t.Fatalf("first page = %v %q %v", page, next, err)
	}
	page, next, err = paginate(items, next, &two)
	if err != nil || !slices.Equal(page, []int{3, 4}) || next == "" {
		t.Fatalf("second page = %v %q %v", page, next, err)
	}
	page, next, err = paginate(items, next, &two)
	if err != nil || !slices.Equal(page, []int{5}) || next != "" {
		t.Fatalf("last page = %v %q %v", page, next, err)
	}
	if _, _, err := paginate(items, "garbage", nil); err == nil {
		t.Error("a bad token was accepted")
	}
	zero := 0
	if _, _, err := paginate(items, "", &zero); err == nil {
		t.Error("MaxResults 0 was accepted")
	}
}

func TestFilter(t *testing.T) {
	for _, tc := range []struct {
		f     filter
		value string
		want  bool
	}{
		{filter{Values: []string{"a"}}, "a", true},
		{filter{Values: []string{"a"}, Condition: "EQ"}, "b", false},
		{filter{Values: []string{"a", "b"}, Condition: "IN"}, "b", true},
		{filter{Values: []string{"pre"}, Condition: "BEGINS_WITH"}, "prefix", true},
		{filter{Values: []string{"pre"}, Condition: "BEGINS_WITH"}, "xpre", false},
		{filter{Values: []string{"b", "d"}, Condition: "BETWEEN"}, "c", true},
		{filter{Values: []string{"b", "d"}, Condition: "BETWEEN"}, "e", false},
	} {
		if got := tc.f.matches(tc.value); got != tc.want {
			t.Errorf("%+v matches %q = %v", tc.f, tc.value, got)
		}
	}
}

func TestValidateDNSConfig(t *testing.T) {
	for _, tc := range []struct {
		name string
		dns  *DnsConfig
		ns   string
		ok   bool
	}{
		{"none", nil, "DNS_PRIVATE", false},
		{"A", &DnsConfig{DnsRecords: []DnsRecord{{"A", 10}}}, "DNS_PRIVATE", true},
		{"A and SRV", &DnsConfig{DnsRecords: []DnsRecord{{"A", 10}, {"SRV", 10}}}, "DNS_PRIVATE", true},
		{"twice", &DnsConfig{DnsRecords: []DnsRecord{{"A", 10}, {"A", 10}}}, "DNS_PRIVATE", false},
		{"CNAME alone, public", &DnsConfig{DnsRecords: []DnsRecord{{"CNAME", 10}}}, "DNS_PUBLIC", true},
		{"CNAME, private", &DnsConfig{DnsRecords: []DnsRecord{{"CNAME", 10}}}, "DNS_PRIVATE", false},
		{"CNAME with A", &DnsConfig{DnsRecords: []DnsRecord{{"CNAME", 10}, {"A", 10}}}, "DNS_PUBLIC", false},
		{"unknown type", &DnsConfig{DnsRecords: []DnsRecord{{"TXT", 10}}}, "DNS_PRIVATE", false},
		{"bad routing policy", &DnsConfig{RoutingPolicy: "RANDOM", DnsRecords: []DnsRecord{{"A", 10}}}, "DNS_PRIVATE", false},
	} {
		if err := validateDNSConfig(tc.dns, tc.ns); (err == nil) != tc.ok {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
}
