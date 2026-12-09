package compute

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"database/sql"
	"encoding/base64"
	"fmt"
	"github.com/6cclab/stackyard/pkg/seal"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type cdnPolicy struct {
	mode                          string
	defaultTTL, maxTTL, clientTTL *int32
	signedTTL                     int64
	negative                      bool
	negativeTTL                   map[int]int32
	key                           *computepb.CacheKeyPolicy
	bypass                        []string
	bucket                        bool
}

func serviceCDN(p *computepb.BackendServiceCdnPolicy) cdnPolicy {
	if p == nil {
		return cdnPolicy{}
	}
	c := cdnPolicy{mode: p.GetCacheMode(), defaultTTL: p.DefaultTtl, maxTTL: p.MaxTtl, clientTTL: p.ClientTtl, signedTTL: p.GetSignedUrlCacheMaxAgeSec(),
		negative: p.GetNegativeCaching(), key: p.GetCacheKeyPolicy()}
	if len(p.NegativeCachingPolicy) > 0 {
		c.negativeTTL = map[int]int32{}
	}
	for _, n := range p.NegativeCachingPolicy {
		c.negativeTTL[int(n.GetCode())] = n.GetTtl()
	}
	for _, h := range p.BypassCacheOnRequestHeaders {
		c.bypass = append(c.bypass, h.GetHeaderName())
	}
	return c
}

func bucketCDN(p *computepb.BackendBucketCdnPolicy) cdnPolicy {
	c := cdnPolicy{bucket: true}
	if p == nil {
		return c
	}
	c.mode, c.defaultTTL, c.maxTTL, c.clientTTL, c.signedTTL, c.negative = p.GetCacheMode(), p.DefaultTtl, p.MaxTtl, p.ClientTtl, p.GetSignedUrlCacheMaxAgeSec(), p.GetNegativeCaching()
	if len(p.NegativeCachingPolicy) > 0 {
		c.negativeTTL = map[int]int32{}
	}
	for _, n := range p.NegativeCachingPolicy {
		c.negativeTTL[int(n.GetCode())] = n.GetTtl()
	}
	for _, h := range p.BypassCacheOnRequestHeaders {
		c.bypass = append(c.bypass, h.GetHeaderName())
	}
	c.key = &computepb.CacheKeyPolicy{QueryStringWhitelist: p.GetCacheKeyPolicy().GetQueryStringWhitelist(), IncludeHttpHeaders: p.GetCacheKeyPolicy().GetIncludeHttpHeaders()}
	return c
}

func cdnCacheKey(req *http.Request, scheme string, p cdnPolicy, signed bool) string {
	k := p.key
	var key []string
	if k == nil || k.IncludeProtocol == nil || k.GetIncludeProtocol() {
		key = append(key, scheme)
	}
	if k == nil || k.IncludeHost == nil || k.GetIncludeHost() {
		key = append(key, strings.ToLower(req.Host))
	}
	key = append(key, req.URL.EscapedPath())
	if k == nil || k.IncludeQueryString == nil || k.GetIncludeQueryString() {
		query := req.URL.Query()
		for name := range query {
			if signed && slices.Contains([]string{"URLPrefix", "Expires", "KeyName", "Signature"}, name) {
				delete(query, name)
				continue
			}
			whitelist := k.GetQueryStringWhitelist()
			if slices.Contains(k.GetQueryStringBlacklist(), name) || (len(whitelist) > 0 && !slices.Contains(whitelist, name)) ||
				(p.bucket && len(whitelist) == 0 && name != "generation") {
				delete(query, name)
			}
		}
		key = append(key, query.Encode())
	}
	for _, h := range k.GetIncludeHttpHeaders() {
		key = append(key, strings.Join(req.Header.Values(h), ","))
	}
	for _, name := range k.GetIncludeNamedCookies() {
		value := ""
		if cookie, err := req.Cookie(name); err == nil {
			value = cookie.Value
		}
		key = append(key, value)
	}
	key = append(key, strconv.FormatBool(signed))
	return strings.Join(key, "\x00")
}

func ttlSetting(value *int32, fallback int32) time.Duration {
	if value != nil {
		fallback = *value
	}
	return time.Duration(fallback) * time.Second
}

func cdnTTL(now time.Time, p cdnPolicy, code int, h http.Header, signed bool) time.Duration {
	force := p.mode == "FORCE_CACHE_ALL"
	control := map[string]string{}
	for _, directive := range strings.Split(strings.ToLower(strings.Join(h.Values("Cache-Control"), ",")), ",") {
		name, value, _ := strings.Cut(strings.TrimSpace(directive), "=")
		control[name] = strings.Trim(value, `"`)
	}
	if !force && !signed {
		for _, name := range []string{"no-store", "private", "no-cache"} {
			if _, exists := control[name]; exists {
				return 0
			}
		}
	}
	switch code {
	case 200, 203, 204, 206:
		if code == 206 {
			return 0
		}
	default:
		if p.negative {
			defaults := map[int]int32{300: 600, 301: 600, 308: 600, 404: 120, 405: 60, 410: 120, 421: 0, 451: 120, 501: 60}
			if _, ok := defaults[code]; ok {
				if p.negativeTTL != nil {
					return time.Duration(p.negativeTTL[code]) * time.Second
				}
				return time.Duration(defaults[code]) * time.Second
			}
		}
		if code != 300 && code != 301 && code != 302 && code != 307 && code != 308 {
			return 0
		}
	}
	defaultTTL := ttlSetting(p.defaultTTL, 3600)
	if signed {
		if p.signedTTL > 0 {
			return time.Duration(p.signedTTL) * time.Second
		}
		return time.Hour
	}
	if force {
		return defaultTTL
	}
	maxTTL := ttlSetting(p.maxTTL, 86400)
	for _, name := range []string{"s-maxage", "max-age"} {
		if seconds, err := strconv.ParseInt(control[name], 10, 32); err == nil {
			return min(maxTTL, time.Duration(seconds)*time.Second)
		}
	}
	if expiry, err := http.ParseTime(h.Get("Expires")); err == nil {
		origin, err := http.ParseTime(h.Get("Date"))
		if err != nil {
			origin = now
		}
		return min(maxTTL, expiry.Sub(origin))
	}
	if p.mode == "USE_ORIGIN_HEADERS" {
		return 0
	}
	content := strings.TrimSpace(strings.SplitN(h.Get("Content-Type"), ";", 2)[0])
	if strings.HasPrefix(content, "image/") || strings.HasPrefix(content, "video/") || strings.HasPrefix(content, "audio/") ||
		strings.HasPrefix(content, "font/") || slices.Contains([]string{"text/css", "text/javascript", "application/javascript", "application/pdf", "application/wasm"}, content) {
		return min(maxTTL, defaultTTL)
	}
	return 0
}

type cdnKey struct {
	urlMap          string
	backend         uint64
	config, request string
}
type cdnEntry struct {
	host, path, backend string
	at                  time.Time
	ttl                 time.Duration
	code                int
	header              http.Header
	body                []byte
}

type cdnCapture struct {
	http.ResponseWriter
	policy cdnPolicy
	entry  cdnEntry
	signed bool
	body   bytes.Buffer
}

func (w *cdnCapture) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *cdnCapture) WriteHeader(code int) {
	if code < 200 {
		w.ResponseWriter.WriteHeader(code)
		return
	}
	if w.entry.code != 0 {
		return
	}
	w.entry.code = code
	w.entry.ttl = cdnTTL(w.entry.at, w.policy, code, w.Header(), w.signed)
	if w.Header().Get("Set-Cookie") != "" || w.Header().Get("Vary") != "" || w.Header().Get("Content-Range") != "" {
		w.entry.ttl = 0
	}
	if w.entry.ttl > 0 {
		w.Header().Set("Cache-Status", "Google; fwd=uri-miss; stored")
		if w.policy.mode == "FORCE_CACHE_ALL" || w.policy.clientTTL != nil {
			ttl := min(w.entry.ttl, ttlSetting(w.policy.clientTTL, 3600))
			w.Header().Set("Cache-Control", "public, max-age="+strconv.FormatInt(int64(ttl/time.Second), 10))
		}
		w.entry.header = w.Header().Clone()
	} else {
		w.Header().Set("Cache-Status", "Google; fwd=bypass")
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *cdnCapture) Write(data []byte) (int, error) {
	if w.entry.code == 0 {
		if w.Header().Get("Content-Type") == "" && len(data) > 0 {
			w.Header().Set("Content-Type", http.DetectContentType(data))
		}
		w.WriteHeader(http.StatusOK)
	}
	n, err := w.ResponseWriter.Write(data)
	if err != nil || w.body.Len()+n > 2<<20 {
		w.entry.ttl = 0
		w.body.Reset()
	}
	if w.entry.ttl > 0 {
		_, _ = w.body.Write(data[:n])
	}
	return n, err
}

func (w *cdnCapture) Flush() {
	if w.entry.code == 0 {
		w.WriteHeader(http.StatusOK)
	}
	_ = http.NewResponseController(w.ResponseWriter).Flush()
}

type lbURLMapKey struct{}

func (s *Service) withCDN(w *headerWriter, req *http.Request, id uint64, backend, config string, policy cdnPolicy, origin func()) {
	original := w.request
	scheme := "http"
	if original.TLS != nil {
		scheme = "https"
	}
	now := s.opts.Now()
	signed, valid := s.verifyCDNSignature(pathProject(backend), id, original, scheme, now)
	if !valid {
		lbError(w, http.StatusForbidden, "Invalid Cloud CDN signature.")
		return
	}
	if (req.Method != http.MethodGet && req.Method != http.MethodHead) || original.Header.Get("Authorization") != "" ||
		req.Header.Get("Range") != "" || req.Header.Get("If-None-Match") != "" || req.Header.Get("If-Modified-Since") != "" ||
		slices.ContainsFunc(policy.bypass, func(h string) bool { return original.Header.Get(h) != "" }) {
		origin()
		return
	}
	mapLink, _ := req.Context().Value(lbURLMapKey{}).(string)
	key := cdnKey{mapLink, id, config, cdnCacheKey(original, scheme, policy, signed)}
	s.traffic.mu.Lock()
	entry, found := s.traffic.cache[key]
	generation := s.traffic.cacheGeneration
	if found && !now.Before(entry.at.Add(entry.ttl)) {
		delete(s.traffic.cache, key)
		found = false
	}
	s.traffic.mu.Unlock()
	if found {
		out := w.ResponseWriter
		for k, v := range entry.header {
			out.Header()[k] = slices.Clone(v)
		}
		age := max(0, int64(now.Sub(entry.at)/time.Second))
		out.Header().Set("Age", strconv.FormatInt(age, 10))
		out.Header().Set("Cache-Status", "Google; hit; ttl="+strconv.FormatInt(int64(entry.ttl/time.Second)-age, 10))
		out.WriteHeader(entry.code)
		if req.Method == http.MethodGet {
			_, _ = out.Write(entry.body)
		}
		return
	}
	if req.Method == http.MethodHead {
		origin()
		return
	}
	capture := &cdnCapture{ResponseWriter: w.ResponseWriter, policy: policy, signed: signed, entry: cdnEntry{
		host: original.Host, path: original.URL.Path, backend: backend, at: now,
	}}
	w.ResponseWriter = capture
	origin()
	w.ResponseWriter = capture.ResponseWriter
	if capture.entry.ttl <= 0 || req.Context().Err() != nil {
		return
	}
	capture.entry.body = capture.body.Bytes()
	s.traffic.mu.Lock()
	defer s.traffic.mu.Unlock()
	if generation != s.traffic.cacheGeneration {
		return
	}
	if s.traffic.cache == nil {
		s.traffic.cache = map[cdnKey]cdnEntry{}
	}
	if len(s.traffic.cache) >= 256 {
		var oldestKey cdnKey
		var oldest time.Time
		for k, v := range s.traffic.cache {
			if oldest.IsZero() || v.at.Before(oldest) {
				oldest, oldestKey = v.at, k
			}
		}
		delete(s.traffic.cache, oldestKey)
	}
	s.traffic.cache[key] = capture.entry
}

func pathProject(link string) string { r, _ := parseRef(link); return r.Project }

func decodeURLBase64(value string) ([]byte, error) {
	return base64.RawURLEncoding.DecodeString(strings.TrimRight(value, "="))
}

func (s *Service) verifyCDNSignature(project string, id uint64, req *http.Request, scheme string, now time.Time) (bool, bool) {
	query := req.URL.Query()
	signature := query.Get("Signature")
	prefix, expires, name := query.Get("URLPrefix"), query.Get("Expires"), query.Get("KeyName")
	requestURL := scheme + "://" + req.Host + req.URL.EscapedPath()
	var message string
	if _, present := query["Signature"]; present {
		if prefix == "" {
			raw, provided, ok := strings.Cut(req.URL.RawQuery, "&Signature=")
			if !ok || strings.Contains(provided, "&") {
				return true, false
			}
			message = requestURL + "?" + raw
		} else {
			message = "URLPrefix=" + prefix + "&Expires=" + expires + "&KeyName=" + name
		}
	} else if cookie, err := req.Cookie("Cloud-CDN-Cookie"); err == nil {
		fields := strings.Split(cookie.Value, ":")
		if len(fields) != 4 {
			return true, false
		}
		read := func(i int, key string) string { value, _ := strings.CutPrefix(fields[i], key+"="); return value }
		prefix, expires, name, signature = read(0, "URLPrefix"), read(1, "Expires"), read(2, "KeyName"), read(3, "Signature")
		if prefix == "" {
			return true, false
		}
		message = strings.Join(fields[:3], ":")
	} else {
		return false, true
	}
	if prefix != "" {
		raw, err := decodeURLBase64(prefix)
		if err != nil || !strings.HasPrefix(requestURL, string(raw)) {
			return true, false
		}
		expected, err := url.Parse(string(raw))
		if err != nil || expected.Host != req.Host || expected.Scheme != scheme || expected.User != nil || expected.RawQuery != "" || expected.Fragment != "" {
			return true, false
		}
	}
	end, err := strconv.ParseInt(expires, 10, 64)
	if err != nil || now.Unix() >= end || name == "" {
		return true, false
	}
	sig, err := decodeURLBase64(signature)
	if err != nil {
		return true, false
	}
	s.mu.Lock()
	db, err := s.db(project)
	var secret []byte
	if err == nil {
		err = db.QueryRow("SELECT secret FROM compute_cdn_keys WHERE backend=? AND name=?", id, name).Scan(&secret)
	}
	s.mu.Unlock()
	if err != nil {
		return true, false
	}
	sealer, err := seal.FromFile(filepath.Join(s.stateDir, "lb-cdn.key"))
	if err != nil {
		return true, false
	}
	secret, err = sealer.Open(secret, cdnSecretName(project, id, name))
	if err != nil {
		return true, false
	}
	mac := hmac.New(sha1.New, secret)
	_, _ = mac.Write([]byte(message))
	return true, hmac.Equal(sig, mac.Sum(nil))
}

func changeCDNKey[T proto.Message](c collection[T], project, name string, key *computepb.SignedUrlKey, del string) (*computepb.Operation, error) {
	s := c.s
	if err := checkProject(project); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	return runVMTransaction(db, func(tx *sql.Tx) (*computepb.Operation, error) {
		resource, err := loadResource(c, tx, project, "global", name)
		if err != nil {
			return nil, err
		}
		id := uintField(resource, "id")
		m := resource.ProtoReflect()
		field := m.Descriptor().Fields().ByName("cdn_policy")
		policy := m.Mutable(field).Message()
		names := policy.Mutable(policy.Descriptor().Fields().ByName("signed_url_key_names")).List()
		action := "addSignedUrlKey"
		if key != nil {
			secret, err := decodeURLBase64(key.GetKeyValue())
			if err != nil || len(secret) != 16 || key.GetKeyName() == "" {
				return nil, status.Error(codes.InvalidArgument, "A signed URL key needs a name and a 128-bit URL-safe base64 key.")
			}
			if names.Len() >= 3 {
				return nil, status.Error(codes.InvalidArgument, "A backend supports up to three signed URL keys.")
			}
			for i := 0; i < names.Len(); i++ {
				if names.Get(i).String() == key.GetKeyName() {
					return nil, status.Error(codes.AlreadyExists, "The signed URL key already exists.")
				}
			}
			sealer, err := seal.FromFile(filepath.Join(s.stateDir, "lb-cdn.key"))
			if err != nil {
				return nil, err
			}
			sealed := sealer.Seal(secret, cdnSecretName(project, id, key.GetKeyName()))
			if _, err := tx.Exec("INSERT INTO compute_cdn_keys VALUES (?,?,?)", id, key.GetKeyName(), sealed); err != nil {
				return nil, err
			}
			names.Append(protoreflect.ValueOfString(key.GetKeyName()))
		} else {
			action = "deleteSignedUrlKey"
			for i := 0; i < names.Len(); i++ {
				if names.Get(i).String() != del {
					continue
				}
				for j := i + 1; j < names.Len(); j++ {
					names.Set(j-1, names.Get(j))
				}
				names.Truncate(names.Len() - 1)
				break
			}
			result, err := tx.Exec("DELETE FROM compute_cdn_keys WHERE backend=? AND name=?", id, del)
			if err != nil {
				return nil, err
			}
			if n, _ := result.RowsAffected(); n == 0 {
				return nil, status.Error(codes.NotFound, "The signed URL key was not found.")
			}
		}
		if err := c.save(tx, "global", resource); err != nil {
			return nil, err
		}
		return s.opLocked(tx, project, "", action, strField(resource, "self_link"), id)
	})
}

func (x *backendServices) AddSignedUrlKey(_ context.Context, r *computepb.AddSignedUrlKeyBackendServiceRequest) (*computepb.Operation, error) {
	return changeCDNKey(x.s.backends, r.GetProject(), r.GetBackendService(), r.GetSignedUrlKeyResource(), "")
}
func (x *backendServices) DeleteSignedUrlKey(_ context.Context, r *computepb.DeleteSignedUrlKeyBackendServiceRequest) (*computepb.Operation, error) {
	return changeCDNKey(x.s.backends, r.GetProject(), r.GetBackendService(), nil, r.GetKeyName())
}
func (x *backendBuckets) AddSignedUrlKey(_ context.Context, r *computepb.AddSignedUrlKeyBackendBucketRequest) (*computepb.Operation, error) {
	return changeCDNKey(x.s.buckets, r.GetProject(), r.GetBackendBucket(), r.GetSignedUrlKeyResource(), "")
}
func (x *backendBuckets) DeleteSignedUrlKey(_ context.Context, r *computepb.DeleteSignedUrlKeyBackendBucketRequest) (*computepb.Operation, error) {
	return changeCDNKey(x.s.buckets, r.GetProject(), r.GetBackendBucket(), nil, r.GetKeyName())
}

func (x *urlMaps) InvalidateCache(_ context.Context, r *computepb.InvalidateCacheUrlMapRequest) (*computepb.Operation, error) {
	rule := r.GetCacheInvalidationRuleResource()
	path := rule.GetPath()
	if !strings.HasPrefix(path, "/") || strings.Contains(strings.TrimSuffix(path, "*"), "*") {
		return nil, status.Error(codes.InvalidArgument, "Use an absolute cache invalidation path with an optional trailing wildcard.")
	}
	op, err := x.s.urlMaps.change(r.GetProject(), "", r.GetUrlMap(), "invalidateCache", func(*computepb.UrlMap) error { return nil })
	if err != nil {
		return nil, err
	}
	x.s.traffic.mu.Lock()
	defer x.s.traffic.mu.Unlock()
	x.s.traffic.cacheGeneration++
	for key, entry := range x.s.traffic.cache {
		if key.urlMap != op.GetTargetLink() || (rule.GetHost() != "" && !strings.EqualFold(rule.GetHost(), entry.host)) ||
			(rule.GetBackendService() != "" && canonical(r.GetProject(), rule.GetBackendService()) != entry.backend) ||
			(rule.GetHttpStatus() != 0 && int(rule.GetHttpStatus()) != entry.code) ||
			(rule.GetContentType() != "" && rule.GetContentType() != entry.header.Get("Content-Type")) {
			continue
		}
		if path == entry.path || strings.HasSuffix(path, "*") && strings.HasPrefix(entry.path, strings.TrimSuffix(path, "*")) {
			delete(x.s.traffic.cache, key)
		}
	}
	return op, nil
}

func cdnSecretName(project string, id uint64, name string) string {
	return fmt.Sprintf("%s/%d/%s", project, id, name)
}
