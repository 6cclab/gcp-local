package apigateway_test

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/apigatewaymanagementapi"
	apigwv2 "github.com/aws/aws-sdk-go-v2/service/apigatewayv2"
	v2types "github.com/aws/aws-sdk-go-v2/service/apigatewayv2/types"
	"github.com/gorilla/websocket"
)

// wsAPI is a WebSocket API with a stage, deployed, and its calls.
type wsAPI struct {
	e     *env
	id    string
	stage string
}

// lambdaCalls records what a fake function was called with, in order.
type lambdaCalls struct {
	mu     sync.Mutex
	events []map[string]any
	ch     chan map[string]any
}

func newLambdaCalls() *lambdaCalls { return &lambdaCalls{ch: make(chan map[string]any, 32)} }

func (c *lambdaCalls) record(payload []byte) map[string]any {
	var ev map[string]any
	json.Unmarshal(payload, &ev)
	c.mu.Lock()
	c.events = append(c.events, ev)
	c.mu.Unlock()
	c.ch <- ev
	return ev
}

// next waits for the next call. The wait only ends the test when a call
// never comes; it isn't what a test asserts.
func (c *lambdaCalls) next(t *testing.T) map[string]any {
	t.Helper()
	select {
	case ev := <-c.ch:
		return ev
	case <-time.After(30 * time.Second):
		t.Fatal("the function wasn't called")
		return nil
	}
}

func context_(ev map[string]any) map[string]any { return ev["requestContext"].(map[string]any) }

// newWebSocketAPI makes a WebSocket API whose routes all call one function
// (arn), with a two-way $default route, and deploys it to a stage.
func (e *env) newWebSocketAPI(name, arn string, routeKeys ...string) *wsAPI {
	e.t.Helper()
	ctx := e.ctx()
	api, err := e.v2.CreateApi(ctx, &apigwv2.CreateApiInput{Name: aws.String(name), ProtocolType: v2types.ProtocolTypeWebsocket,
		RouteSelectionExpression: aws.String("$request.body.action")})
	e.must(err)
	if aws.ToString(api.RouteSelectionExpression) != "$request.body.action" || !strings.HasPrefix(aws.ToString(api.ApiEndpoint), "ws://") {
		e.t.Fatalf("API = %+v", api)
	}
	integration, err := e.v2.CreateIntegration(ctx, &apigwv2.CreateIntegrationInput{ApiId: api.ApiId, IntegrationType: v2types.IntegrationTypeAwsProxy,
		IntegrationUri: aws.String(lambdaURI(arn))})
	e.must(err)
	for _, key := range routeKeys {
		in := &apigwv2.CreateRouteInput{ApiId: api.ApiId, RouteKey: aws.String(key), Target: aws.String("integrations/" + aws.ToString(integration.IntegrationId))}
		if key == "$default" {
			in.RouteResponseSelectionExpression = aws.String("$default")
		}
		route, err := e.v2.CreateRoute(ctx, in)
		e.must(err)
		if key == "$default" {
			_, err = e.v2.CreateRouteResponse(ctx, &apigwv2.CreateRouteResponseInput{ApiId: api.ApiId, RouteId: route.RouteId, RouteResponseKey: aws.String("$default")})
			e.must(err)
		}
	}
	_, err = e.v2.CreateStage(ctx, &apigwv2.CreateStageInput{ApiId: api.ApiId, StageName: aws.String("prod")})
	e.must(err)
	_, err = e.v2.CreateDeployment(ctx, &apigwv2.CreateDeploymentInput{ApiId: api.ApiId, StageName: aws.String("prod")})
	e.must(err)
	return &wsAPI{e: e, id: aws.ToString(api.ApiId), stage: "prod"}
}

// dial opens a WebSocket connection to the stage by its host form.
func (a *wsAPI) dial(header http.Header) (*websocket.Conn, *http.Response, error) {
	return websocketDialer(a.e).Dial("ws://"+a.id+".execute-api.us-east-1.localhost/"+a.stage, header)
}

// websocketDialer connects to the edge whatever host name the URL has, so a
// test can use the host forms without DNS.
func websocketDialer(e *env) *websocket.Dialer {
	u, _ := url.Parse(e.st.URL)
	return &websocket.Dialer{NetDialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, u.Host)
	}}
}

func (a *wsAPI) mustDial(t *testing.T, header http.Header) *websocket.Conn {
	t.Helper()
	conn, _, err := a.dial(header)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

// manage is an ApiGatewayManagementApi client, with the stage's endpoint in
// the path form, as an SDK user points it at aws-local.
func (a *wsAPI) manage(path string) *apigatewaymanagementapi.Client {
	return apigatewaymanagementapi.NewFromConfig(a.e.st.Config(), func(o *apigatewaymanagementapi.Options) {
		o.BaseEndpoint = aws.String(a.e.st.URL + path)
	})
}

func readText(t *testing.T, conn *websocket.Conn) string {
	t.Helper()
	conn.SetReadDeadline(time.Now().Add(30 * time.Second)) // a backstop for a message that never comes
	kind, data, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if kind != websocket.TextMessage {
		t.Fatalf("message kind %d", kind)
	}
	return string(data)
}

func TestWebSocketConnectMessageAndManagement(t *testing.T) {
	e := start(t)
	calls := newLambdaCalls()
	arn := e.lambda.on("chat", func(payload []byte) (string, string) {
		ev := calls.record(payload)
		switch context_(ev)["routeKey"] {
		case "send":
			return `{"statusCode":200}`, ""
		case "$default":
			return `"echo:` + ev["body"].(string) + `"`, ""
		}
		return `{"statusCode":200}`, ""
	})
	api := e.newWebSocketAPI("chat", arn, "$connect", "$disconnect", "$default", "send")

	conn := api.mustDial(t, nil)
	connect := calls.next(t)
	rc := context_(connect)
	connectionID, _ := rc["connectionId"].(string)
	if rc["routeKey"] != "$connect" || rc["eventType"] != "CONNECT" || rc["stage"] != "prod" || rc["apiId"] != api.id ||
		rc["domainName"] != api.id+".execute-api.us-east-1.localhost" || !strings.HasSuffix(connectionID, "=") || len(connectionID) != 16 {
		t.Fatalf("$connect context = %v", rc)
	}
	if h := connect["headers"].(map[string]any); h["Sec-Websocket-Key"] == nil {
		t.Errorf("$connect headers = %v", h)
	}

	// A message the body routes to a route with no route response gets no reply.
	if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"action":"send","text":"hi"}`)); err != nil {
		t.Fatal(err)
	}
	msg := calls.next(t)
	mc := context_(msg)
	if mc["routeKey"] != "send" || mc["eventType"] != "MESSAGE" || mc["connectionId"] != connectionID || mc["messageId"] == nil ||
		msg["body"] != `{"action":"send","text":"hi"}` || msg["isBase64Encoded"] != false {
		t.Fatalf("message event = %v", msg)
	}

	// $default is a two-way route: the function's answer comes back.
	conn.WriteMessage(websocket.TextMessage, []byte(`hello`))
	if got := readText(t, conn); got != "echo:hello" {
		t.Fatalf("reply = %q", got)
	}
	if ev := calls.next(t); context_(ev)["routeKey"] != "$default" {
		t.Fatalf("event = %v", ev)
	}

	// The @connections API, in the two forms an SDK user can point it at.
	for name, path := range map[string]string{"path form": "/_aws-local/execute-api/" + api.id + "/prod", "bare edge": "/prod"} {
		client := api.manage(path)
		_, err := client.PostToConnection(e.ctx(), &apigatewaymanagementapi.PostToConnectionInput{ConnectionId: aws.String(connectionID), Data: []byte("pushed via " + name)})
		e.must(err)
		if got := readText(t, conn); got != "pushed via "+name {
			t.Fatalf("%s: pushed message = %q", name, got)
		}
		info, err := client.GetConnection(e.ctx(), &apigatewaymanagementapi.GetConnectionInput{ConnectionId: aws.String(connectionID)})
		e.must(err)
		if aws.ToString(info.Identity.SourceIp) != "127.0.0.1" || info.ConnectedAt == nil || info.LastActiveAt == nil {
			t.Fatalf("%s: connection = %+v", name, info)
		}
	}
	_, err := api.manage("/prod").PostToConnection(e.ctx(), &apigatewaymanagementapi.PostToConnectionInput{ConnectionId: aws.String("nope1234567890="), Data: []byte("x")})
	if code(err) != "GoneException" {
		t.Errorf("post to an unknown connection: %v", err)
	}

	// Deleting the connection closes it and runs $disconnect.
	_, err = api.manage("/prod").DeleteConnection(e.ctx(), &apigatewaymanagementapi.DeleteConnectionInput{ConnectionId: aws.String(connectionID)})
	e.must(err)
	conn.SetReadDeadline(time.Now().Add(30 * time.Second))
	if _, _, err := conn.ReadMessage(); !websocket.IsCloseError(err, websocket.CloseNormalClosure) {
		t.Fatalf("after DeleteConnection: %v", err)
	}
	if ev := calls.next(t); context_(ev)["eventType"] != "DISCONNECT" || context_(ev)["disconnectStatusCode"] != float64(1000) {
		t.Fatalf("$disconnect event = %v", ev)
	}
	_, err = api.manage("/prod").GetConnection(e.ctx(), &apigatewaymanagementapi.GetConnectionInput{ConnectionId: aws.String(connectionID)})
	if code(err) != "GoneException" {
		t.Errorf("get after delete: %v", err)
	}
}

func TestWebSocketIdleAndMaximumDuration(t *testing.T) {
	e := start(t)
	calls := newLambdaCalls()
	arn := e.lambda.on("idle", func(payload []byte) (string, string) { calls.record(payload); return `{"statusCode":200}`, "" })
	api := e.newWebSocketAPI("idle", arn, "$connect", "$disconnect", "$default")

	idle := api.mustDial(t, nil)
	calls.next(t) // $connect
	busy := api.mustDial(t, nil)
	calls.next(t)

	e.clock.Advance(9 * time.Minute)
	busy.WriteMessage(websocket.TextMessage, []byte(`{}`))
	calls.next(t) // the message: the connection is active again
	e.svc.Tick(e.ctx())
	e.clock.Advance(2 * time.Minute) // idle: 11 minutes, busy: 2 minutes
	e.svc.Tick(e.ctx())

	idle.SetReadDeadline(time.Now().Add(30 * time.Second))
	if _, _, err := idle.ReadMessage(); !websocket.IsCloseError(err, websocket.CloseGoingAway) {
		t.Fatalf("idle connection: %v", err)
	}
	if ev := calls.next(t); context_(ev)["eventType"] != "DISCONNECT" || context_(ev)["disconnectStatusCode"] != float64(1001) {
		t.Fatalf("$disconnect event = %v", ev)
	}
	// The connection that sent a message is still open: a message gets through.
	busy.WriteMessage(websocket.TextMessage, []byte(`{"n":1}`))
	if ev := calls.next(t); context_(ev)["eventType"] != "MESSAGE" {
		t.Fatalf("busy connection's event = %v", ev)
	}

	// Two hours after connecting, even a connection that stays active is closed.
	for i := 0; i < 11; i++ {
		e.clock.Advance(10 * time.Minute)
		busy.WriteMessage(websocket.TextMessage, []byte(`{"n":2}`))
		calls.next(t)
	}
	e.svc.Tick(e.ctx())
	busy.SetReadDeadline(time.Now().Add(30 * time.Second))
	var err error
	for err == nil { // the two-way $default route answered each message first
		_, _, err = busy.ReadMessage()
	}
	if !websocket.IsCloseError(err, websocket.CloseGoingAway) {
		t.Fatalf("connection past two hours: %v", err)
	}
}

func TestWebSocketRequestAuthorizerAndRefusals(t *testing.T) {
	e := start(t)
	calls := newLambdaCalls()
	arn := e.lambda.on("app", func(payload []byte) (string, string) {
		ev := calls.record(payload)
		if context_(ev)["routeKey"] == "$connect" && ev["queryStringParameters"] != nil && ev["queryStringParameters"].(map[string]any)["refuse"] == "yes" {
			return `{"statusCode":403}`, ""
		}
		return `{"statusCode":200}`, ""
	})
	authzArn := e.lambda.on("authz", func(payload []byte) (string, string) {
		var ev map[string]any
		json.Unmarshal(payload, &ev)
		effect := "Deny"
		if ev["headers"].(map[string]any)["Auth"] == "letmein" {
			effect = "Allow"
		}
		out, _ := json.Marshal(map[string]any{"principalId": "ana", "context": map[string]any{"team": "blue"},
			"policyDocument": map[string]any{"Version": "2012-10-17", "Statement": []any{map[string]any{"Effect": effect, "Action": "execute-api:Invoke", "Resource": ev["methodArn"]}}}})
		return string(out), ""
	})
	api := e.newWebSocketAPI("secure", arn, "$connect", "$default")
	ctx := e.ctx()
	authz, err := e.v2.CreateAuthorizer(ctx, &apigwv2.CreateAuthorizerInput{ApiId: aws.String(api.id), Name: aws.String("header"), AuthorizerType: v2types.AuthorizerTypeRequest,
		AuthorizerUri: aws.String(lambdaURI(authzArn)), IdentitySource: []string{"route.request.header.Auth"}})
	e.must(err)
	routes, err := e.v2.GetRoutes(ctx, &apigwv2.GetRoutesInput{ApiId: aws.String(api.id)})
	e.must(err)
	for _, r := range routes.Items {
		if aws.ToString(r.RouteKey) == "$connect" {
			_, err = e.v2.UpdateRoute(ctx, &apigwv2.UpdateRouteInput{ApiId: aws.String(api.id), RouteId: r.RouteId, AuthorizationType: v2types.AuthorizationTypeCustom, AuthorizerId: authz.AuthorizerId})
			e.must(err)
		}
	}
	_, err = e.v2.CreateDeployment(ctx, &apigwv2.CreateDeploymentInput{ApiId: aws.String(api.id), StageName: aws.String("prod")})
	e.must(err)

	if _, resp, err := api.dial(nil); err == nil || resp == nil || resp.StatusCode != 401 {
		t.Fatalf("connect without the identity source: %v, %v", err, resp)
	}
	if _, resp, err := api.dial(http.Header{"Auth": {"wrong"}}); err == nil || resp == nil || resp.StatusCode != 403 {
		t.Fatalf("connect with a denied identity: %v, %v", err, resp)
	}
	conn := api.mustDial(t, http.Header{"Auth": {"letmein"}})
	connect := calls.next(t)
	if auth := context_(connect)["authorizer"].(map[string]any); auth["principalId"] != "ana" || auth["team"] != "blue" {
		t.Fatalf("authorizer in the $connect event = %v", auth)
	}
	conn.WriteMessage(websocket.TextMessage, []byte(`{}`))
	if auth := context_(calls.next(t))["authorizer"].(map[string]any); auth["team"] != "blue" {
		t.Fatalf("authorizer in the message event = %v", auth)
	}

	// A $connect integration that answers 403 refuses the connection.
	if _, resp, err := api.dial(http.Header{"Auth": {"letmein"}}); err != nil {
		t.Fatal(err, resp)
	}
	calls.next(t)
	_, resp, err := websocketDialer(e).Dial("ws://"+api.id+".execute-api.us-east-1.localhost/prod?refuse=yes", http.Header{"Auth": {"letmein"}})
	if err == nil || resp == nil || resp.StatusCode != 403 {
		t.Fatalf("a $connect that answers 403: %v, %v", err, resp)
	}

	// A plain HTTP request to a WebSocket API isn't served.
	if r := e.send("GET", e.st.URL+"/prod", api.id+".execute-api.us-east-1.localhost", "", nil); r.status != 426 {
		t.Errorf("plain GET = %d %s", r.status, r.body)
	}
}

func TestWebSocketMessageWithNoRoute(t *testing.T) {
	e := start(t)
	calls := newLambdaCalls()
	arn := e.lambda.on("only", func(payload []byte) (string, string) { calls.record(payload); return `{"statusCode":200}`, "" })
	api := e.newWebSocketAPI("narrow", arn, "send") // no $default route
	conn := api.mustDial(t, nil)
	conn.WriteMessage(websocket.TextMessage, []byte(`{"action":"other"}`))
	var reply map[string]any
	if err := json.Unmarshal([]byte(readText(t, conn)), &reply); err != nil || reply["message"] != "Forbidden" || reply["connectionId"] == nil {
		t.Fatalf("reply = %v, %v", reply, err)
	}
	if n := e.lambda.count(arn); n != 0 {
		t.Errorf("the function was called %d times", n)
	}
}
