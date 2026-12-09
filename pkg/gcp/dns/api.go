package dns

import (
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

// Handler returns the HTTP handler for the Cloud DNS API:
//
//	/dns/v1/projects/{project}/...       (v1beta2 is served the same way)
//
// The Terraform endpoint is /v1/dns/ (pkg/iac): the Google provider's older
// DNS client takes "/dns/" out of the endpoint, and before 8.0 doesn't drop
// its version first on http://, which left http://localhost:PORTv1/. From
// /v1/dns/ that client sends /dns/v1/... before 8.0 and /v1/dns/v1/... from
// 8.0, and generated resources send /v1/dns/projects/...; all three are
// served.
func (s *Service) Handler() http.Handler {
	return http.HandlerFunc(s.serveHTTP)
}

const maxBody = 10 << 20

// call is one API request, with its project's database. The service lock is
// held for the length of the call.
type call struct {
	s       *Service
	method  string
	beta    bool
	q       url.Values
	body    []byte
	project string
	db      *sql.DB
}

// params is the decoded request body.
func (c *call) params() (doc, error) {
	d := doc{}
	if len(strings.TrimSpace(string(c.body))) == 0 {
		return d, nil
	}
	dec := json.NewDecoder(strings.NewReader(string(c.body)))
	dec.UseNumber()
	if err := dec.Decode(&d); err != nil {
		return nil, badRequest("Could not parse the request body as JSON: %v.", err)
	}
	return d, nil
}

func (s *Service) serveHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.EscapedPath()
	if p, ok := strings.CutPrefix(path, "/v1/dns/"); ok { // the Terraform endpoint, see Handler
		path = "/dns/" + p
		if strings.HasPrefix(p, "projects/") {
			path = "/dns/v1/" + p
		}
	}
	rest, ok := strings.CutPrefix(path, "/dns/")
	version, rest, _ := strings.Cut(rest, "/")
	if !ok || (version != "v1" && version != "v1beta2") {
		writeError(w, notFound("The requested URL %s was not found on this server.", r.URL.Path))
		return
	}
	segs, err := splitPath(rest)
	if err != nil {
		writeError(w, err)
		return
	}
	var body []byte
	if r.Body != nil {
		body, err = io.ReadAll(io.LimitReader(r.Body, maxBody))
		if err != nil {
			writeError(w, badRequest("Could not read the request body."))
			return
		}
	}
	if len(segs) < 2 || segs[0] != "projects" {
		writeError(w, notFound("The requested URL %s was not found on this server.", r.URL.Path))
		return
	}
	project := segs[1]
	if err := gcplocal.ValidateProjectID(project); err != nil {
		writeError(w, invalidValue("project", project))
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		writeError(w, err)
		return
	}
	c := &call{s: s, method: r.Method, beta: version == "v1beta2", q: r.URL.Query(), body: body, project: project, db: db}
	status, out, err := c.route(segs[2:])
	if err != nil {
		writeError(w, err)
		return
	}
	if out == nil {
		w.WriteHeader(status)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=UTF-8")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(out)
}

// splitPath splits an escaped path into unescaped segments, so a "*" written
// as "%2A" in a record name stays inside its segment.
func splitPath(escaped string) ([]string, error) {
	parts := strings.Split(strings.Trim(escaped, "/"), "/")
	for i, p := range parts {
		u, err := url.PathUnescape(p)
		if err != nil {
			return nil, badRequest("Invalid path segment %q.", p)
		}
		parts[i] = u
	}
	return parts, nil
}

func methodNotAllowed(method string) error {
	return &apiError{http.StatusMethodNotAllowed, "methodNotAllowed", "Method " + method + " isn't supported for this URL."}
}

// route runs one request under /projects/{project}/. It returns the status
// and the JSON body (nil for none).
func (c *call) route(segs []string) (int, any, error) {
	n := len(segs)
	if n == 0 {
		if c.method != http.MethodGet {
			return 0, nil, methodNotAllowed(c.method)
		}
		project := c.projectResource()
		if c.beta {
			return http.StatusOK, doc{"project": project}, nil
		}
		return http.StatusOK, project, nil
	}
	switch segs[0] {
	case "managedZones":
		switch {
		case n == 1:
			return c.collection(c.listZones, c.createZone)
		case n == 2:
			return c.item(segs[1], c.getZone, c.patchZone, c.updateZone, c.deleteZone)
		case segs[2] == "dnsKeys" && n == 3:
			return c.collection(func() (any, error) { return c.dnsKeys(segs[1], "") }, nil)
		case segs[2] == "dnsKeys" && n == 4:
			return c.item(segs[3], func(id string) (any, error) { return c.dnsKeys(segs[1], id) }, nil, nil, nil)
		case segs[2] == "rrsets" && n == 3:
			return c.collection(func() (any, error) { return c.listRRSets(segs[1]) }, func() (int, any, error) { return c.createRRSet(segs[1]) })
		case segs[2] == "rrsets" && n == 5:
			return c.item(segs[3]+"/"+segs[4],
				func(string) (any, error) { return c.getRRSet(segs[1], segs[3], segs[4]) },
				func(string) (int, any, error) { return c.patchRRSet(segs[1], segs[3], segs[4]) },
				nil,
				func(string) error { return c.deleteRRSet(segs[1], segs[3], segs[4]) })
		case segs[2] == "changes" && n == 3:
			return c.collection(func() (any, error) { return c.listChanges(segs[1]) }, func() (int, any, error) { return c.createChange(segs[1]) })
		case segs[2] == "changes" && n == 4:
			return c.item(segs[3], func(id string) (any, error) { return c.getChange(segs[1], id) }, nil, nil, nil)
		case segs[2] == "operations" && n == 3:
			return c.collection(func() (any, error) { return c.listOperations(segs[1]) }, nil)
		case segs[2] == "operations" && n == 4:
			return c.item(segs[3], func(id string) (any, error) { return c.getOperation(segs[1], id) }, nil, nil, nil)
		}
	case "policies":
		switch n {
		case 1:
			return c.collection(c.listPolicies, c.createPolicy)
		case 2:
			return c.item(segs[1], c.getPolicy, c.patchPolicy, c.updatePolicy, c.deletePolicy)
		}
	case "responsePolicies":
		switch {
		case n == 1:
			return c.collection(c.listResponsePolicies, c.createResponsePolicy)
		case n == 2:
			return c.item(segs[1], c.getResponsePolicy, c.patchResponsePolicy, c.updateResponsePolicy, c.deleteResponsePolicy)
		case segs[2] == "rules" && n == 3:
			return c.collection(func() (any, error) { return c.listRules(segs[1]) }, func() (int, any, error) { return c.createRule(segs[1]) })
		case segs[2] == "rules" && n == 4:
			return c.item(segs[3],
				func(id string) (any, error) { return c.getRule(segs[1], id) },
				func(id string) (int, any, error) { return c.patchRule(segs[1], id, true) },
				func(id string) (int, any, error) { return c.patchRule(segs[1], id, false) },
				func(id string) error { return c.deleteRule(segs[1], id) })
		}
	}
	return 0, nil, notImplemented("%s /%s isn't supported by gcp-local.", c.method, strings.Join(append([]string{"projects", c.project}, segs...), "/"))
}

// collection serves a resource's list (GET) and create (POST).
func (c *call) collection(list func() (any, error), create func() (int, any, error)) (int, any, error) {
	switch {
	case c.method == http.MethodGet && list != nil:
		out, err := list()
		return http.StatusOK, out, err
	case c.method == http.MethodPost && create != nil:
		return create()
	}
	return 0, nil, methodNotAllowed(c.method)
}

// item serves one resource: get, patch (PATCH), update (PUT) and delete.
func (c *call) item(name string, get func(string) (any, error), patch, update func(string) (int, any, error), del func(string) error) (int, any, error) {
	switch {
	case c.method == http.MethodGet && get != nil:
		out, err := get(name)
		return http.StatusOK, out, err
	case c.method == http.MethodPatch && patch != nil:
		return patch(name)
	case c.method == http.MethodPut && update != nil:
		return update(name)
	case c.method == http.MethodDelete && del != nil:
		return http.StatusNoContent, nil, del(name)
	}
	return 0, nil, methodNotAllowed(c.method)
}

// ---- Paging ----

// page returns the part of items a list request asks for: maxResults of them
// from pageToken (an offset), and the token for the next part.
func page[T any](items []T, q url.Values, defaultMax int) ([]T, string, error) {
	max, offset := defaultMax, 0
	if v := q.Get("maxResults"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			return nil, "", invalidValue("parameters.maxResults", v)
		}
		max = n
	}
	if v := q.Get("pageToken"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 || n > len(items) {
			return nil, "", invalidValue("parameters.pageToken", v)
		}
		offset = n
	}
	items = items[offset:]
	if len(items) <= max {
		return items, "", nil
	}
	return items[:max], strconv.Itoa(offset + max), nil
}

// ---- Responses ----

type errorBody struct {
	Error struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Errors  []struct {
			Message string `json:"message"`
			Domain  string `json:"domain"`
			Reason  string `json:"reason"`
		} `json:"errors"`
	} `json:"error"`
}

func writeError(w http.ResponseWriter, err error) {
	var ae *apiError
	if !errors.As(err, &ae) {
		ae = &apiError{http.StatusInternalServerError, "internalError", err.Error()}
	}
	var b errorBody
	b.Error.Code, b.Error.Message = ae.Code, ae.Message
	b.Error.Errors = append(b.Error.Errors, struct {
		Message string `json:"message"`
		Domain  string `json:"domain"`
		Reason  string `json:"reason"`
	}{ae.Message, "global", ae.Reason})
	w.Header().Set("Content-Type", "application/json; charset=UTF-8")
	w.WriteHeader(ae.Code)
	json.NewEncoder(w).Encode(b)
}

func listResponse(kind, field string, items any, next string) map[string]any {
	out := map[string]any{"kind": kind, field: items}
	if next != "" {
		out["nextPageToken"] = next
	}
	return out
}

func zoneNotFound(zone string) error {
	return notFound("The 'parameters.managedZone' resource named '%s' does not exist.", zone)
}
