package apigateway

import (
	"bytes"
	"math/rand/v2"
	"net/http"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

// roll is a random number in [0, 1), for splitting traffic to a canary.
func (s *Service) roll() float64 {
	if s.opts.Rand != nil {
		return s.opts.Rand()
	}
	return rand.Float64()
}

// domainName is the host the caller used: a custom domain name, or the
// execute-api name.
func (inv *invocation) domainName() string {
	if d := infoOf(inv.r).domain; d != "" {
		return d
	}
	host, _, _ := strings.Cut(inv.r.Host, ":")
	return host
}

func (inv *invocation) domainPrefix() string {
	if infoOf(inv.r).domain != "" {
		first, _, _ := strings.Cut(inv.domainName(), ".")
		return first
	}
	return inv.apiID
}

// cacheSetting is the method's caching setting when this request may use the
// stage cache, and nil when it may not.
func (inv *invocation) cacheSetting() doc {
	if inv.httpMethod != http.MethodGet || !boolean(inv.stage, "cacheClusterEnabled") {
		return nil
	}
	if inv.canary && !boolean(obj(inv.stage, "canarySettings"), "useStageCache") {
		return nil
	}
	setting := methodCacheSetting(inv.stage, inv.resource.Path, inv.httpMethod)
	if setting == nil || cacheTTL(setting) <= 0 {
		return nil
	}
	return setting
}

// cacheKeyFor is the cache key of this request: the integration's cache
// namespace (the resource's ID unless set) and the values of its cache key
// parameters.
func (inv *invocation) cacheKeyFor() string {
	integration := obj(inv.method, "methodIntegration")
	namespace := str(integration, "cacheNamespace")
	if namespace == "" {
		namespace = inv.resource.ID
	}
	var values []string
	for _, name := range strList(integration, "cacheKeyParameters") {
		v, _ := inv.methodRequestValue(name)
		values = append(values, name+"="+v)
	}
	return cacheKey(stageCachePrefix(inv.loc.account, inv.loc.region, inv.apiID, inv.stageName), namespace, values)
}

// mayInvalidate reports whether the caller may ask for a fresh response with
// Cache-Control: max-age=0. A signed request may when IAM, if it is
// enforced, allows execute-api:InvalidateCache on the method.
func (inv *invocation) mayInvalidate(setting doc) bool {
	if v, ok := setting["requireAuthorizationForCacheControl"].(bool); ok && !v {
		return true
	}
	if !strings.HasPrefix(inv.r.Header.Get("Authorization"), "AWS4-HMAC-SHA256") {
		return false
	}
	err := protocol.Authorize(inv.r.Context(), "InvalidateCache", map[string]any{
		"ApiId": inv.apiID, "Stage": inv.stageName, "Method": inv.httpMethod,
		"ApiSpecificResourcePath": strings.TrimPrefix(inv.path, "/")})
	return err == nil
}

// integrateCached answers from the stage cache when it can, and otherwise
// runs the integration and keeps a successful response.
func (inv *invocation) integrateCached() {
	setting := inv.cacheSetting()
	if setting == nil {
		inv.integrate()
		return
	}
	key := inv.cacheKeyFor()
	fresh := false
	if asksToInvalidate(inv.r.Header) {
		if inv.mayInvalidate(setting) {
			fresh = true
		} else {
			switch str(setting, "unauthorizedCacheControlHeaderStrategy") {
			case "FAIL_WITH_403":
				inv.fail("ACCESS_DENIED", "Forbidden")
				return
			case "SUCCEED_WITHOUT_RESPONSE_HEADER":
			default:
				inv.w.Header().Set("Warning", "199 Authorization needed for cache invalidation")
			}
		}
	}
	if !fresh {
		if hit, ok := inv.s.cache.get(key, inv.s.now()); ok {
			h := inv.w.Header()
			for k, v := range hit.header {
				h[k] = v
			}
			h.Set("X-Amzn-Requestid", inv.requestID)
			inv.w.WriteHeader(hit.status)
			inv.w.Write(hit.body)
			return
		}
	}
	inv.w.capture = &bytes.Buffer{}
	inv.integrate()
	if status := inv.w.status; status >= 200 && status < 300 {
		header := inv.w.Header().Clone()
		header.Del("Warning")
		inv.s.cache.put(key, &cachedResponse{status: status, header: header, body: inv.w.capture.Bytes(),
			expires: inv.s.now().Add(cacheTTL(setting))})
	}
}
