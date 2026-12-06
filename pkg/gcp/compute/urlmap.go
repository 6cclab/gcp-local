package compute

// URL map routing, as an external Application Load Balancer does it: the
// host picks a path matcher (or the map's defaults), whose route rules (by
// priority) or path rules (longest match) pick a service, a redirect or a
// weighted split, with rewrites and header changes on the way.

import (
	"net"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"cloud.google.com/go/compute/apiv1/computepb"
)

// decision is where a request goes.
type decision struct {
	Action   *computepb.HttpRouteAction
	Captures map[string]string
	Service  string // a backend service or bucket's self link
	Redirect *computepb.HttpRedirectAction
	Rewrite  *computepb.UrlRewrite
	// Prefix is the part of the path the rule matched, which prefix
	// rewrites and redirects replace.
	Prefix  string
	Headers []*computepb.HttpHeaderAction // outermost first
	Timeout float64                       // seconds; 0 means the backend's
}

// route decides where a request goes. pick chooses among weighted backends:
// given the total weight, it returns a number in [0, total).
func route(m *computepb.UrlMap, host, path string, h http.Header, query url.Values, pick func(total int) int) decision {
	d := decision{}
	if m.HeaderAction != nil {
		d.Headers = append(d.Headers, m.HeaderAction)
	}
	pm := matcherFor(m, host)
	if pm == nil {
		return finish(d, m.GetDefaultService(), m.DefaultUrlRedirect, m.DefaultRouteAction, pick)
	}
	if pm.HeaderAction != nil {
		d.Headers = append(d.Headers, pm.HeaderAction)
	}

	rules := append([]*computepb.HttpRouteRule{}, pm.RouteRules...)
	sort.SliceStable(rules, func(i, j int) bool { return rules[i].GetPriority() < rules[j].GetPriority() })
	for _, rr := range rules {
		for _, mr := range rr.MatchRules {
			prefix, ok := matchRule(mr, path, h, query)
			if !ok {
				continue
			}
			d.Prefix = prefix
			if mr.PathTemplateMatch != nil {
				re, _ := pathTemplate(mr.GetPathTemplateMatch())
				d.Captures = templateCaptures(re, path)
			}
			if rr.HeaderAction != nil {
				d.Headers = append(d.Headers, rr.HeaderAction)
			}
			return finish(d, rr.GetService(), rr.UrlRedirect, rr.RouteAction, pick)
		}
	}
	if pr, prefix := longestPath(pm.PathRules, path); pr != nil {
		d.Prefix = prefix
		return finish(d, pr.GetService(), pr.UrlRedirect, pr.RouteAction, pick)
	}
	return finish(d, pm.GetDefaultService(), pm.DefaultUrlRedirect, pm.DefaultRouteAction, pick)
}

// finish fills in a rule's action.
func finish(d decision, service string, redirect *computepb.HttpRedirectAction, action *computepb.HttpRouteAction, pick func(int) int) decision {
	d.Service, d.Redirect = service, redirect
	if action == nil {
		return d
	}
	d.Action = action
	d.Rewrite = action.UrlRewrite
	if action.Timeout != nil {
		d.Timeout = float64(action.Timeout.GetSeconds()) + float64(action.Timeout.GetNanos())/1e9
	}
	if ws := action.WeightedBackendServices; len(ws) > 0 {
		total := 0
		for _, w := range ws {
			total += int(w.GetWeight())
		}
		chosen := ws[0]
		if total > 0 {
			n := pick(total)
			for _, w := range ws {
				if n < int(w.GetWeight()) {
					chosen = w
					break
				}
				n -= int(w.GetWeight())
			}
		}
		d.Service = chosen.GetBackendService()
		if chosen.HeaderAction != nil {
			d.Headers = append(d.Headers, chosen.HeaderAction)
		}
	}
	return d
}

// matcherFor picks the path matcher of the host rule that matches host:
// an exact host first, then the longest wildcard, then "*". A host ending
// in .localhost also matches without it, so api.example.com.localhost
// reaches the rules for api.example.com.
func matcherFor(m *computepb.UrlMap, host string) *computepb.PathMatcher {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.ToLower(host)
	best, bestScore := "", -1
	for _, candidate := range []string{host, strings.TrimSuffix(host, ".localhost")} {
		for _, hr := range m.HostRules {
			for _, pattern := range hr.Hosts {
				if score := hostScore(strings.ToLower(pattern), candidate); score > bestScore {
					best, bestScore = hr.GetPathMatcher(), score
				}
			}
		}
	}
	for _, pm := range m.PathMatchers {
		if bestScore >= 0 && pm.GetName() == best {
			return pm
		}
	}
	return nil
}

// hostScore ranks how well a host rule pattern matches: -1 not at all, 0 for
// "*", the pattern's length for a wildcard, and more for an exact match.
func hostScore(pattern, host string) int {
	switch {
	case pattern == host:
		return 1 << 20
	case pattern == "*":
		return 0
	case strings.HasPrefix(pattern, "*") && strings.HasSuffix(host, pattern[1:]) && len(host) > len(pattern)-1:
		return len(pattern)
	}
	return -1
}

// longestPath picks the path rule with the longest matching path. "/a/*"
// matches /a/ and below; "/a" matches only /a. It returns the matched
// prefix: what a prefix rewrite replaces.
func longestPath(rules []*computepb.PathRule, path string) (*computepb.PathRule, string) {
	var best *computepb.PathRule
	bestPrefix, bestLen := "", -1
	for _, pr := range rules {
		for _, p := range pr.Paths {
			prefix, ok := "", false
			if base, wild := strings.CutSuffix(p, "*"); wild {
				prefix, ok = base, strings.HasPrefix(path, base)
			} else {
				prefix, ok = p, path == p
			}
			if ok && len(p) > bestLen {
				best, bestPrefix, bestLen = pr, prefix, len(p)
			}
		}
	}
	return best, bestPrefix
}

// matchRule checks a route rule's match: the path, then every header and
// query parameter condition. It returns the matched prefix.
func matchRule(mr *computepb.HttpRouteRuleMatch, path string, h http.Header, query url.Values) (string, bool) {
	p, cmp := path, mr.GetPrefixMatch()
	full := mr.GetFullPathMatch()
	if mr.GetIgnoreCase() {
		p, cmp, full = strings.ToLower(p), strings.ToLower(cmp), strings.ToLower(full)
	}
	prefix := ""
	switch {
	case mr.PathTemplateMatch != nil:
		re, err := pathTemplate(mr.GetPathTemplateMatch())
		if err != nil || !re.MatchString(path) {
			return "", false
		}
		prefix = path
	case mr.PrefixMatch != nil:
		if !strings.HasPrefix(p, cmp) {
			return "", false
		}
		prefix = path[:len(cmp)]
	case mr.FullPathMatch != nil:
		if p != full {
			return "", false
		}
		prefix = path
	case mr.RegexMatch != nil:
		re, err := regexp.Compile("^(?:" + mr.GetRegexMatch() + ")$")
		if err != nil || !re.MatchString(path) {
			return "", false
		}
	}
	for _, hm := range mr.HeaderMatches {
		if headerMatches(hm, h) == hm.GetInvertMatch() {
			return "", false
		}
	}
	for _, qm := range mr.QueryParameterMatches {
		vals, present := query[qm.GetName()]
		v := ""
		if present {
			v = vals[0]
		}
		switch {
		case qm.PresentMatch != nil:
			if present != qm.GetPresentMatch() {
				return "", false
			}
		case qm.ExactMatch != nil:
			if !present || v != qm.GetExactMatch() {
				return "", false
			}
		case qm.RegexMatch != nil:
			re, err := regexp.Compile("^(?:" + qm.GetRegexMatch() + ")$")
			if !present || err != nil || !re.MatchString(v) {
				return "", false
			}
		}
	}
	return prefix, true
}

// headerMatches checks one header condition (before invert_match).
func headerMatches(hm *computepb.HttpHeaderMatch, h http.Header) bool {
	vals, present := h[http.CanonicalHeaderKey(hm.GetHeaderName())]
	v := strings.Join(vals, ",")
	switch {
	case hm.PresentMatch != nil:
		return present == hm.GetPresentMatch()
	case !present:
		return false
	case hm.ExactMatch != nil:
		return v == hm.GetExactMatch()
	case hm.PrefixMatch != nil:
		return strings.HasPrefix(v, hm.GetPrefixMatch())
	case hm.SuffixMatch != nil:
		return strings.HasSuffix(v, hm.GetSuffixMatch())
	case hm.RegexMatch != nil:
		re, err := regexp.Compile("^(?:" + hm.GetRegexMatch() + ")$")
		return err == nil && re.MatchString(v)
	case hm.RangeMatch != nil:
		n, err := strconv.ParseInt(v, 10, 64)
		return err == nil && n >= hm.RangeMatch.GetRangeStart() && n < hm.RangeMatch.GetRangeEnd()
	}
	return present
}

// rewritePath applies a URL rewrite's prefix replacement.
func rewritePath(d decision, path string) string {
	if d.Rewrite.GetPathTemplateRewrite() != "" && d.Captures != nil {
		return rewriteVariable.ReplaceAllStringFunc(d.Rewrite.GetPathTemplateRewrite(), func(variable string) string {
			return d.Captures[variable[1:len(variable)-1]]
		})
	}
	if d.Rewrite == nil || d.Rewrite.PathPrefixRewrite == nil {
		return path
	}
	return d.Rewrite.GetPathPrefixRewrite() + strings.TrimPrefix(path, d.Prefix)
}

// redirectURL is where a redirect sends a request, and with which status.
func redirectURL(d decision, scheme, host, path, rawQuery string) (string, int) {
	r := d.Redirect
	if r.GetHttpsRedirect() {
		scheme = "https"
	}
	if r.HostRedirect != nil {
		host = r.GetHostRedirect()
	}
	switch {
	case r.PathRedirect != nil:
		path = r.GetPathRedirect()
	case r.PrefixRedirect != nil:
		path = r.GetPrefixRedirect() + strings.TrimPrefix(path, d.Prefix)
	}
	u := scheme + "://" + host + path
	if rawQuery != "" && !r.GetStripQuery() {
		u += "?" + rawQuery
	}
	code := map[string]int{"FOUND": 302, "SEE_OTHER": 303, "TEMPORARY_REDIRECT": 307, "PERMANENT_REDIRECT": 308}[r.GetRedirectResponseCode()]
	if code == 0 {
		code = http.StatusMovedPermanently // MOVED_PERMANENTLY_DEFAULT
	}
	return u, code
}
