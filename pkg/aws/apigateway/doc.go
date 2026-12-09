package apigateway

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

// doc is a JSON object. API Gateway's resources are deeply nested and the
// control plane hands back what it was sent (plus defaults), so they are
// kept as JSON, not as structs. Members that start with "_" are aws-local's
// own and never leave the service.
type doc = map[string]any

func str(d doc, key string) string { v, _ := d[key].(string); return v }

func obj(d doc, key string) doc {
	v, _ := d[key].(map[string]any)
	return v
}

// ensure returns d[key] as an object, making it when it isn't there.
func ensure(d doc, key string) doc {
	if v, ok := d[key].(map[string]any); ok {
		return v
	}
	v := doc{}
	d[key] = v
	return v
}

func boolean(d doc, key string) bool { v, _ := d[key].(bool); return v }

func num(d doc, key string) float64 {
	switch v := d[key].(type) {
	case float64:
		return v
	case int:
		return float64(v)
	case string:
		var f float64
		if _, err := fmt.Sscanf(v, "%g", &f); err == nil {
			return f
		}
	}
	return 0
}

func strList(d doc, key string) []string {
	var out []string
	switch v := d[key].(type) {
	case []any:
		for _, x := range v {
			if s, ok := x.(string); ok {
				out = append(out, s)
			}
		}
	case []string:
		out = v
	}
	return out
}

func strMap(d doc, key string) map[string]string {
	out := map[string]string{}
	for k, v := range obj(d, key) {
		out[k] = fmt.Sprint(v)
	}
	return out
}

func clone(d doc) doc {
	data, _ := json.Marshal(d)
	var out doc
	json.Unmarshal(data, &out)
	if out == nil {
		out = doc{}
	}
	return out
}

func cloneValue(v any) any {
	data, _ := json.Marshal(v)
	var out any
	json.Unmarshal(data, &out)
	return out
}

// public is d without aws-local's own members, copied.
func public(d doc) doc {
	out := doc{}
	for k, v := range d {
		if !strings.HasPrefix(k, "_") {
			out[k] = v
		}
	}
	return out
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// epoch is a timestamp the way restJson1 sends it: seconds, with milliseconds.
func epoch(t time.Time) float64 { return float64(t.UnixMilli()) / 1000 }

func fromEpoch(f float64) time.Time { return time.UnixMilli(int64(f * 1000)).UTC() }

// ---- errors ----

func apiError(status int, code, format string, args ...any) *protocol.Error {
	return protocol.Errorf(status, code, format, args...)
}

func badRequest(format string, args ...any) *protocol.Error {
	return apiError(http.StatusBadRequest, "BadRequestException", format, args...)
}

func notFound(format string, args ...any) *protocol.Error {
	return apiError(http.StatusNotFound, "NotFoundException", format, args...)
}

func conflict(format string, args ...any) *protocol.Error {
	return apiError(http.StatusConflict, "ConflictException", format, args...)
}

func limitExceeded(format string, args ...any) *protocol.Error {
	return apiError(http.StatusTooManyRequests, "LimitExceededException", format, args...)
}

// ---- ids ----

const idAlphabet = "abcdefghijklmnopqrstuvwxyz0123456789"
const keyAlphabet = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"

// randomString draws n characters of alphabet with equal odds, by rejection.
func randomString(r io.Reader, alphabet string, n int) (string, error) {
	limit := 256 / len(alphabet) * len(alphabet)
	out := make([]byte, 0, n)
	var b [1]byte
	for tries := 0; len(out) < n; tries++ {
		if tries > 100*n {
			return "", fmt.Errorf("couldn't generate an ID")
		}
		if _, err := io.ReadFull(r, b[:]); err != nil {
			return "", err
		}
		if int(b[0]) < limit {
			out = append(out, alphabet[int(b[0])%len(alphabet)])
		}
	}
	return string(out), nil
}

// ---- paging ----

// page returns the items after position, at most limit of them, and the
// position to continue from ("" at the end).
func page(in doc, items []doc) (out []doc, next string, err error) {
	start := 0
	if p := str(in, "position"); p != "" {
		if _, err := fmt.Sscanf(p, "%d", &start); err != nil || start < 0 {
			return nil, "", badRequest("Invalid position: %s", p)
		}
	}
	limit := 25
	if l := int(num(in, "limit")); l > 0 {
		limit = min(l, 500)
	}
	if start > len(items) {
		start = len(items)
	}
	end := min(start+limit, len(items))
	if end < len(items) {
		next = fmt.Sprint(end)
	}
	return items[start:end], next, nil
}

func listOutput(in doc, items []doc) (doc, error) {
	p, next, err := page(in, items)
	if err != nil {
		return nil, err
	}
	out := doc{"item": toAny(p)}
	if next != "" {
		out["position"] = next
	}
	return out, nil
}

func toAny(items []doc) []any {
	out := make([]any, len(items))
	for i, it := range items {
		out[i] = it
	}
	return out
}
