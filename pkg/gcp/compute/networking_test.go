package compute

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	compute "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/api/iterator"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

// call sends a JSON request to the Compute API and decodes the answer.
func (e *env) call(method, path, body string) (int, map[string]any) {
	e.t.Helper()
	url := e.srv.URL + "/compute/v1/projects/my-project"
	if path != "" {
		url += "/" + path
	}
	req, _ := http.NewRequest(method, url, strings.NewReader(body))
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer res.Body.Close()
	var out map[string]any
	json.NewDecoder(res.Body).Decode(&out)
	return res.StatusCode, out
}

func (e *env) mustCall(method, path, body string) map[string]any {
	e.t.Helper()
	code, out := e.call(method, path, body)
	if code != 200 {
		e.t.Fatalf("%s %s: %d %v", method, path, code, out)
	}
	return out
}

func TestSubnetworksAndAddresses(t *testing.T) {
	e := newEnv(t)
	e.mustCall("POST", "global/networks", `{"name":"main","autoCreateSubnetworks":false}`)
	net := e.mustCall("GET", "global/networks/main", "")
	if net["mtu"] != float64(1460) || net["routingConfig"].(map[string]any)["routingMode"] != "REGIONAL" {
		t.Errorf("network defaults: %v", net)
	}

	// In order: the duplicate comes after the original.
	for _, c := range []struct {
		body string
		want int
	}{
		{`{"name":"bad","network":"global/networks/main","ipCidrRange":"10.0.0.1/24"}`, 400}, // host bits set
		{`{"name":"bad","network":"global/networks/main","ipCidrRange":"not-a-range"}`, 400},
		{`{"name":"bad","network":"global/networks/main","ipCidrRange":"10.0.0.0/30"}`, 400}, // too small
		{`{"name":"bad","network":"global/networks/nope","ipCidrRange":"10.0.0.0/24"}`, 404},
		{`{"name":"tiny","network":"global/networks/main","ipCidrRange":"10.9.0.0/29"}`, 200},
		{`{"name":"apps","network":"global/networks/main","ipCidrRange":"10.0.0.0/24"}`, 200},
		{`{"name":"apps","network":"global/networks/main","ipCidrRange":"10.1.0.0/24"}`, 409},
	} {
		if code, out := e.call("POST", "regions/europe-west1/subnetworks", c.body); code != c.want {
			t.Errorf("%s: %d %v", c.body, code, out)
		}
	}
	sn := e.mustCall("GET", "regions/europe-west1/subnetworks/apps", "")
	if sn["gatewayAddress"] != "10.0.0.1" || sn["privateIpGoogleAccess"] != false || sn["stackType"] != "IPV4_ONLY" {
		t.Errorf("subnetwork defaults: %v", sn)
	}

	// Internal addresses take the next free IP after the gateway.
	for i, want := range []string{"10.9.0.2", "10.9.0.3", "10.9.0.4", "10.9.0.5", "10.9.0.6"} {
		e.mustCall("POST", "regions/europe-west1/addresses", `{"name":"a`+string(rune('0'+i))+`","addressType":"INTERNAL","subnetwork":"regions/europe-west1/subnetworks/tiny"}`)
		if got := e.mustCall("GET", "regions/europe-west1/addresses/a"+string(rune('0'+i)), "")["address"]; got != want {
			t.Errorf("address %d: %v, want %s", i, got, want)
		}
	}
	// .7 is the broadcast address: the /29 is full.
	if code, _ := e.call("POST", "regions/europe-west1/addresses", `{"name":"full","addressType":"INTERNAL","subnetwork":"regions/europe-west1/subnetworks/tiny"}`); code != 429 {
		t.Errorf("a full subnetwork: %d", code)
	}
	if got := e.mustCall("POST", "regions/europe-west1/addresses", `{"name":"ext"}`); got["status"] != "DONE" {
		t.Errorf("external address: %v", got)
	}
	if got := e.mustCall("GET", "regions/europe-west1/addresses/ext", "")["address"]; got != "127.0.0.1" {
		t.Errorf("external address IP: %v", got)
	}
	// A range for private services is internal.
	e.mustCall("POST", "global/addresses", `{"name":"psa","purpose":"VPC_PEERING","prefixLength":16,"network":"global/networks/main"}`)
	if got := e.mustCall("GET", "global/addresses/psa", ""); !strings.HasPrefix(got["address"].(string), "10.") || got["addressType"] != "INTERNAL" {
		t.Errorf("peering range: %v", got)
	}

	prefix, err := e.svc.SQLPrivateRange(project, "projects/"+project+"/global/networks/main", "psa")
	if err != nil || !prefix.IsValid() || prefix.Bits() != 16 || !strings.HasPrefix(prefix.String(), "10.") {
		t.Fatalf("Cloud SQL private range: %s, %v", prefix, err)
	}
	if _, err := e.svc.SQLPrivateRange(project, "projects/"+project+"/global/networks/main", "missing"); err == nil {
		t.Fatal("unreserved peering range was accepted")
	}

	for _, check := range []struct {
		network, rangeName string
		private, ok        bool
	}{
		{"global/networks/main", "", false, true},
		{"global/networks/missing", "", false, false},
		{"global/networks/main", "psa", true, true},
		{"global/networks/main", "missing", true, false},
	} {
		err := e.svc.CheckServiceNetwork(project, check.network, check.rangeName, check.private)
		if (err == nil) != check.ok {
			t.Errorf("network validation for %+v: %v", check, err)
		}
	}

	// The network can't go while a subnetwork or address uses it.
	if code, out := e.call("DELETE", "global/networks/main", ""); code != 400 || !strings.Contains(out["error"].(map[string]any)["message"].(string), "already being used") {
		t.Errorf("deleting a network in use: %d %v", code, out)
	}
}

func TestFirewallsAndRouters(t *testing.T) {
	e := newEnv(t)
	e.mustCall("POST", "global/networks", `{"name":"main","autoCreateSubnetworks":false}`)

	e.mustCall("POST", "global/firewalls", `{"name":"in","network":"global/networks/main","allowed":[{"IPProtocol":"tcp","ports":["22"]}]}`)
	fw := e.mustCall("GET", "global/firewalls/in", "")
	if fw["direction"] != "INGRESS" || fw["priority"] != float64(1000) || fw["sourceRanges"].([]any)[0] != "0.0.0.0/0" {
		t.Errorf("ingress defaults: %v", fw)
	}
	e.mustCall("POST", "global/firewalls", `{"name":"out","network":"global/networks/main","direction":"EGRESS","denied":[{"IPProtocol":"all"}]}`)
	if fw := e.mustCall("GET", "global/firewalls/out", ""); fw["destinationRanges"].([]any)[0] != "0.0.0.0/0" {
		t.Errorf("egress defaults: %v", fw)
	}
	if code, _ := e.call("POST", "global/firewalls", `{"name":"both","network":"global/networks/main","allowed":[{"IPProtocol":"tcp"}],"denied":[{"IPProtocol":"udp"}]}`); code != 400 {
		t.Errorf("allowed and denied: %d", code)
	}

	// Cloud NAT lives on the router; a patch replaces the list.
	e.mustCall("POST", "regions/europe-west1/routers", `{"name":"r","network":"global/networks/main","nats":[{"name":"a"},{"name":"b"}]}`)
	r := e.mustCall("GET", "regions/europe-west1/routers/r", "")
	nat := r["nats"].([]any)[0].(map[string]any)
	if nat["udpIdleTimeoutSec"] != float64(30) || nat["natIpAllocateOption"] != "AUTO_ONLY" {
		t.Errorf("NAT defaults: %v", nat)
	}
	e.mustCall("PATCH", "regions/europe-west1/routers/r", `{"nats":[{"name":"b","udpIdleTimeoutSec":60}]}`)
	r = e.mustCall("GET", "regions/europe-west1/routers/r", "")
	if nats := r["nats"].([]any); len(nats) != 1 || nats[0].(map[string]any)["udpIdleTimeoutSec"] != float64(60) {
		t.Errorf("after the patch: %v", r["nats"])
	}
}

func TestPeering(t *testing.T) {
	e := newEnv(t)
	e.mustCall("POST", "global/networks", `{"name":"a","autoCreateSubnetworks":false}`)
	e.mustCall("POST", "global/networks", `{"name":"b","autoCreateSubnetworks":false}`)
	e.mustCall("POST", "global/networks", `{"name":"c","autoCreateSubnetworks":false}`)
	state := func(network string) string {
		ps, _ := e.mustCall("GET", "global/networks/"+network, "")["peerings"].([]any)
		if len(ps) == 0 {
			return "none"
		}
		return ps[0].(map[string]any)["state"].(string)
	}

	// One side alone is inactive, even when the other network peers with a
	// third; both sides make it active.
	e.mustCall("POST", "global/networks/b/addPeering", `{"networkPeering":{"name":"b-c","network":"global/networks/c"}}`)
	e.mustCall("POST", "global/networks/a/addPeering", `{"networkPeering":{"name":"a-b","network":"global/networks/b"}}`)
	if state("a") != "INACTIVE" {
		t.Errorf("one side: %s", state("a"))
	}
	e.mustCall("POST", "global/networks/b/removePeering", `{"name":"b-c"}`)
	e.mustCall("POST", "global/networks/b/addPeering", `{"networkPeering":{"name":"b-a","network":"projects/my-project/global/networks/a"}}`)
	if state("a") != "ACTIVE" || state("b") != "ACTIVE" {
		t.Errorf("both sides: %s %s", state("a"), state("b"))
	}
	// Removing one side leaves the other inactive.
	e.mustCall("POST", "global/networks/b/removePeering", `{"name":"b-a"}`)
	if state("a") != "INACTIVE" || state("b") != "none" {
		t.Errorf("after removing: %s %s", state("a"), state("b"))
	}
	if code, _ := e.call("POST", "global/networks/a/addPeering", `{"networkPeering":{"name":"a-b","network":"global/networks/b"}}`); code != 409 {
		t.Errorf("a duplicate peering: %d", code)
	}
}

func TestRegionsZonesAndProject(t *testing.T) {
	e := newEnv(t)
	zc, err := compute.NewZonesRESTClient(e.ctx, e.opts...)
	if err != nil {
		t.Fatal(err)
	}
	defer zc.Close()
	// data "google_compute_zones" filters by region.
	var names []string
	it := zc.List(e.ctx, &computepb.ListZonesRequest{Project: project, Filter: strp("(region eq \".*/regions/europe-west1\") (status eq UP)")})
	for {
		z, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, z.GetName())
	}
	if strings.Join(names, ",") != "europe-west1-b,europe-west1-c,europe-west1-d" {
		t.Errorf("zones: %v", names)
	}
	if code, _ := e.call("GET", "regions/mars-north1", ""); code != 404 {
		t.Errorf("unknown region: %d", code)
	}
	if r := e.mustCall("GET", "regions/us-central1", ""); len(r["zones"].([]any)) != 4 {
		t.Errorf("us-central1: %v", r)
	}
	p := e.mustCall("GET", "", "")
	// Reading it gives the project state, so its number resolves (for the
	// default service account's lookup in IAM).
	if id, ok := gcplocal.ResolveProject(e.dir, gcplocal.ProjectNumber(project)); !ok || id != project {
		t.Errorf("after reading the project, its number resolves to %q %v", id, ok)
	}
	if p["defaultServiceAccount"] != gcplocal.ProjectNumber(project)+"-compute@developer.gserviceaccount.com" {
		t.Errorf("project: %v", p)
	}
}

func strp(s string) *string { return &s }

func TestSubnetPatchClearsSecondaryRanges(t *testing.T) {
	e := newEnv(t)
	e.mustCall("POST", "global/networks", `{"name":"main","autoCreateSubnetworks":false}`)
	for _, value := range []string{"[]", "null"} {
		e.mustCall("POST", "regions/europe-west1/subnetworks", `{"name":"workloads","network":"global/networks/main","ipCidrRange":"10.10.0.0/24","secondaryIpRanges":[{"rangeName":"pods","ipCidrRange":"10.20.0.0/24"}]}`)
		e.mustCall("PATCH", "regions/europe-west1/subnetworks/workloads", `{"secondaryIpRanges":`+value+`}`)
		e.mustCall("POST", "regions/europe-west1/subnetworks", `{"name":"reuse","network":"global/networks/main","ipCidrRange":"10.20.0.0/24"}`)
		e.mustCall("DELETE", "regions/europe-west1/subnetworks/reuse", "")
		e.mustCall("DELETE", "regions/europe-west1/subnetworks/workloads", "")
	}
}
