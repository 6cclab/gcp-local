package apigateway

import (
	"context"
	"net/http"
	"strings"
	"sync"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
)

// Custom domain names are served over plain HTTP: aws-local doesn't terminate
// TLS or check certificates. A request whose Host is a domain name (or the
// name followed by .localhost) is routed through the domain's base path
// mappings (REST) or API mappings (HTTP and WebSocket APIs) to an API and
// stage, with the mapping's path taken off.

type ctxKey int

const infoKey ctxKey = 0

// target is the API, stage and path a custom domain's mapping chose.
type target struct {
	apiID, stage, path string
	loc                location
}

// reqInfo is what routing learned about a request before an API serves it.
type reqInfo struct {
	// target is set when a custom domain's mapping chose the API.
	target *target
	domain string
}

func withInfo(r *http.Request, info reqInfo) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), infoKey, info))
}

func infoOf(r *http.Request) reqInfo {
	info, _ := r.Context().Value(infoKey).(reqInfo)
	return info
}

// domainIndex is the set of domain names in every account, kept so the edge
// can tell a custom domain's host from any other host without reading the
// databases on every request. Creating or deleting a domain drops it.
type domainIndex struct {
	mu     sync.Mutex
	loaded bool
	names  map[string]bool
}

func (d *domainIndex) invalidate() {
	d.mu.Lock()
	d.loaded = false
	d.mu.Unlock()
}

func (s *Service) domainNames() map[string]bool {
	d := &s.domains
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.loaded {
		return d.names
	}
	names := map[string]bool{}
	accounts, err := awslocal.ListAccounts(s.stateDir)
	if err == nil {
		for _, account := range accounts {
			db, err := s.dbs.For(account)
			if err != nil {
				continue
			}
			rows, err := db.Query(`SELECT id FROM apigw WHERE kind IN ('domain', 'httpdomain')`)
			if err != nil {
				continue
			}
			for rows.Next() {
				var name string
				if rows.Scan(&name) == nil {
					names[strings.ToLower(name)] = true
				}
			}
			rows.Close()
		}
	}
	d.names, d.loaded = names, true
	return names
}

// domainOfHost is the custom domain name a host stands for: the name
// itself, or the name with .localhost after it.
func (s *Service) domainOfHost(host string) (string, bool) {
	if gatewayHost(host) {
		return "", false
	}
	names := s.domainNames()
	if len(names) == 0 {
		return "", false
	}
	if names[host] {
		return host, true
	}
	if name, ok := strings.CutSuffix(host, ".localhost"); ok && names[name] {
		return name, true
	}
	return "", false
}

// pickMapping chooses the mapping whose key is the longest prefix of path, on
// whole path segments. The key "" (or "(none)") matches every path and loses
// to any other match. It returns the index of the key and the path after it.
func pickMapping(keys []string, path string) (int, string, bool) {
	path = "/" + strings.TrimLeft(path, "/")
	best, bestLen := -1, -1
	for i, key := range keys {
		key = strings.Trim(key, "/")
		if key == "(none)" {
			key = ""
		}
		var matches bool
		switch {
		case key == "":
			matches = true
		default:
			matches = path == "/"+key || strings.HasPrefix(path, "/"+key+"/")
		}
		if matches && len(key) > bestLen {
			best, bestLen = i, len(key)
		}
	}
	if best < 0 {
		return -1, "", false
	}
	rest := path
	if bestLen > 0 {
		rest = strings.TrimPrefix(path, "/"+strings.Trim(keys[best], "/"))
		if rest == "" {
			rest = "/"
		}
	}
	return best, rest, true
}

// serveDomain serves a request that came in on a custom domain name.
func (s *Service) serveDomain(w http.ResponseWriter, r *http.Request, name string) {
	if !s.begin() {
		writeMessage(w, 503, "Service Unavailable")
		return
	}
	t, kind, err := s.resolveDomain(name, r.URL.EscapedPath())
	s.active.Done()
	if err != nil {
		writeMessage(w, 500, "Internal server error")
		return
	}
	if t == nil {
		writeMessage(w, 403, "Forbidden")
		return
	}
	r = withInfo(r, reqInfo{target: t, domain: name})
	if kind == "rest" {
		s.serveStage(w, r)
		return
	}
	if !s.serveHTTPAPI(w, r) {
		writeMessage(w, 403, "Forbidden")
	}
}

// resolveDomain finds the API a path on a domain maps to. kind is "rest" or
// "http" (HTTP and WebSocket APIs).
func (s *Service) resolveDomain(name, escapedPath string) (*target, string, error) {
	accounts, err := awslocal.ListAccounts(s.stateDir)
	if err != nil {
		return nil, "", err
	}
	for _, account := range accounts {
		db, err := s.dbs.For(account)
		if err != nil {
			return nil, "", err
		}
		for _, kind := range []string{"domain", "httpdomain"} {
			var region string
			if db.QueryRow(`SELECT region FROM apigw WHERE kind=? AND id=?`, kind, name).Scan(&region) != nil {
				continue
			}
			st := store{db, region}
			loc := location{account, region}
			if kind == "domain" {
				t, err := restMapping(st, loc, name, escapedPath)
				return t, "rest", err
			}
			t, err := httpMapping(st, loc, name, escapedPath)
			return t, "http", err
		}
	}
	return nil, "", nil
}

func restMapping(st store, loc location, name, path string) (*target, error) {
	rows, err := st.list("basepath", name)
	if err != nil {
		return nil, err
	}
	keys := make([]string, len(rows))
	for i, row := range rows {
		keys[i] = str(row, "basePath")
	}
	i, rest, ok := pickMapping(keys, path)
	if !ok {
		return nil, nil
	}
	m := rows[i]
	stage := str(m, "stage")
	if stage == "" {
		// A mapping with no stage takes the stage from the path.
		first, remainder, _ := strings.Cut(strings.TrimPrefix(rest, "/"), "/")
		stage, rest = first, "/"+remainder
		if stage == "" {
			return nil, nil
		}
	}
	return &target{apiID: str(m, "restApiId"), stage: stage, path: rest, loc: loc}, nil
}

func httpMapping(st store, loc location, name, path string) (*target, error) {
	d, err := st.get("httpdomain", "", name)
	if err != nil {
		return nil, err
	}
	rows := httpRows(obj(d, "_apimappings"))
	keys := make([]string, len(rows))
	for i, row := range rows {
		keys[i] = str(row, "apiMappingKey")
	}
	i, rest, ok := pickMapping(keys, path)
	if !ok {
		return nil, nil
	}
	return &target{apiID: str(rows[i], "apiId"), stage: str(rows[i], "stage"), path: rest, loc: loc}, nil
}

// gatewayHost reports whether host is one of the default execute-api names.
func gatewayHost(host string) bool {
	return strings.Contains(host, ".execute-api.") && strings.HasSuffix(host, ".localhost")
}
