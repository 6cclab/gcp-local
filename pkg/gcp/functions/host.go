package functions

import (
	"crypto/sha256"
	"fmt"
	"github.com/6cclab/stackyard/pkg/gcp/run"
	"net/http"
	"strings"
)

func functionHost(n functionName) string {
	hash := sha256.Sum256([]byte(n.Project))
	return fmt.Sprintf("%s-%x-%s.a.run.app", n.serviceID(), hash[:5], n.Location)
}

// ServeHost routes a function's Cloud Run host on either invocation port.
func (s *Service) ServeHost(w http.ResponseWriter, r *http.Request) bool {
	host, _, _ := strings.Cut(strings.ToLower(r.Host), ":")
	if !strings.HasSuffix(host, ".a.run.app") {
		return false
	}
	n, found := s.hostFunction(host)
	if !found {
		return false
	}
	s.serveHTTPBody(w, r, n, r.URL.Path)
	return true
}

func (s *Service) hostFunction(host string) (functionName, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, db := range s.dbs {
		recs, _ := s.listLocked(db, "")
		for _, rec := range recs {
			if n, err := parseFunctionName(rec.fn.Name); err == nil && host == functionHost(n) {
				return n, true
			}
		}
	}
	return functionName{}, false
}

// ServeHosting forwards the original path and query through the invocation checks.
func (s *Service) ServeHosting(w http.ResponseWriter, r *http.Request, project, region, id string, serviceID bool) {
	n := functionName{Project: project, Location: region, ID: id}
	if serviceID {
		s.mu.Lock()
		db, err := s.db(project)
		if err == nil {
			recs, _ := s.listLocked(db, n.parent()+"/functions/")
			for _, rec := range recs {
				if target, err := parseFunctionName(rec.fn.Name); err == nil && target.serviceID() == id {
					n = target
					break
				}
			}
		}
		s.mu.Unlock()
	}
	run.LoadBalancer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.serveHTTPBody(w, r, n, r.URL.Path)
	})).ServeHTTP(w, r)
}
