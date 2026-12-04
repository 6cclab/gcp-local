package s3

import (
	"encoding/xml"
	"net/http"
	"strconv"
	"strings"
)

type corsRule struct {
	AllowedOrigins []string `xml:"AllowedOrigin"`
	AllowedMethods []string `xml:"AllowedMethod"`
	AllowedHeaders []string `xml:"AllowedHeader"`
	ExposeHeaders  []string `xml:"ExposeHeader"`
	MaxAgeSeconds  int      `xml:"MaxAgeSeconds"`
}

type corsConfiguration struct {
	Rules []corsRule `xml:"CORSRule"`
}

// wildcardMatch matches s against a pattern with at most one "*", as S3's
// CORS origins and headers allow.
func wildcardMatch(pattern, s string, fold bool) bool {
	if fold {
		pattern, s = strings.ToLower(pattern), strings.ToLower(s)
	}
	before, after, star := strings.Cut(pattern, "*")
	if !star {
		return pattern == s
	}
	return len(s) >= len(before)+len(after) && strings.HasPrefix(s, before) && strings.HasSuffix(s, after)
}

// matchCORS finds the first rule that allows a request from origin with
// method and the request headers listed: S3 uses the first match.
func matchCORS(rules []corsRule, origin, method string, headers []string) *corsRule {
	for i, r := range rules {
		originOK, methodOK := false, false
		for _, o := range r.AllowedOrigins {
			if wildcardMatch(o, origin, false) {
				originOK = true
				break
			}
		}
		for _, m := range r.AllowedMethods {
			if strings.EqualFold(m, method) {
				methodOK = true
				break
			}
		}
		if !originOK || !methodOK {
			continue
		}
		headersOK := true
		for _, h := range headers {
			h = strings.TrimSpace(h)
			if h == "" {
				continue
			}
			allowed := false
			for _, a := range r.AllowedHeaders {
				if wildcardMatch(a, h, true) {
					allowed = true
					break
				}
			}
			if !allowed {
				headersOK = false
				break
			}
		}
		if headersOK {
			return &rules[i]
		}
	}
	return nil
}

func (s *Service) corsRules(rq *req) ([]corsRule, bool) {
	data, ok, err := s.st.config(rq.ctx, s.st.db, rq.bucket, "cors")
	if err != nil || !ok {
		return nil, false
	}
	var cfg corsConfiguration
	if xml.Unmarshal(data, &cfg) != nil {
		return nil, false
	}
	return cfg.Rules, true
}

func allowOrigin(rule *corsRule, origin string) string {
	for _, o := range rule.AllowedOrigins {
		if o == "*" {
			return "*"
		}
	}
	return origin
}

// preflight answers a browser's CORS preflight from the bucket's rules.
func (s *Service) preflight(w http.ResponseWriter, rq *req) {
	origin := rq.r.Header.Get("Origin")
	method := rq.r.Header.Get("Access-Control-Request-Method")
	if origin == "" || method == "" {
		writeError(w, rq.r, s3Errorf(400, "BadRequest", "Insufficient information. Origin request header needed."))
		return
	}
	if _, err := s.ownedBucket(rq); err != nil {
		writeError(w, rq.r, err)
		return
	}
	rules, ok := s.corsRules(rq)
	if !ok {
		writeError(w, rq.r, s3Errorf(403, "AccessForbidden", "CORSResponse: CORS is not enabled for this bucket."))
		return
	}
	var headers []string
	if h := rq.r.Header.Get("Access-Control-Request-Headers"); h != "" {
		headers = strings.Split(h, ",")
	}
	rule := matchCORS(rules, origin, method, headers)
	if rule == nil {
		writeError(w, rq.r, s3Errorf(403, "AccessForbidden", "CORSResponse: This CORS request is not allowed. This is usually because the evalution of Origin, request method / Access-Control-Request-Method or Access-Control-Request-Headers are not whitelisted by the resource's CORS spec."))
		return
	}
	h := w.Header()
	h.Set("Access-Control-Allow-Origin", allowOrigin(rule, origin))
	h.Set("Access-Control-Allow-Methods", strings.Join(rule.AllowedMethods, ", "))
	if v := rq.r.Header.Get("Access-Control-Request-Headers"); v != "" {
		h.Set("Access-Control-Allow-Headers", v)
	}
	if len(rule.ExposeHeaders) > 0 {
		h.Set("Access-Control-Expose-Headers", strings.Join(rule.ExposeHeaders, ", "))
	}
	if rule.MaxAgeSeconds > 0 {
		h.Set("Access-Control-Max-Age", strconv.Itoa(rule.MaxAgeSeconds))
	}
	h.Set("Vary", "Origin, Access-Control-Request-Headers, Access-Control-Request-Method")
	w.WriteHeader(200)
}

// addCORS adds the CORS headers to a browser's actual request when a rule
// allows it.
func (s *Service) addCORS(w http.ResponseWriter, rq *req) {
	origin := rq.r.Header.Get("Origin")
	if origin == "" || rq.bucket == "" {
		return
	}
	rules, ok := s.corsRules(rq)
	if !ok {
		return
	}
	rule := matchCORS(rules, origin, rq.r.Method, nil)
	if rule == nil {
		return
	}
	h := w.Header()
	h.Set("Access-Control-Allow-Origin", allowOrigin(rule, origin))
	h.Set("Access-Control-Allow-Methods", strings.Join(rule.AllowedMethods, ", "))
	if len(rule.ExposeHeaders) > 0 {
		h.Set("Access-Control-Expose-Headers", strings.Join(rule.ExposeHeaders, ", "))
	}
	h.Set("Vary", "Origin, Access-Control-Request-Headers, Access-Control-Request-Method")
}
