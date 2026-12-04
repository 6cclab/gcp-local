package dns

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	gdns "google.golang.org/api/dns/v1"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"
)

// steppedClock moves only when a test asks, and never repeats a reading.
type steppedClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *steppedClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(time.Millisecond)
	return c.t
}

type env struct {
	svc   *Service
	api   *gdns.Service
	url   string
	dir   string
	clock *steppedClock
}

func newEnv(t *testing.T) *env {
	t.Helper()
	return openEnv(t, t.TempDir(), &steppedClock{t: time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)})
}

func openEnv(t *testing.T, dir string, clock *steppedClock) *env {
	t.Helper()
	svc, err := Open(dir, clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(svc.Handler())
	api, err := gdns.NewService(context.Background(), option.WithEndpoint(srv.URL+"/"), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		srv.Close()
		svc.Close()
	})
	return &env{svc: svc, api: api, url: srv.URL, dir: dir, clock: clock}
}

const project = "my-project"

func (e *env) zone(t *testing.T, name, dnsName string) *gdns.ManagedZone {
	t.Helper()
	z, err := e.api.ManagedZones.Create(project, &gdns.ManagedZone{Name: name, DnsName: dnsName, Description: "test"}).Do()
	if err != nil {
		t.Fatal(err)
	}
	return z
}

func (e *env) add(t *testing.T, zone string, sets ...*gdns.ResourceRecordSet) {
	t.Helper()
	if _, err := e.api.Changes.Create(project, zone, &gdns.Change{Additions: sets}).Do(); err != nil {
		t.Fatal(err)
	}
}

func wantCode(t *testing.T, err error, code int, msg string) {
	t.Helper()
	var gerr *googleapi.Error
	if !errors.As(err, &gerr) {
		t.Fatalf("want a %d error, got %v", code, err)
	}
	if gerr.Code != code || !strings.Contains(gerr.Message, msg) {
		t.Errorf("got %d %q, want %d containing %q", gerr.Code, gerr.Message, code, msg)
	}
}

func a(name string, data ...string) *gdns.ResourceRecordSet {
	return &gdns.ResourceRecordSet{Name: name, Type: "A", Ttl: 300, Rrdatas: data}
}

func TestManagedZoneLifecycle(t *testing.T) {
	e := newEnv(t)
	z := e.zone(t, "example", "Example.com.")
	if z.DnsName != "example.com." || z.Visibility != "public" || z.Kind != "dns#managedZone" || z.Id == 0 || z.CreationTime == "" {
		t.Errorf("zone: %+v", z)
	}
	if len(z.NameServers) != 4 || !strings.HasPrefix(z.NameServers[0], "ns-cloud-") || !strings.HasSuffix(z.NameServers[0], ".googledomains.com.") {
		t.Errorf("name servers: %v", z.NameServers)
	}

	// A new zone has its NS and SOA records, as in GCP.
	sets, err := e.api.ResourceRecordSets.List(project, "example").Do()
	if err != nil {
		t.Fatal(err)
	}
	if len(sets.Rrsets) != 2 || sets.Rrsets[0].Type != "NS" || sets.Rrsets[1].Type != "SOA" || sets.Rrsets[0].Ttl != 21600 {
		t.Fatalf("new zone's records: %+v", sets.Rrsets)
	}
	if !slices.Equal(sets.Rrsets[0].Rrdatas, z.NameServers) {
		t.Errorf("NS %v, zone's name servers %v", sets.Rrsets[0].Rrdatas, z.NameServers)
	}

	got, err := e.api.ManagedZones.Get(project, "example").Do()
	if err != nil || got.Id != z.Id {
		t.Fatalf("get: %v %+v", err, got)
	}
	e.zone(t, "other", "other.org.")
	list, err := e.api.ManagedZones.List(project).Do()
	if err != nil || len(list.ManagedZones) != 2 {
		t.Fatalf("list: %v %+v", err, list)
	}
	list, err = e.api.ManagedZones.List(project).DnsName("other.org.").Do()
	if err != nil || len(list.ManagedZones) != 1 || list.ManagedZones[0].Name != "other" {
		t.Fatalf("list by dns name: %v %+v", err, list)
	}
	list, err = e.api.ManagedZones.List(project).MaxResults(1).Do()
	if err != nil || len(list.ManagedZones) != 1 || list.NextPageToken == "" {
		t.Fatalf("first page: %v %+v", err, list)
	}
	list, err = e.api.ManagedZones.List(project).MaxResults(1).PageToken(list.NextPageToken).Do()
	if err != nil || len(list.ManagedZones) != 1 || list.NextPageToken != "" || list.ManagedZones[0].Name != "other" {
		t.Fatalf("second page: %v %+v", err, list)
	}

	// Patch changes the fields sent and answers with an operation.
	op, err := e.api.ManagedZones.Patch(project, "example", &gdns.ManagedZone{
		Description: "changed", Labels: map[string]string{"team": "net"}, DnsName: "ignored.com.", Name: "ignored"}).Do()
	if err != nil || op.Status != "DONE" || op.Kind != "dns#operation" {
		t.Fatalf("patch: %v %+v", err, op)
	}
	got, _ = e.api.ManagedZones.Get(project, "example").Do()
	if got.Description != "changed" || got.Labels["team"] != "net" || got.DnsName != "example.com." || got.Name != "example" {
		t.Errorf("after patch: %+v", got)
	}
	if _, err := e.api.ManagedZones.Patch(project, "example", &gdns.ManagedZone{Description: "again"}).Do(); err != nil {
		t.Fatal(err)
	}
	got, _ = e.api.ManagedZones.Get(project, "example").Do()
	if got.Labels["team"] != "net" {
		t.Errorf("a patch without labels removed them: %+v", got)
	}
	// The operation can be read back.
	read, err := e.api.ManagedZoneOperations.Get(project, "example", op.Id).Do()
	if err != nil || read.Id != op.Id || read.Status != "DONE" {
		t.Errorf("operation: %v %+v", err, read)
	}
	ops, err := e.api.ManagedZoneOperations.List(project, "example").Do()
	if err != nil || len(ops.Operations) != 2 {
		t.Errorf("operations: %v %+v", err, ops)
	}
	// Update replaces what a client can set.
	if _, err := e.api.ManagedZones.Update(project, "example", &gdns.ManagedZone{Description: "replaced"}).Do(); err != nil {
		t.Fatal(err)
	}
	got, _ = e.api.ManagedZones.Get(project, "example").Do()
	if got.Description != "replaced" || len(got.Labels) != 0 || got.DnsName != "example.com." || got.Id != z.Id || len(got.NameServers) != 4 {
		t.Errorf("after update: %+v", got)
	}

	if err := e.api.ManagedZones.Delete(project, "example").Do(); err != nil {
		t.Fatal(err)
	}
	_, err = e.api.ManagedZones.Get(project, "example").Do()
	wantCode(t, err, http.StatusNotFound, "'parameters.managedZone' resource named 'example' does not exist")
	if _, err := e.api.ResourceRecordSets.List(project, "example").Do(); err == nil {
		t.Error("the deleted zone's records are still listed")
	}
	// The name can be used again, with a new id.
	again := e.zone(t, "example", "example.com.")
	if again.Id == z.Id {
		t.Errorf("a new zone got the old id %d", z.Id)
	}
}

func TestManagedZoneErrors(t *testing.T) {
	e := newEnv(t)
	e.zone(t, "example", "example.com.")
	_, err := e.api.ManagedZones.Create(project, &gdns.ManagedZone{Name: "example", DnsName: "example.org."}).Do()
	wantCode(t, err, http.StatusConflict, "'entity.managedZone' named 'example' already exists")
	_, err = e.api.ManagedZones.Create(project, &gdns.ManagedZone{Name: "nodot", DnsName: "example.org"}).Do()
	wantCode(t, err, http.StatusBadRequest, "'entity.managedZone.dnsName'")
	_, err = e.api.ManagedZones.Create(project, &gdns.ManagedZone{Name: "Bad_Name", DnsName: "example.org."}).Do()
	wantCode(t, err, http.StatusBadRequest, "'entity.managedZone.name'")
	_, err = e.api.ManagedZones.Create(project, &gdns.ManagedZone{Name: "v", DnsName: "v.org.", Visibility: "secret"}).Do()
	wantCode(t, err, http.StatusBadRequest, "'entity.managedZone.visibility'")
	_, err = e.api.ManagedZones.Create(project, &gdns.ManagedZone{Name: "p", DnsName: "p.org.", Visibility: "public",
		PrivateVisibilityConfig: &gdns.ManagedZonePrivateVisibilityConfig{Networks: []*gdns.ManagedZonePrivateVisibilityConfigNetwork{{NetworkUrl: "n"}}}}).Do()
	wantCode(t, err, http.StatusBadRequest, "a public zone can't be attached to networks")
	// An empty config is accepted (Terraform sends one), and not given back, or the next plan shows drift.
	empty, err := e.api.ManagedZones.Create(project, &gdns.ManagedZone{Name: "p", DnsName: "p.org.", Visibility: "public",
		PrivateVisibilityConfig: &gdns.ManagedZonePrivateVisibilityConfig{ForceSendFields: []string{"Networks"}}}).Do()
	if err != nil || empty.PrivateVisibilityConfig != nil {
		t.Errorf("public zone with an empty private config: %v %+v", err, empty)
	}
	_, err = e.api.ManagedZones.Create(project, &gdns.ManagedZone{Name: "d", DnsName: "d.org.", DnssecConfig: &gdns.ManagedZoneDnsSecConfig{State: "maybe"}}).Do()
	wantCode(t, err, http.StatusBadRequest, "dnssecConfig.state")
	_, err = e.api.ManagedZones.Get(project, "missing").Do()
	wantCode(t, err, http.StatusNotFound, "'missing'")

	// A zone with records of its own can't be deleted.
	e.add(t, "example", a("www.example.com.", "192.0.2.1"))
	wantCode(t, e.api.ManagedZones.Delete(project, "example").Do(), http.StatusBadRequest, "can't be deleted while it has record sets")
	if _, err := e.api.Changes.Create(project, "example", &gdns.Change{Deletions: []*gdns.ResourceRecordSet{a("www.example.com.", "192.0.2.1")}}).Do(); err != nil {
		t.Fatal(err)
	}
	if err := e.api.ManagedZones.Delete(project, "example").Do(); err != nil {
		t.Errorf("delete after removing the record: %v", err)
	}

	// An invalid project id is rejected, and zones don't leak between projects.
	_, err = e.api.ManagedZones.List("UPPER").Do()
	wantCode(t, err, http.StatusBadRequest, "project")
	list, err := e.api.ManagedZones.List("other-project").Do()
	if err != nil || len(list.ManagedZones) != 0 {
		t.Errorf("other project: %v %+v", err, list)
	}
}

func TestPrivateAndForwardingZones(t *testing.T) {
	e := newEnv(t)
	net := &gdns.ManagedZonePrivateVisibilityConfigNetwork{NetworkUrl: "https://www.googleapis.com/compute/v1/projects/my-project/global/networks/main"}
	z, err := e.api.ManagedZones.Create(project, &gdns.ManagedZone{Name: "internal", DnsName: "corp.internal.", Visibility: "private",
		PrivateVisibilityConfig: &gdns.ManagedZonePrivateVisibilityConfig{Networks: []*gdns.ManagedZonePrivateVisibilityConfigNetwork{net}}}).Do()
	if err != nil {
		t.Fatal(err)
	}
	if z.Visibility != "private" || len(z.NameServers) != 0 || z.PrivateVisibilityConfig.Networks[0].NetworkUrl != net.NetworkUrl {
		t.Errorf("private zone: %+v", z)
	}
	sets, _ := e.api.ResourceRecordSets.List(project, "internal").Do()
	if len(sets.Rrsets) != 2 || sets.Rrsets[0].Rrdatas[0] != "ns-gcp-private.googledomains.com." {
		t.Errorf("private zone's records: %+v", sets.Rrsets)
	}

	// Forwarding zones hold no records of their own.
	_, err = e.api.ManagedZones.Create(project, &gdns.ManagedZone{Name: "fwd", DnsName: "fwd.internal.", Visibility: "private",
		ForwardingConfig: &gdns.ManagedZoneForwardingConfig{TargetNameServers: []*gdns.ManagedZoneForwardingConfigNameServerTarget{{Ipv4Address: "10.0.0.53"}}}}).Do()
	if err != nil {
		t.Fatal(err)
	}
	sets, _ = e.api.ResourceRecordSets.List(project, "fwd").Do()
	if len(sets.Rrsets) != 0 {
		t.Errorf("forwarding zone's records: %+v", sets.Rrsets)
	}
	_, err = e.api.Changes.Create(project, "fwd", &gdns.Change{Additions: []*gdns.ResourceRecordSet{a("x.fwd.internal.", "10.0.0.1")}}).Do()
	wantCode(t, err, http.StatusBadRequest, "holds no records of its own")

	// DNSSEC settings are stored, with GCP's defaults.
	z, err = e.api.ManagedZones.Create(project, &gdns.ManagedZone{Name: "signed", DnsName: "signed.org.", DnssecConfig: &gdns.ManagedZoneDnsSecConfig{State: "on"}}).Do()
	if err != nil || z.DnssecConfig.State != "on" || z.DnssecConfig.NonExistence != "nsec3" {
		t.Errorf("dnssec: %v %+v", err, z.DnssecConfig)
	}
}

func TestRecordSetsAndChanges(t *testing.T) {
	e := newEnv(t)
	e.zone(t, "example", "example.com.")
	soaSerial := func() string {
		sets, err := e.api.ResourceRecordSets.List(project, "example").Name("example.com.").Type("SOA").Do()
		if err != nil || len(sets.Rrsets) != 1 {
			t.Fatalf("SOA: %v %+v", err, sets)
		}
		return strings.Fields(sets.Rrsets[0].Rrdatas[0])[2]
	}
	if soaSerial() != "1" {
		t.Errorf("new zone's serial: %s", soaSerial())
	}

	// A change is answered as pending, and reads back as done.
	ch, err := e.api.Changes.Create(project, "example", &gdns.Change{Additions: []*gdns.ResourceRecordSet{
		a("WWW.example.com.", "192.0.2.1", "192.0.2.2"),
		{Name: "example.com.", Type: "MX", Ttl: 600, Rrdatas: []string{"10 mail.example.com."}},
		{Name: "example.com.", Type: "TXT", Rrdatas: []string{`"v=spf1 -all"`}},
		{Name: "_sip._tcp.example.com.", Type: "SRV", Ttl: 300, Rrdatas: []string{"10 5 5060 sip.example.com."}},
		{Name: "example.com.", Type: "CAA", Ttl: 300, Rrdatas: []string{`0 issue "letsencrypt.org"`}},
		{Name: "app.example.com.", Type: "CNAME", Ttl: 300, Rrdatas: []string{"www.example.com."}},
		{Name: "v6.example.com.", Type: "AAAA", Ttl: 300, Rrdatas: []string{"2001:db8::1"}},
		{Name: "ptr.example.com.", Type: "PTR", Ttl: 300, Rrdatas: []string{"www.example.com."}},
	}}).Do()
	if err != nil {
		t.Fatal(err)
	}
	if ch.Id != "1" || ch.Status != "pending" || ch.Kind != "dns#change" || ch.StartTime == "" {
		t.Errorf("change: %+v", ch)
	}
	if ch.Additions[0].Name != "www.example.com." || ch.Additions[2].Ttl != 300 {
		t.Errorf("addition wasn't normalized: %+v %+v", ch.Additions[0], ch.Additions[2])
	}
	got, err := e.api.Changes.Get(project, "example", "1").Do()
	if err != nil || got.Status != "done" || len(got.Additions) != 8 {
		t.Errorf("get change: %v %+v", err, got)
	}
	if soaSerial() != "2" {
		t.Errorf("serial after a change: %s", soaSerial())
	}

	one, err := e.api.ResourceRecordSets.List(project, "example").Name("www.example.com.").Type("A").Do()
	if err != nil || len(one.Rrsets) != 1 || one.Rrsets[0].Kind != "dns#resourceRecordSet" || len(one.Rrsets[0].Rrdatas) != 2 {
		t.Fatalf("list by name and type: %v %+v", err, one)
	}
	byName, _ := e.api.ResourceRecordSets.List(project, "example").Name("example.com.").Do()
	var types []string
	for _, r := range byName.Rrsets {
		types = append(types, r.Type)
	}
	if !slices.Equal(types, []string{"CAA", "MX", "NS", "SOA", "TXT"}) {
		t.Errorf("types at the apex: %v", types)
	}
	_, err = e.api.ResourceRecordSets.List(project, "example").Type("A").Do()
	wantCode(t, err, http.StatusBadRequest, "needs a name")

	// Create, get, patch and delete one record set.
	made, err := e.api.ResourceRecordSets.Create(project, "example", &gdns.ResourceRecordSet{Name: "api.example.com.", Type: "A", Rrdatas: []string{"192.0.2.10"}}).Do()
	if err != nil || made.Ttl != 300 {
		t.Fatalf("create: %v %+v", err, made)
	}
	_, err = e.api.ResourceRecordSets.Create(project, "example", a("api.example.com.", "192.0.2.11")).Do()
	wantCode(t, err, http.StatusConflict, "'api.example.com. (A)' already exists")
	rr, err := e.api.ResourceRecordSets.Get(project, "example", "api.example.com.", "A").Do()
	if err != nil || rr.Rrdatas[0] != "192.0.2.10" {
		t.Fatalf("get: %v %+v", err, rr)
	}
	patched, err := e.api.ResourceRecordSets.Patch(project, "example", "api.example.com.", "A", &gdns.ResourceRecordSet{Ttl: 60}).Do()
	if err != nil || patched.Ttl != 60 || patched.Rrdatas[0] != "192.0.2.10" {
		t.Fatalf("patch ttl: %v %+v", err, patched)
	}
	patched, err = e.api.ResourceRecordSets.Patch(project, "example", "api.example.com.", "A", &gdns.ResourceRecordSet{Rrdatas: []string{"192.0.2.20"}}).Do()
	if err != nil || patched.Ttl != 60 || patched.Rrdatas[0] != "192.0.2.20" {
		t.Fatalf("patch data: %v %+v", err, patched)
	}
	if _, err := e.api.ResourceRecordSets.Delete(project, "example", "api.example.com.", "A").Do(); err != nil {
		t.Fatal(err)
	}
	_, err = e.api.ResourceRecordSets.Get(project, "example", "api.example.com.", "A").Do()
	wantCode(t, err, http.StatusNotFound, "api.example.com. (A)")

	// Wildcard names go through the URL as %2A.
	e.add(t, "example", a("*.example.com.", "192.0.2.50"))
	if rr, err := e.api.ResourceRecordSets.Get(project, "example", "*.example.com.", "A").Do(); err != nil || rr.Name != "*.example.com." {
		t.Errorf("wildcard: %v %+v", err, rr)
	}

	// Changes are listed in order; a failed one leaves no trace.
	_, err = e.api.Changes.Create(project, "example", &gdns.Change{
		Additions: []*gdns.ResourceRecordSet{a("ok.example.com.", "192.0.2.3"), a("bad.example.org.", "192.0.2.4")}}).Do()
	wantCode(t, err, http.StatusBadRequest, "additions[1].name")
	if rr, _ := e.api.ResourceRecordSets.List(project, "example").Name("ok.example.com.").Do(); len(rr.Rrsets) != 0 {
		t.Errorf("a failed change left %+v", rr.Rrsets)
	}
	_, err = e.api.Changes.Create(project, "example", &gdns.Change{}).Do()
	wantCode(t, err, http.StatusBadRequest, "at least one addition or deletion")
	_, err = e.api.Changes.Create(project, "example", &gdns.Change{Deletions: []*gdns.ResourceRecordSet{a("www.example.com.", "192.0.2.1")}}).Do()
	wantCode(t, err, http.StatusPreconditionFailed, "deletions[0]")
	_, err = e.api.Changes.Get(project, "example", "99").Do()
	wantCode(t, err, http.StatusNotFound, "'99'")
	all, err := e.api.Changes.List(project, "example").Do()
	if err != nil || len(all.Changes) != 6 || all.Changes[0].Id != "1" || all.Changes[5].Id != "6" {
		t.Fatalf("changes: %v %d", err, len(all.Changes))
	}
	desc, _ := e.api.Changes.List(project, "example").SortOrder("descending").MaxResults(2).Do()
	if len(desc.Changes) != 2 || desc.Changes[0].Id != "6" || desc.NextPageToken == "" {
		t.Errorf("descending: %+v", desc)
	}
	_, err = e.api.ResourceRecordSets.Get(project, "missing", "a.example.com.", "A").Do()
	wantCode(t, err, http.StatusNotFound, "managedZone")
}

func TestPolicies(t *testing.T) {
	e := newEnv(t)
	net := &gdns.PolicyNetwork{NetworkUrl: "https://www.googleapis.com/compute/v1/projects/my-project/global/networks/main"}
	p, err := e.api.Policies.Create(project, &gdns.Policy{Name: "inbound", Description: "d", EnableInboundForwarding: true,
		AlternativeNameServerConfig: &gdns.PolicyAlternativeNameServerConfig{TargetNameServers: []*gdns.PolicyAlternativeNameServerConfigTargetNameServer{{Ipv4Address: "10.0.0.53"}}},
		Networks:                    []*gdns.PolicyNetwork{net}}).Do()
	if err != nil || p.Id == 0 || p.Kind != "dns#policy" || !p.EnableInboundForwarding || len(p.Networks) != 1 {
		t.Fatalf("create: %v %+v", err, p)
	}
	_, err = e.api.Policies.Create(project, &gdns.Policy{Name: "inbound"}).Do()
	wantCode(t, err, http.StatusConflict, "'entity.policy' named 'inbound' already exists")
	_, err = e.api.Policies.Create(project, &gdns.Policy{Name: "9bad"}).Do()
	wantCode(t, err, http.StatusBadRequest, "entity.policy.name")

	got, err := e.api.Policies.Get(project, "inbound").Do()
	if err != nil || got.Id != p.Id || got.AlternativeNameServerConfig.TargetNameServers[0].Ipv4Address != "10.0.0.53" {
		t.Fatalf("get: %v %+v", err, got)
	}
	list, err := e.api.Policies.List(project).Do()
	if err != nil || len(list.Policies) != 1 {
		t.Fatalf("list: %v %+v", err, list)
	}

	patched, err := e.api.Policies.Patch(project, "inbound", &gdns.Policy{EnableLogging: true}).Do()
	if err != nil || !patched.Policy.EnableLogging || !patched.Policy.EnableInboundForwarding || len(patched.Policy.Networks) != 1 {
		t.Fatalf("patch: %v %+v", err, patched)
	}
	// A policy attached to a network can't be deleted; detach by sending an empty list.
	wantCode(t, e.api.Policies.Delete(project, "inbound").Do(), http.StatusBadRequest, "attached to networks")
	detached, err := e.api.Policies.Patch(project, "inbound", &gdns.Policy{Networks: []*gdns.PolicyNetwork{}, ForceSendFields: []string{"Networks"}}).Do()
	if err != nil || len(detached.Policy.Networks) != 0 {
		t.Fatalf("detach: %v %+v", err, detached)
	}
	updated, err := e.api.Policies.Update(project, "inbound", &gdns.Policy{Description: "replaced"}).Do()
	if err != nil || updated.Policy.Description != "replaced" || updated.Policy.EnableLogging || updated.Policy.Id != p.Id {
		t.Fatalf("update: %v %+v", err, updated)
	}
	if err := e.api.Policies.Delete(project, "inbound").Do(); err != nil {
		t.Fatal(err)
	}
	_, err = e.api.Policies.Get(project, "inbound").Do()
	wantCode(t, err, http.StatusNotFound, "'parameters.policy' resource named 'inbound'")
}

func TestResponsePoliciesAndRules(t *testing.T) {
	e := newEnv(t)
	net := &gdns.ResponsePolicyNetwork{NetworkUrl: "https://www.googleapis.com/compute/v1/projects/my-project/global/networks/main"}
	rp, err := e.api.ResponsePolicies.Create(project, &gdns.ResponsePolicy{ResponsePolicyName: "block", Description: "d", Networks: []*gdns.ResponsePolicyNetwork{net}}).Do()
	if err != nil || rp.Id == 0 || rp.Kind != "dns#responsePolicy" {
		t.Fatalf("create: %v %+v", err, rp)
	}
	_, err = e.api.ResponsePolicies.Create(project, &gdns.ResponsePolicy{ResponsePolicyName: "block"}).Do()
	wantCode(t, err, http.StatusConflict, "already exists")

	rule, err := e.api.ResponsePolicyRules.Create(project, "block", &gdns.ResponsePolicyRule{RuleName: "ads", DnsName: "Ads.Example.com.",
		LocalData: &gdns.ResponsePolicyRuleLocalData{LocalDatas: []*gdns.ResourceRecordSet{{Name: "ads.example.com.", Type: "A", Rrdatas: []string{"0.0.0.0"}}}}}).Do()
	if err != nil || rule.DnsName != "ads.example.com." || rule.LocalData.LocalDatas[0].Ttl != 300 || rule.Kind != "dns#responsePolicyRule" {
		t.Fatalf("create rule: %v %+v", err, rule)
	}
	bypass, err := e.api.ResponsePolicyRules.Create(project, "block", &gdns.ResponsePolicyRule{RuleName: "ok", DnsName: "ok.example.com.", Behavior: "bypassResponsePolicy"}).Do()
	if err != nil || bypass.Behavior != "bypassResponsePolicy" {
		t.Fatalf("create bypass rule: %v %+v", err, bypass)
	}
	_, err = e.api.ResponsePolicyRules.Create(project, "block", &gdns.ResponsePolicyRule{RuleName: "ads", DnsName: "x.example.com.", Behavior: "bypassResponsePolicy"}).Do()
	wantCode(t, err, http.StatusConflict, "already exists")
	_, err = e.api.ResponsePolicyRules.Create(project, "block", &gdns.ResponsePolicyRule{RuleName: "neither", DnsName: "x.example.com."}).Do()
	wantCode(t, err, http.StatusBadRequest, "exactly one of localData and behavior")
	_, err = e.api.ResponsePolicyRules.Create(project, "block", &gdns.ResponsePolicyRule{RuleName: "both", DnsName: "x.example.com.", Behavior: "bypassResponsePolicy",
		LocalData: &gdns.ResponsePolicyRuleLocalData{LocalDatas: []*gdns.ResourceRecordSet{a("x.example.com.", "0.0.0.0")}}}).Do()
	wantCode(t, err, http.StatusBadRequest, "exactly one of localData and behavior")
	_, err = e.api.ResponsePolicyRules.Create(project, "block", &gdns.ResponsePolicyRule{RuleName: "baddata", DnsName: "x.example.com.",
		LocalData: &gdns.ResponsePolicyRuleLocalData{LocalDatas: []*gdns.ResourceRecordSet{a("x.example.com.", "nope")}}}).Do()
	wantCode(t, err, http.StatusBadRequest, "isn't valid A data")
	_, err = e.api.ResponsePolicyRules.Create(project, "block", &gdns.ResponsePolicyRule{RuleName: "nodot", DnsName: "x.example.com", Behavior: "bypassResponsePolicy"}).Do()
	wantCode(t, err, http.StatusBadRequest, "dnsName")
	_, err = e.api.ResponsePolicyRules.Create(project, "missing", &gdns.ResponsePolicyRule{RuleName: "r", DnsName: "x.example.com.", Behavior: "bypassResponsePolicy"}).Do()
	wantCode(t, err, http.StatusNotFound, "'parameters.responsePolicy' resource named 'missing'")

	list, err := e.api.ResponsePolicyRules.List(project, "block").Do()
	if err != nil || len(list.ResponsePolicyRules) != 2 {
		t.Fatalf("list rules: %v %+v", err, list)
	}
	patched, err := e.api.ResponsePolicyRules.Patch(project, "block", "ads", &gdns.ResponsePolicyRule{
		LocalData: &gdns.ResponsePolicyRuleLocalData{LocalDatas: []*gdns.ResourceRecordSet{{Name: "ads.example.com.", Type: "A", Ttl: 30, Rrdatas: []string{"127.0.0.1"}}}}}).Do()
	if err != nil || patched.ResponsePolicyRule.LocalData.LocalDatas[0].Rrdatas[0] != "127.0.0.1" || patched.ResponsePolicyRule.DnsName != "ads.example.com." {
		t.Fatalf("patch rule: %v %+v", err, patched)
	}

	// A response policy that is attached, or has rules, can't be deleted.
	wantCode(t, e.api.ResponsePolicies.Delete(project, "block").Do(), http.StatusBadRequest, "attached")
	patchedRP, err := e.api.ResponsePolicies.Patch(project, "block", &gdns.ResponsePolicy{Networks: []*gdns.ResponsePolicyNetwork{}, ForceSendFields: []string{"Networks"}}).Do()
	if err != nil || len(patchedRP.ResponsePolicy.Networks) != 0 {
		t.Fatalf("detach: %v %+v", err, patchedRP)
	}
	wantCode(t, e.api.ResponsePolicies.Delete(project, "block").Do(), http.StatusBadRequest, "has rules")
	for _, r := range []string{"ads", "ok"} {
		if err := e.api.ResponsePolicyRules.Delete(project, "block", r).Do(); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := e.api.ResponsePolicies.Update(project, "block", &gdns.ResponsePolicy{Description: "replaced"}).Do(); err != nil {
		t.Fatal(err)
	}
	got, _ := e.api.ResponsePolicies.Get(project, "block").Do()
	if got.Description != "replaced" || got.Id != rp.Id {
		t.Errorf("after update: %+v", got)
	}
	if err := e.api.ResponsePolicies.Delete(project, "block").Do(); err != nil {
		t.Fatal(err)
	}
	_, err = e.api.ResponsePolicyRules.Get(project, "block", "ads").Do()
	wantCode(t, err, http.StatusNotFound, "responsePolicy")
}

func TestStatePersistsAcrossRestart(t *testing.T) {
	e := newEnv(t)
	e.zone(t, "example", "example.com.")
	e.add(t, "example", a("www.example.com.", "192.0.2.1"))
	if _, err := e.api.Policies.Create(project, &gdns.Policy{Name: "p"}).Do(); err != nil {
		t.Fatal(err)
	}
	e.svc.Close()

	e2 := openEnv(t, e.dir, e.clock)
	sets, err := e2.api.ResourceRecordSets.List(project, "example").Do()
	if err != nil || len(sets.Rrsets) != 3 {
		t.Fatalf("records after restart: %v %+v", err, sets)
	}
	if _, err := e2.api.Policies.Get(project, "p").Do(); err != nil {
		t.Error(err)
	}
	// Change ids continue.
	ch, err := e2.api.Changes.Create(project, "example", &gdns.Change{Additions: []*gdns.ResourceRecordSet{a("b.example.com.", "192.0.2.2")}}).Do()
	if err != nil || ch.Id != "2" {
		t.Errorf("next change: %v %+v", err, ch)
	}
}

func TestSummaries(t *testing.T) {
	e := newEnv(t)
	e.zone(t, "example", "example.com.")
	e.add(t, "example", a("www.example.com.", "192.0.2.1"))
	got, err := e.svc.Summaries(project)
	if err != nil || len(got) != 1 || got[0] != (ZoneSummary{Name: "example", DNSName: "example.com.", Visibility: "public", RecordSets: 3}) {
		t.Errorf("summaries: %v %+v", err, got)
	}
}

func TestBetaPathsAndUnknownRoutes(t *testing.T) {
	e := newEnv(t)
	e.zone(t, "example", "example.com.")
	for path, want := range map[string]int{
		"/dns/v1beta2/projects/my-project/managedZones/example": http.StatusOK,
		"/dns/v1/projects/my-project/managedZones/example":      http.StatusOK,
		"/dns/v2/projects/my-project/managedZones/example":      http.StatusNotFound,
		"/dns/v1/projects/my-project/dnsKeys":                   http.StatusNotImplemented,
		"/dns/v1/projects/my-project/managedZones/example/nope": http.StatusNotImplemented,
		"/storage/v1/b": http.StatusNotFound,
		// From the Terraform endpoint /v1/dns/: generated resources, and the
		// provider's older client from 8.0 (before 8.0 it sends /dns/v1/).
		"/v1/dns/projects/my-project/managedZones/example":    http.StatusOK,
		"/v1/dns/v1/projects/my-project/managedZones/example": http.StatusOK,
	} {
		res, err := http.Get(e.url + path)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != want {
			t.Errorf("GET %s: %d, want %d", path, res.StatusCode, want)
		}
	}
	req, _ := http.NewRequest(http.MethodDelete, e.url+"/dns/v1/projects/my-project/managedZones/example/changes/1", nil)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("DELETE a change: %d", res.StatusCode)
	}
}
