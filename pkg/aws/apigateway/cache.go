package apigateway

import (
	"net/http"
	"strings"
	"sync"
	"time"
)

// A REST stage with cacheClusterEnabled keeps the 2xx responses of methods
// whose settings turn caching on, for the setting's TTL on the service clock.
// The cache lives in memory: restarting aws-local empties it, as deleting a
// cache cluster does.

const defaultCacheTTL = 300 * time.Second

type cachedResponse struct {
	status  int
	header  http.Header
	body    []byte
	expires time.Time
}

type responseCache struct {
	mu      sync.Mutex
	entries map[string]*cachedResponse
}

func (c *responseCache) get(key string, now time.Time) (*cachedResponse, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.entries[key]
	if e == nil {
		return nil, false
	}
	if !now.Before(e.expires) {
		delete(c.entries, key)
		return nil, false
	}
	return e, true
}

func (c *responseCache) put(key string, e *cachedResponse) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = map[string]*cachedResponse{}
	}
	c.entries[key] = e
}

// flush drops every entry whose key starts with prefix.
func (c *responseCache) flush(prefix string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for k := range c.entries {
		if strings.HasPrefix(k, prefix) {
			delete(c.entries, k)
		}
	}
}

// expire drops entries past their TTL.
func (c *responseCache) expire(now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, e := range c.entries {
		if !now.Before(e.expires) {
			delete(c.entries, k)
		}
	}
}

func stageCachePrefix(account, region, apiID, stage string) string {
	return account + "/" + region + "/" + apiID + "/" + stage + "/"
}

// cacheKey is the key of a response in a stage's cache: the integration's
// cache namespace and the values of its cache key parameters, in order. A
// method without cache key parameters has one entry for every request.
func cacheKey(prefix, namespace string, values []string) string {
	return prefix + namespace + "\x00" + strings.Join(values, "\x00")
}

// methodCacheSetting is the stage's caching settings for a method: the
// method's own entry, or the entry for every method.
func methodCacheSetting(stage doc, resourcePath, method string) doc {
	settings := obj(stage, "methodSettings")
	path := strings.TrimPrefix(resourcePath, "/")
	for _, key := range []string{path + "/" + method, "*/*"} {
		if s := obj(settings, key); s != nil && boolean(s, "cachingEnabled") {
			return s
		}
	}
	return nil
}

// cacheTTL is a setting's time to live. A TTL of 0 turns caching off.
func cacheTTL(setting doc) time.Duration {
	if _, ok := setting["cacheTtlInSeconds"]; !ok {
		return defaultCacheTTL
	}
	return time.Duration(num(setting, "cacheTtlInSeconds")) * time.Second
}

// canaryPick reports whether a request with roll (a number in [0, 1)) goes to
// the canary when percent of the traffic does.
func canaryPick(percent, roll float64) bool {
	return percent > 0 && roll*100 < percent
}

// cacheInvalidation is what a request's Cache-Control header asks of the cache.
func asksToInvalidate(h http.Header) bool {
	for _, v := range h.Values("Cache-Control") {
		for _, part := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(part), "max-age=0") {
				return true
			}
		}
	}
	return false
}
