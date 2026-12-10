package gateway

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

// snConnection is a Service Networking private connection
// (servicenetworking.googleapis.com v1).
type snConnection struct {
	Network               string   `json:"network"`
	ReservedPeeringRanges []string `json:"reservedPeeringRanges,omitempty"`
	Peering               string   `json:"peering"`
	Service               string   `json:"service"`
}

// ServiceNetworkingHandler serves private services access connections, what
// google_service_networking_connection manages: create, list by network,
// update of the reserved ranges, and deleteConnection. Every change finishes
// at once. No VPC peering is made on the network. Connections are kept in the
// consumer network's project, under servicenetworking/SERVICE/NETWORK.
func (g *Gateway) ServiceNetworkingHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		if len(p) == 3 && p[0] == "v1" && p[1] == "operations" && r.Method == http.MethodGet {
			// Operations are done when they're returned; nothing polls for long.
			writeJSON(w, 200, map[string]any{"name": "operations/" + p[2], "done": true, "response": map[string]any{}})
			return
		}
		if len(p) < 4 || p[0] != "v1" || p[1] != "services" || p[3] != "connections" {
			writeError(w, http.StatusNotImplemented, "UNIMPLEMENTED", "gcp-local doesn't emulate this Service Networking API call: "+r.Method+" "+r.URL.Path+".")
			return
		}
		service := "services/" + p[2]
		switch {
		case len(p) == 4 && r.Method == http.MethodGet:
			network := r.URL.Query().Get("network")
			project, ok := g.snNetworkProject(w, network)
			if !ok {
				return
			}
			out := map[string]any{}
			if c, err := g.snGet(project, service, network); err == nil {
				out["connections"] = []snConnection{c}
			} else if !errors.Is(err, sql.ErrNoRows) {
				writeError(w, 500, "INTERNAL", err.Error())
				return
			}
			writeJSON(w, 200, out)
		case len(p) == 4 && r.Method == http.MethodPost, len(p) == 5 && p[4] == "-" && r.Method == http.MethodPatch:
			var in snConnection
			if !firebaseBody(w, r, &in) {
				return
			}
			project, ok := g.snNetworkProject(w, in.Network)
			if !ok {
				return
			}
			if len(in.ReservedPeeringRanges) == 0 {
				writeError(w, 400, "INVALID_ARGUMENT", "A connection needs at least one reserved peering range.")
				return
			}
			_, err := g.snGet(project, service, in.Network)
			exists := err == nil
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				writeError(w, 500, "INTERNAL", err.Error())
				return
			}
			if r.Method == http.MethodPost && exists {
				writeError(w, 400, "FAILED_PRECONDITION", "Cannot modify allocated ranges in CreateConnection. Please use UpdateConnection.")
				return
			}
			if r.Method == http.MethodPatch && !exists {
				writeError(w, 404, "NOT_FOUND", "The connection for "+in.Network+" was not found.")
				return
			}
			c := snConnection{Network: in.Network, ReservedPeeringRanges: slices.Clone(in.ReservedPeeringRanges), Peering: "servicenetworking-googleapis-com", Service: service}
			if err := g.snSet(project, service, c); err != nil {
				writeError(w, 500, "INTERNAL", err.Error())
				return
			}
			writeJSON(w, 200, map[string]any{"name": "operations/pssn." + randomHex(16), "done": true, "response": c})
		case len(p) == 5 && strings.HasSuffix(p[4], ":deleteConnection") && r.Method == http.MethodPost:
			var in struct {
				ConsumerNetwork string `json:"consumerNetwork"`
			}
			if !firebaseBody(w, r, &in) {
				return
			}
			project, ok := g.snNetworkProject(w, in.ConsumerNetwork)
			if !ok {
				return
			}
			var res sql.Result
			db, err := g.firebaseDB(project)
			if err == nil {
				res, err = db.Exec("DELETE FROM firebase_resources WHERE name = ?", snKey(service, in.ConsumerNetwork))
			}
			if err != nil {
				writeError(w, 500, "INTERNAL", err.Error())
				return
			}
			if n, _ := res.RowsAffected(); n == 0 {
				writeError(w, 404, "NOT_FOUND", "The connection for "+in.ConsumerNetwork+" was not found.")
				return
			}
			writeJSON(w, 200, map[string]any{"name": "operations/pssn." + randomHex(16), "done": true, "response": map[string]any{}})
		default:
			http.NotFound(w, r)
		}
	})
}

// snNetworkProject resolves the project of projects/NUMBER/global/networks/NAME,
// the network form this API uses.
func (g *Gateway) snNetworkProject(w http.ResponseWriter, network string) (string, bool) {
	p := strings.Split(network, "/")
	if len(p) != 5 || p[0] != "projects" || p[2] != "global" || p[3] != "networks" || p[4] == "" {
		writeError(w, 400, "INVALID_ARGUMENT", "Invalid network "+network+": use projects/PROJECT_NUMBER/global/networks/NETWORK.")
		return "", false
	}
	project, ok := gcplocal.ResolveProject(g.stateDir, p[1])
	if !ok {
		writeError(w, 403, "PERMISSION_DENIED", "Project "+p[1]+" not found or permission denied.")
	}
	return project, ok
}

func snKey(service, network string) string {
	return "servicenetworking/" + service + "/" + network
}

func (g *Gateway) snGet(project, service, network string) (snConnection, error) {
	var c snConnection
	db, err := g.firebaseDB(project)
	if err != nil {
		return c, err
	}
	body, err := firebaseGet(db, snKey(service, network))
	if err == nil {
		err = json.Unmarshal(body, &c)
	}
	return c, err
}

func (g *Gateway) snSet(project, service string, c snConnection) error {
	db, err := g.firebaseDB(project)
	if err != nil {
		return err
	}
	return firebaseSet(db, snKey(service, c.Network), c)
}
