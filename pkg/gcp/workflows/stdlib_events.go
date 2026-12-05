package workflows

// More of the standard library: sys.sleep_until, hash, retry, events
// (callbacks) and experimental.executions.

import (
	"crypto/hmac"
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"hash"
	"strings"
	"time"
)

const (
	defaultCallbackTimeout = 43200.0 // seconds, as Workflows waits by default
	maxSleepAhead          = 366 * 24 * time.Hour
)

var callbackMethods = map[string]bool{"GET": true, "HEAD": true, "POST": true, "PUT": true, "DELETE": true, "OPTIONS": true, "PATCH": true}

func hashFunc(fn string, a map[string]any) (func() hash.Hash, error) {
	algo, err := strArg(a, fn, "algorithm")
	if err != nil {
		return nil, err
	}
	switch strings.ToUpper(algo) {
	case "MD5":
		return md5.New, nil
	case "SHA1":
		return sha1.New, nil
	case "SHA224":
		return sha256.New224, nil
	case "SHA256":
		return sha256.New, nil
	case "SHA384":
		return sha512.New384, nil
	case "SHA512":
		return sha512.New, nil
	}
	return nil, newErr("ValueError", "%s: the algorithm %q isn't supported. Use MD5, SHA1, SHA224, SHA256, SHA384 or SHA512", fn, algo)
}

func bytesArg(a map[string]any, fn, name string) ([]byte, error) {
	v, err := need(a, fn, name)
	if err != nil {
		return nil, err
	}
	b, ok := v.([]byte)
	if !ok {
		return nil, newErr("TypeError", "%s: %q must be bytes, got a %s. Use text.encode to make bytes from a string", fn, name, typeName(v))
	}
	return b, nil
}

func init() {
	def("sys.sleep_until", []string{"time"}, func(f *frame, a map[string]any) (any, error) {
		raw, err := strArg(a, "sys.sleep_until", "time")
		if err != nil {
			return nil, err
		}
		at, perr := time.Parse(time.RFC3339Nano, raw)
		if perr != nil {
			return nil, newErr("ValueError", "sys.sleep_until: %q isn't an ISO 8601 timestamp such as 2026-12-31T10:00:00Z", raw)
		}
		d := at.Sub(f.m.env.Now())
		if d > maxSleepAhead {
			return nil, newErr("ValueError", "sys.sleep_until: %s is more than a year away", raw)
		}
		if d <= 0 {
			return nil, f.ctx.Err()
		}
		return nil, f.m.env.Sleep(f.ctx, d)
	})

	def("hash.compute_checksum", []string{"data", "algorithm"}, func(_ *frame, a map[string]any) (any, error) {
		data, err := bytesArg(a, "hash.compute_checksum", "data")
		if err != nil {
			return nil, err
		}
		mk, err := hashFunc("hash.compute_checksum", a)
		if err != nil {
			return nil, err
		}
		h := mk()
		h.Write(data)
		return h.Sum(nil), nil
	})
	def("hash.compute_hmac", []string{"data", "key", "algorithm"}, func(_ *frame, a map[string]any) (any, error) {
		data, err := bytesArg(a, "hash.compute_hmac", "data")
		if err != nil {
			return nil, err
		}
		key, err := bytesArg(a, "hash.compute_hmac", "key")
		if err != nil {
			return nil, err
		}
		mk, err := hashFunc("hash.compute_hmac", a)
		if err != nil {
			return nil, err
		}
		h := hmac.New(mk, key)
		h.Write(data)
		return h.Sum(nil), nil
	})

	def("retry.always", []string{"exception"}, func(*frame, map[string]any) (any, error) { return true, nil })
	def("retry.never", []string{"exception"}, func(*frame, map[string]any) (any, error) { return false, nil })

	def("events.create_callback_endpoint", []string{"http_callback_method"}, func(f *frame, a map[string]any) (any, error) {
		method := "POST"
		if v, ok := a["http_callback_method"]; ok && v != nil {
			s, ok := v.(string)
			if !ok {
				return nil, newErr("TypeError", "events.create_callback_endpoint: http_callback_method must be a string, got a %s", typeName(v))
			}
			method = strings.ToUpper(s)
		}
		if !callbackMethods[method] {
			return nil, newErr("ValueError", "events.create_callback_endpoint: %q isn't an HTTP method callbacks accept. Use GET, HEAD, POST, PUT, DELETE, OPTIONS or PATCH", method)
		}
		if f.m.env.CreateCallback == nil {
			return nil, newErr("NotImplementedError", "events.create_callback_endpoint isn't available here: callbacks need the Workflows service of gcp-local")
		}
		url, err := f.m.env.CreateCallback(method)
		if err != nil {
			return nil, err
		}
		return map[string]any{"url": url}, nil
	})
	def("events.await_callback", []string{"callback", "timeout"}, func(f *frame, a map[string]any) (any, error) {
		cb, err := mapArg(a, "events.await_callback", "callback")
		if err != nil {
			return nil, err
		}
		url, ok := cb["url"].(string)
		if !ok {
			return nil, newErr("ValueError", "events.await_callback: callback needs a url, as events.create_callback_endpoint returns")
		}
		timeout := defaultCallbackTimeout
		if v, ok := a["timeout"]; ok && v != nil {
			if !isNumber(v) {
				return nil, newErr("TypeError", "events.await_callback: timeout must be a number of seconds, got a %s", typeName(v))
			}
			if timeout = toFloat(v); timeout < 0 {
				return nil, newErr("ValueError", "events.await_callback: timeout can't be negative")
			}
		}
		if f.m.env.AwaitCallback == nil {
			return nil, newErr("NotImplementedError", "events.await_callback isn't available here: callbacks need the Workflows service of gcp-local")
		}
		return f.m.env.AwaitCallback(f.ctx, url, time.Duration(timeout*float64(time.Second)))
	})

	// experimental.executions: thin wrappers over the executions run
	// connector. The argument names are a guess; Google doesn't document them.
	const runConnector = "googleapis." + execPrefix + "run"
	runOne := func(f *frame, fn, workflow string, a map[string]any, arg any) (any, error) {
		parent := "projects/" + f.m.env.Vars["GOOGLE_CLOUD_PROJECT_ID"] + "/locations/" + f.m.env.Vars["GOOGLE_CLOUD_LOCATION"]
		if p, ok := a["project_id"].(string); ok {
			parent = "projects/" + p + "/locations/" + f.m.env.Vars["GOOGLE_CLOUD_LOCATION"]
		}
		if l, ok := a["location"].(string); ok {
			parent = parent[:strings.Index(parent, "/locations/")] + "/locations/" + l
		}
		body := map[string]any{}
		if arg != nil {
			enc, err := encodeJSON(arg)
			if err != nil {
				return nil, newErr("ValueError", "%s: the argument can't be written as JSON: %s", fn, err)
			}
			body["argument"] = string(enc)
		}
		res, err := f.callNamed(runConnector, map[string]any{"parent": parent + "/workflows/" + workflow, "body": body})
		if err != nil {
			return nil, err
		}
		exec, _ := res.(map[string]any)
		out, _ := exec["result"].(string)
		if out == "" {
			return nil, nil
		}
		return decodeJSON([]byte(out))
	}
	def("experimental.executions.run", []string{"workflow_id", "argument", "project_id", "location"}, func(f *frame, a map[string]any) (any, error) {
		id, err := strArg(a, "experimental.executions.run", "workflow_id")
		if err != nil {
			return nil, err
		}
		return runOne(f, "experimental.executions.run", id, a, a["argument"])
	})
	def("experimental.executions.map", []string{"workflow_id", "arguments", "project_id", "location"}, func(f *frame, a map[string]any) (any, error) {
		id, err := strArg(a, "experimental.executions.map", "workflow_id")
		if err != nil {
			return nil, err
		}
		args, err := listArg(a, "experimental.executions.map", "arguments")
		if err != nil {
			return nil, err
		}
		out := make([]any, len(args))
		for i, arg := range args {
			if out[i], err = runOne(f, "experimental.executions.map", id, a, arg); err != nil {
				return nil, err
			}
		}
		return out, nil
	})
}
