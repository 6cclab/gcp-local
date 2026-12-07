package gateway

import (
	"testing"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

// The calls google_service_networking_connection makes.
func TestServiceNetworkingConnection(t *testing.T) {
	stateDir := t.TempDir()
	// The network's project has state, as it does once the network exists:
	// a project number resolves only to a project gcp-local knows.
	db, err := gcplocal.OpenProjectDB(stateDir, "my-project")
	if err != nil {
		t.Fatal(err)
	}
	db.Close()
	g := New(stateDir)
	t.Cleanup(func() { g.Close() })
	g.Mount("service_networking", g.ServiceNetworkingHandler())
	const base = "/service_networking/v1/services/servicenetworking.googleapis.com/connections"
	network := "projects/" + gcplocal.ProjectNumber("my-project") + "/global/networks/vpc"

	if code, list := get(t, g, "GET", base+"?network="+network); code != 200 || list["connections"] != nil {
		t.Fatalf("empty list: %d %v", code, list)
	}
	code, op := send(t, g, "POST", base, `{"network":"`+network+`","reservedPeeringRanges":["private-ip"]}`)
	if code != 200 || op["done"] != true {
		t.Fatalf("create: %d %v", code, op)
	}
	if code, _ := send(t, g, "POST", base, `{"network":"`+network+`","reservedPeeringRanges":["other"]}`); code != 400 {
		t.Fatalf("second create: %d", code)
	}
	code, list := get(t, g, "GET", base+"?network="+network)
	conns, _ := list["connections"].([]any)
	if code != 200 || len(conns) != 1 {
		t.Fatalf("list: %d %v", code, list)
	}
	c := conns[0].(map[string]any)
	if c["network"] != network || c["peering"] != "servicenetworking-googleapis-com" || c["reservedPeeringRanges"].([]any)[0] != "private-ip" {
		t.Fatalf("connection: %v", c)
	}

	if code, _ := send(t, g, "PATCH", base+"/-?updateMask=reservedPeeringRanges&force=true", `{"network":"`+network+`","reservedPeeringRanges":["a","b"]}`); code != 200 {
		t.Fatalf("patch: %d", code)
	}
	_, list = get(t, g, "GET", base+"?network="+network)
	if ranges := list["connections"].([]any)[0].(map[string]any)["reservedPeeringRanges"].([]any); len(ranges) != 2 {
		t.Fatalf("ranges after patch: %v", ranges)
	}

	if code, _ := send(t, g, "POST", base+"/servicenetworking-googleapis-com:deleteConnection", `{"consumerNetwork":"`+network+`"}`); code != 200 {
		t.Fatalf("delete: %d", code)
	}
	if code, _ := send(t, g, "POST", base+"/servicenetworking-googleapis-com:deleteConnection", `{"consumerNetwork":"`+network+`"}`); code != 404 {
		t.Fatalf("delete again: %d", code)
	}
	if code, _ := send(t, g, "POST", base, `{"network":"vpc","reservedPeeringRanges":["x"]}`); code != 400 {
		t.Fatalf("bad network: %d", code)
	}
}
