package main

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func init() {
	awsExamples = append(awsExamples, awsExample{
		dir: "apigateway-advanced", resources: 28,
		imports: []importCheck{
			{"aws_api_gateway_domain_name.store", "store.example.com", []string{"store.example.com", "REGIONAL"}},
			{"aws_api_gateway_base_path_mapping.green", "store.example.com/green", []string{"green"}},
			{"aws_apigatewayv2_api.ws", "output:ws_api_id", []string{"chat", "WEBSOCKET"}},
			{"aws_apigatewayv2_stage.ws", "output:ws_stage_import_id", []string{"prod", "auto_deploy"}},
			{"aws_apigatewayv2_domain_name.api", "api.example.com", []string{"api.example.com", "REGIONAL"}},
			{"aws_apigatewayv2_api_mapping.ws", "output:ws_mapping_import_id", []string{"ws"}},
		},
		check: checkAPIGatewayAdvanced,
	})
}

// edgeGet sends a GET to the edge with another Host, as a custom domain or an
// execute-api host name arrives.
func edgeGet(t *testing.T, inst *instance, host, path string) (int, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, inst.url+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = host
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(body)
}

func checkAPIGatewayAdvanced(t *testing.T, inst *instance, tf func(...string) string) {
	t.Helper()
	output := func(name string) string { return strings.TrimSpace(tf("output", "-raw", name)) }

	// The blue stage caches /hello for a minute: ten requests for one q, one answer.
	// (The answer holds the request's time in milliseconds, so an uncached run differs.)
	seen := map[string]bool{}
	for i := 0; i < 10; i++ {
		status, body := edgeGet(t, inst, "store.example.com", "/blue/hello?q=cache")
		if status != 200 || !strings.Contains(body, `"release": "blue"`) {
			t.Fatalf("blue /hello: %d %s", status, body)
		}
		seen[body] = true
	}
	if len(seen) != 1 {
		t.Errorf("the cached stage gave %d different answers: %v", len(seen), seen)
	}

	// The green stage sends half its traffic to the canary, with its own release variable.
	releases := map[string]bool{}
	for i := 0; i < 60 && len(releases) < 2; i++ {
		_, body := edgeGet(t, inst, "store.example.com.localhost", "/green/hello?q=canary")
		releases[between(body, `"release": "`, `"`)] = true
	}
	if !releases["green"] || !releases["canary"] {
		t.Errorf("releases seen on the green stage: %v, want green and canary", releases)
	}
	if status, _ := edgeGet(t, inst, "store.example.com", "/red/hello"); status != 403 {
		t.Errorf("a path with no mapping: %d", status)
	}

	// The /ping route allows a burst of 2 and refills slowly, so the third request is throttled.
	host := output("http_api_id") + ".execute-api.us-east-1.localhost"
	var statuses []int
	for i := 0; i < 3; i++ {
		status, _ := edgeGet(t, inst, host, "/ping")
		statuses = append(statuses, status)
	}
	if statuses[0] == 429 || statuses[1] == 429 || statuses[2] != 429 {
		t.Errorf("statuses of three requests to a route with a burst of 2: %v", statuses)
	}

	// The WebSocket API takes connections by its own name and through the domain mapping, and
	// a connection can be pushed to through @connections.
	u, err := url.Parse(inst.url)
	if err != nil {
		t.Fatal(err)
	}
	dialer := websocket.Dialer{NetDialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, u.Host)
	}}
	api := output("ws_api_id")
	for _, endpoint := range []string{"ws://" + api + ".execute-api.us-east-1.localhost/prod", "ws://api.example.com/ws"} {
		conn, _, err := dialer.Dial(endpoint, nil)
		if err != nil {
			t.Fatalf("connect to %s: %v", endpoint, err)
		}
		conn.SetReadDeadline(time.Now().Add(30 * time.Second))
		if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"action":"hello"}`)); err != nil {
			t.Fatal(err)
		}
		_, data, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("%s: %v", endpoint, err)
		}
		var reply struct{ ConnectionId string }
		if err := json.Unmarshal(data, &reply); err != nil || reply.ConnectionId == "" {
			t.Fatalf("%s: reply %q, %v", endpoint, data, err)
		}
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
			inst.url+"/_aws-local/execute-api/"+api+"/prod/@connections/"+url.PathEscape(reply.ConnectionId), strings.NewReader("pushed"))
		if err != nil {
			t.Fatal(err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("%s: post to the connection: %d", endpoint, resp.StatusCode)
		}
		if _, pushed, err := conn.ReadMessage(); err != nil || string(pushed) != "pushed" {
			t.Fatalf("%s: pushed message %q, %v", endpoint, pushed, err)
		}
		conn.Close()
	}
}

func between(s, before, after string) string {
	_, rest, ok := strings.Cut(s, before)
	if !ok {
		return ""
	}
	value, _, _ := strings.Cut(rest, after)
	return value
}
