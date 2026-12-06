package workflows

// Connectors: googleapis.<service>.<version>.<resource>.<method> calls
// that a workflow makes to Google APIs, sent here to the gcp-local
// service that serves the API. Each connector is a row in routes: the HTTP
// method and path of the REST call it stands for.

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// route is the REST call behind a connector. In path, {name} takes the
// argument of that name, escaped; {+name} keeps its slashes (a resource
// name). The other arguments go in the query, and body is the request body.
type route struct {
	service string // gcp-local service that serves it
	method  string
	path    string
	raw     bool // a string body is sent as it is, as an upload
}

const execPrefix = "workflowexecutions.v1.projects.locations.workflows.executions."

var routes = map[string]route{
	"pubsub.v1.projects.topics.publish":            {"pubsub", "POST", "/v1/{+topic}:publish", false},
	"pubsub.v1.projects.topics.create":             {"pubsub", "PUT", "/v1/{+name}", false},
	"pubsub.v1.projects.topics.get":                {"pubsub", "GET", "/v1/{+topic}", false},
	"pubsub.v1.projects.topics.delete":             {"pubsub", "DELETE", "/v1/{+topic}", false},
	"pubsub.v1.projects.topics.list":               {"pubsub", "GET", "/v1/{+project}/topics", false},
	"pubsub.v1.projects.subscriptions.create":      {"pubsub", "PUT", "/v1/{+name}", false},
	"pubsub.v1.projects.subscriptions.get":         {"pubsub", "GET", "/v1/{+subscription}", false},
	"pubsub.v1.projects.subscriptions.delete":      {"pubsub", "DELETE", "/v1/{+subscription}", false},
	"pubsub.v1.projects.subscriptions.pull":        {"pubsub", "POST", "/v1/{+subscription}:pull", false},
	"pubsub.v1.projects.subscriptions.acknowledge": {"pubsub", "POST", "/v1/{+subscription}:acknowledge", false},

	"secretmanager.v1.projects.secrets.create":          {"secretmanager", "POST", "/v1/{+parent}/secrets", false},
	"secretmanager.v1.projects.secrets.get":             {"secretmanager", "GET", "/v1/{+name}", false},
	"secretmanager.v1.projects.secrets.list":            {"secretmanager", "GET", "/v1/{+parent}/secrets", false},
	"secretmanager.v1.projects.secrets.delete":          {"secretmanager", "DELETE", "/v1/{+name}", false},
	"secretmanager.v1.projects.secrets.addVersion":      {"secretmanager", "POST", "/v1/{+parent}:addVersion", false},
	"secretmanager.v1.projects.secrets.versions.access": {"secretmanager", "GET", "/v1/{+name}:access", false},
	"secretmanager.v1.projects.secrets.versions.get":    {"secretmanager", "GET", "/v1/{+name}", false},

	"storage.v1.buckets.insert": {"storage", "POST", "/storage/v1/b", false},
	"storage.v1.buckets.get":    {"storage", "GET", "/storage/v1/b/{bucket}", false},
	"storage.v1.buckets.list":   {"storage", "GET", "/storage/v1/b", false},
	"storage.v1.buckets.delete": {"storage", "DELETE", "/storage/v1/b/{bucket}", false},
	"storage.v1.objects.insert": {"storage", "POST", "/upload/storage/v1/b/{bucket}/o", true},
	"storage.v1.objects.get":    {"storage", "GET", "/storage/v1/b/{bucket}/o/{object}", false},
	"storage.v1.objects.list":   {"storage", "GET", "/storage/v1/b/{bucket}/o", false},
	"storage.v1.objects.delete": {"storage", "DELETE", "/storage/v1/b/{bucket}/o/{object}", false},

	"firestore.v1.projects.databases.documents.get":            {"firestore", "GET", "/v1/{+name}", false},
	"firestore.v1.projects.databases.documents.list":           {"firestore", "GET", "/v1/{+parent}/{collectionId}", false},
	"firestore.v1.projects.databases.documents.createDocument": {"firestore", "POST", "/v1/{+parent}/{collectionId}", false},
	"firestore.v1.projects.databases.documents.patch":          {"firestore", "PATCH", "/v1/{+name}", false},
	"firestore.v1.projects.databases.documents.delete":         {"firestore", "DELETE", "/v1/{+name}", false},
	"firestore.v1.projects.databases.documents.commit":         {"firestore", "POST", "/v1/{+database}/documents:commit", false},
	"firestore.v1.projects.databases.documents.batchGet":       {"firestore", "POST", "/v1/{+database}/documents:batchGet", false},
	"firestore.v1.projects.databases.documents.runQuery":       {"firestore", "POST", "/v1/{+parent}:runQuery", false},

	"cloudtasks.v2.projects.locations.queues.get":          {"tasks", "GET", "/v2/{+name}", false},
	"cloudtasks.v2.projects.locations.queues.list":         {"tasks", "GET", "/v2/{+parent}/queues", false},
	"cloudtasks.v2.projects.locations.queues.create":       {"tasks", "POST", "/v2/{+parent}/queues", false},
	"cloudtasks.v2.projects.locations.queues.tasks.create": {"tasks", "POST", "/v2/{+parent}/tasks", false},
	"cloudtasks.v2.projects.locations.queues.tasks.get":    {"tasks", "GET", "/v2/{+name}", false},
	"cloudtasks.v2.projects.locations.queues.tasks.list":   {"tasks", "GET", "/v2/{+parent}/tasks", false},
	"cloudtasks.v2.projects.locations.queues.tasks.delete": {"tasks", "DELETE", "/v2/{+name}", false},
	"cloudtasks.v2.projects.locations.queues.tasks.run":    {"tasks", "POST", "/v2/{+name}:run", false},

	execPrefix + "create": {"workflows", "POST", "/v1/{+parent}/executions", false},
	execPrefix + "get":    {"workflows", "GET", "/v1/{+name}", false},
	execPrefix + "list":   {"workflows", "GET", "/v1/{+parent}/executions", false},
	execPrefix + "cancel": {"workflows", "POST", "/v1/{+name}:cancel", false},

	"workflows.v1.projects.locations.workflows.get":  {"workflows", "GET", "/v1/{+name}", false},
	"workflows.v1.projects.locations.workflows.list": {"workflows", "GET", "/v1/{+parent}/workflows", false},
}

// Connectors sends connector calls to gcp-local's services.
type Connectors struct {
	// Endpoints maps a gcp-local service name to its base URL
	// (http://localhost:9023).
	Endpoints map[string]string
	Client    *http.Client
	// Token returns the access token connector calls carry: the workflow's
	// service account's. Nil sends none (gcp-local doesn't enforce IAM).
	Token func() (string, error)
	// Sleep waits on the clock, between polls of a finished execution.
	Sleep func(ctx context.Context, d time.Duration) error
}

func notEmulated(name string) *wfError {
	return newErr("NotImplementedError", "the connector %s isn't emulated by gcp-local. It handles Pub/Sub, Secret Manager, Cloud Storage, Firestore, Cloud Tasks and Workflows executions; call other APIs with http.post and a URL", name)
}

// Call runs a connector.
func (c *Connectors) Call(ctx context.Context, name string, args map[string]any) (any, error) {
	key := strings.TrimPrefix(name, "googleapis.")
	if key == execPrefix+"run" {
		return c.runExecution(ctx, name, args)
	}
	r, ok := routes[key]
	if !ok {
		return nil, notEmulated(name)
	}
	return c.send(ctx, name, r, args)
}

func (c *Connectors) send(ctx context.Context, name string, r route, args map[string]any) (any, error) {
	base := c.Endpoints[r.service]
	if base == "" {
		return nil, newErr("ConnectionError", "%s needs the %s service, which isn't running in gcp-local. Enable it in the config and start again", name, r.service)
	}
	used := map[string]bool{"body": true, "connector_params": true, "timeout": true, "skip_polling": true}
	var path strings.Builder
	tmpl := r.path
	for {
		i := strings.IndexByte(tmpl, '{')
		if i < 0 {
			path.WriteString(tmpl)
			break
		}
		j := strings.IndexByte(tmpl, '}')
		path.WriteString(tmpl[:i])
		v := tmpl[i+1 : j]
		keep := strings.HasPrefix(v, "+")
		v = strings.TrimPrefix(v, "+")
		val, ok := args[v]
		if !ok {
			return nil, newErr("TypeError", "%s needs the argument %q", name, v)
		}
		s, ok := val.(string)
		if !ok {
			return nil, newErr("TypeError", "%s: %q must be a string, got a %s", name, v, typeName(val))
		}
		used[v] = true
		if keep {
			path.WriteString(s)
		} else {
			path.WriteString(url.PathEscape(s))
		}
		tmpl = tmpl[j+1:]
	}
	q := url.Values{}
	for k, v := range args {
		if used[k] {
			continue
		}
		if l, ok := v.([]any); ok {
			for _, e := range l {
				q.Add(k, toText(e))
			}
		} else {
			q.Set(k, toText(v))
		}
	}
	var body io.Reader
	contentType := ""
	switch b := args["body"].(type) {
	case nil:
	case string:
		if !r.raw {
			return nil, newErr("TypeError", "%s: body must be a map", name)
		}
		body, contentType = strings.NewReader(b), "text/plain"
	case []byte:
		body, contentType = strings.NewReader(string(b)), "application/octet-stream"
	default:
		enc, err := encodeJSON(b)
		if err != nil {
			return nil, newErr("ValueError", "%s: the body can't be written as JSON: %s", name, err)
		}
		body, contentType = strings.NewReader(string(enc)), "application/json"
	}
	if r.raw && q.Get("uploadType") == "" {
		q.Set("uploadType", "media")
	}
	endpoint := strings.TrimSuffix(base, "/") + path.String()
	if len(q) > 0 {
		endpoint += "?" + q.Encode()
	}
	timeout := 300 * time.Second
	if t, ok := args["timeout"]; ok && isNumber(t) {
		timeout = time.Duration(toFloat(t) * float64(time.Second))
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, r.method, endpoint, body)
	if err != nil {
		return nil, newErr("ValueError", "%s: %s", name, err)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if c.Token != nil {
		token, err := c.Token()
		if err != nil {
			return nil, newErr("AuthError", "%s: couldn't get an access token for the workflow's service account: %s", name, err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
	}
	client := c.Client
	if client == nil {
		client = http.DefaultClient
	}
	res, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil && !errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, ctx.Err()
		}
		return nil, &wfError{val: map[string]any{"message": "ConnectionError: " + name + " couldn't reach gcp-local: " + err.Error(), "tags": []any{"ConnectionError"}}}
	}
	defer res.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(res.Body, maxHTTPBody))
	var parsed any = string(data)
	if v, err := decodeJSON(data); err == nil {
		parsed = v
	} else if len(data) == 0 {
		parsed = map[string]any{}
	}
	if res.StatusCode >= 400 {
		return nil, &wfError{val: map[string]any{
			"message": "HTTP server responded with error code " + http.StatusText(res.StatusCode),
			"tags":    []any{"HttpError"}, "code": int64(res.StatusCode), "body": parsed}}
	}
	return parsed, nil
}

// runExecution starts an execution and waits for it, as the run connector
// does, and returns the finished execution.
func (c *Connectors) runExecution(ctx context.Context, name string, args map[string]any) (any, error) {
	created, err := c.send(ctx, name, routes[execPrefix+"create"], args)
	if err != nil {
		return nil, err
	}
	exec, _ := created.(map[string]any)
	execName, _ := exec["name"].(string)
	for {
		state, _ := exec["state"].(string)
		switch state {
		case "SUCCEEDED":
			return exec, nil
		case "FAILED", "CANCELLED":
			msg := "the execution " + execName + " ended as " + state
			if e, ok := exec["error"].(map[string]any); ok {
				msg += ": " + toText(e["payload"])
			}
			return nil, &wfError{val: map[string]any{"message": "ExecutionError: " + msg, "tags": []any{"ExecutionError"}, "execution": exec}}
		}
		sleep := c.Sleep
		if sleep == nil {
			sleep = func(ctx context.Context, d time.Duration) error {
				select {
				case <-time.After(d):
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			}
		}
		if err := sleep(ctx, time.Second); err != nil {
			return nil, err
		}
		got, err := c.send(ctx, name, routes[execPrefix+"get"], map[string]any{"name": execName})
		if err != nil {
			return nil, err
		}
		exec, _ = got.(map[string]any)
	}
}
