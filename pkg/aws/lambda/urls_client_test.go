package lambda_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	sdk "github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/6cclab/stackyard/pkg/aws/awstest"
	"github.com/6cclab/stackyard/pkg/aws/lambda"
	"github.com/6cclab/stackyard/pkg/aws/lambda/lambdatest"
	"github.com/6cclab/stackyard/pkg/containers/containerstest"
)

func TestClientFunctionURLConfigs(t *testing.T) {
	ctx := t.Context()
	clock := awstest.NewClock()
	random := bytes.NewReader(append(bytes.Repeat([]byte{0}, 32), bytes.Repeat([]byte{35}, 32)...))
	edge, _, client := setup(t, lambda.Options{Runtime: containerstest.New(), Now: clock.Now, Random: random})
	name := aws.String("url-configs")
	fn := input(*name, &types.FunctionCode{ZipFile: archive(t, "main.py", "")})
	fn.Publish = true
	created := must[*sdk.CreateFunctionOutput](t)(client.CreateFunction(ctx, fn))
	alias := aws.String("live")
	must[*sdk.CreateAliasOutput](t)(client.CreateAlias(ctx, &sdk.CreateAliasInput{FunctionName: name, Name: alias, FunctionVersion: created.Version}))

	base := &sdk.CreateFunctionUrlConfigInput{FunctionName: name, AuthType: types.FunctionUrlAuthTypeNone}
	cfg := must[*sdk.CreateFunctionUrlConfigOutput](t)(client.CreateFunctionUrlConfig(ctx, base))
	endpoint := must[*url.URL](t)(url.Parse(edge.URL))
	wantURL := "http://" + strings.Repeat("a", 32) + ".lambda-url.us-east-1.localhost:" + endpoint.Port() + "/"
	if aws.ToString(cfg.FunctionUrl) != wantURL || cfg.InvokeMode != types.InvokeModeBuffered {
		t.Fatalf("create function URL = %+v", cfg)
	}
	_, err := client.CreateFunctionUrlConfig(ctx, base)
	checkError(t, err, "ResourceConflictException")
	_, err = client.CreateFunctionUrlConfig(ctx, &sdk.CreateFunctionUrlConfigInput{
		FunctionName: name, Qualifier: created.Version, AuthType: types.FunctionUrlAuthTypeNone,
	})
	checkError(t, err, "InvalidParameterValueException")

	aliasCfg := must[*sdk.CreateFunctionUrlConfigOutput](t)(client.CreateFunctionUrlConfig(ctx, &sdk.CreateFunctionUrlConfigInput{
		FunctionName: name, Qualifier: alias, AuthType: types.FunctionUrlAuthTypeAwsIam,
	}))
	if !strings.Contains(aws.ToString(aliasCfg.FunctionUrl), strings.Repeat("9", 32)) || !strings.HasSuffix(aws.ToString(aliasCfg.FunctionArn), ":live") {
		t.Fatalf("create alias URL = %+v", aliasCfg)
	}

	get := &sdk.GetFunctionUrlConfigInput{FunctionName: name, Qualifier: aws.String("$LATEST")}
	got := must[*sdk.GetFunctionUrlConfigOutput](t)(client.GetFunctionUrlConfig(ctx, get))
	if aws.ToString(got.FunctionUrl) != wantURL || aws.ToString(got.CreationTime) != aws.ToString(cfg.CreationTime) {
		t.Fatalf("get URL config = %+v", got)
	}
	clock.Advance(time.Second)
	updated := must[*sdk.UpdateFunctionUrlConfigOutput](t)(client.UpdateFunctionUrlConfig(ctx, &sdk.UpdateFunctionUrlConfigInput{
		FunctionName: name, InvokeMode: types.InvokeModeResponseStream, AuthType: types.FunctionUrlAuthTypeAwsIam,
		Cors: &types.Cors{AllowOrigins: []string{"https://example.com"}, MaxAge: aws.Int32(300)},
	}))
	if aws.ToString(updated.FunctionUrl) != wantURL || updated.InvokeMode != types.InvokeModeResponseStream ||
		updated.AuthType != types.FunctionUrlAuthTypeAwsIam || aws.ToInt32(updated.Cors.MaxAge) != 300 ||
		aws.ToString(updated.LastModifiedTime) == aws.ToString(got.LastModifiedTime) {
		t.Fatalf("update URL = %+v", updated)
	}

	list := must[*sdk.ListFunctionUrlConfigsOutput](t)(client.ListFunctionUrlConfigs(ctx, &sdk.ListFunctionUrlConfigsInput{FunctionName: name, MaxItems: aws.Int32(1)}))
	if len(list.FunctionUrlConfigs) != 1 || list.NextMarker == nil || aws.ToString(list.FunctionUrlConfigs[0].FunctionUrl) != wantURL {
		t.Fatalf("list URL configs = %+v", list)
	}
	list = must[*sdk.ListFunctionUrlConfigsOutput](t)(client.ListFunctionUrlConfigs(ctx, &sdk.ListFunctionUrlConfigsInput{FunctionName: name, Marker: list.NextMarker}))
	if len(list.FunctionUrlConfigs) != 1 || aws.ToString(list.FunctionUrlConfigs[0].FunctionUrl) != aws.ToString(aliasCfg.FunctionUrl) {
		t.Fatalf("list URL configs second page = %+v", list)
	}

	must[*sdk.DeleteFunctionUrlConfigOutput](t)(client.DeleteFunctionUrlConfig(ctx, &sdk.DeleteFunctionUrlConfigInput{FunctionName: name}))
	_, err = client.GetFunctionUrlConfig(ctx, get)
	checkError(t, err, "ResourceNotFoundException")
	must[*sdk.DeleteAliasOutput](t)(client.DeleteAlias(ctx, &sdk.DeleteAliasInput{FunctionName: name, Name: alias}))
	list = must[*sdk.ListFunctionUrlConfigsOutput](t)(client.ListFunctionUrlConfigs(ctx, &sdk.ListFunctionUrlConfigsInput{FunctionName: name}))
	if len(list.FunctionUrlConfigs) != 0 {
		t.Fatalf("URL survived alias deletion: %+v", list)
	}
}

func TestFunctionURLHTTP(t *testing.T) {
	fake := containerstest.New()
	events := make(chan map[string]any, 4)
	// The URL streams its response, so the function runs behind the Runtime API.
	fake.Handler = lambdatest.Handler(func(inv *lambdatest.Invocation, resp *lambdatest.Response) {
		var event map[string]any
		if err := json.Unmarshal(inv.Payload, &event); err != nil {
			resp.Fail("Runtime.UnmarshalError", err.Error())
			return
		}
		event["executedVersion"] = inv.Env["AWS_LAMBDA_FUNCTION_VERSION"]
		events <- event
		if event["rawPath"] == "/fail" {
			resp.Fail("Error", "private error")
			return
		}
		resp.Reply([]byte(`{"statusCode":201,"headers":{"x-reply":"yes"},"cookies":["a=1; Path=/","b=2"],"body":"AAE=","isBase64Encoded":true}`))
	})
	clock := awstest.NewClock()
	edge, _, _ := setup(t, lambda.Options{Runtime: fake, Now: clock.Now, Random: bytes.NewReader(make([]byte, 32))})
	const account = "123456789012"
	client := sdk.NewFromConfig(edge.ConfigAs(account, "test", ""))
	ctx := t.Context()
	fn := input("http-url", &types.FunctionCode{ZipFile: archive(t, "main.py", "")})
	fn.Role = aws.String("arn:aws:iam::" + account + ":role/function")
	fn.Publish = true
	created := must[*sdk.CreateFunctionOutput](t)(client.CreateFunction(ctx, fn))
	alias := aws.String("live")
	must[*sdk.CreateAliasOutput](t)(client.CreateAlias(ctx, &sdk.CreateAliasInput{
		FunctionName: fn.FunctionName, Name: alias, FunctionVersion: created.Version,
	}))
	cfg := must[*sdk.CreateFunctionUrlConfigOutput](t)(client.CreateFunctionUrlConfig(ctx, &sdk.CreateFunctionUrlConfigInput{
		FunctionName: fn.FunctionName, Qualifier: alias, AuthType: types.FunctionUrlAuthTypeAwsIam,
		InvokeMode: types.InvokeModeResponseStream,
		Cors: &types.Cors{
			AllowOrigins: []string{"https://example.com"}, AllowMethods: []string{"POST"}, AllowHeaders: []string{"x-example"},
			AllowCredentials: aws.Bool(true), ExposeHeaders: []string{"x-reply"}, MaxAge: aws.Int32(60),
		},
	}))
	domain := must[*url.URL](t)(url.Parse(*cfg.FunctionUrl))
	id, _, _ := strings.Cut(domain.Hostname(), ".")
	prefix := "/_aws-local/lambda-url/" + id
	send := func(method, path, host, auth string, preflight bool) (int, http.Header, []byte) {
		t.Helper()
		r := must[*http.Request](t)(http.NewRequestWithContext(ctx, method, edge.URL+path, strings.NewReader("hello")))
		if host != "" {
			r.Host = host
		}
		r.Header.Set("Origin", "https://example.com")
		r.Header.Set("Content-Type", "text/plain")
		r.Header.Set("User-Agent", "lambda-url-test")
		r.Header.Add("X-Example", "one")
		r.Header.Add("X-Example", "two")
		r.Header.Add("Cookie", "one=1; two=2")
		if preflight {
			r.Header.Set("Access-Control-Request-Method", "POST")
			r.Header.Set("Access-Control-Request-Headers", "x-example")
		}
		if auth != "" {
			r.Header.Set("Authorization", auth)
		}
		out := must[*http.Response](t)(http.DefaultClient.Do(r))
		defer out.Body.Close()
		return out.StatusCode, out.Header, must[[]byte](t)(io.ReadAll(out.Body))
	}
	status, headers, _ := send("OPTIONS", prefix+"/test", "", "", true)
	if status != 200 || headers.Get("Access-Control-Allow-Origin") != "https://example.com" ||
		headers.Get("Access-Control-Allow-Methods") != "POST" || headers.Get("Access-Control-Allow-Headers") != "x-example" ||
		headers.Get("Access-Control-Max-Age") != "60" || headers.Get("Access-Control-Allow-Credentials") != "true" {
		t.Fatalf("preflight = %d %v", status, headers)
	}
	status, _, body := send("POST", prefix+"/test", "", "Bearer token", false)
	if status != 403 || strings.TrimSpace(string(body)) != `{"Message":"Forbidden"}` {
		t.Fatalf("unsigned response = %d %s", status, body)
	}

	auth := "AWS4-HMAC-SHA256 Credential=test/20261204/us-east-1/lambda/aws4_request, SignedHeaders=host, Signature=unused"
	for _, host := range []string{domain.Host, ""} {
		path := "/echo/a%2Fb"
		requestPath := path
		if host == "" {
			requestPath = prefix + path
		}
		status, headers, body := send("POST", requestPath+"?item=one&item=two", host, auth, false)
		if status != 201 || !bytes.Equal(body, []byte{0, 1}) || headers.Get("X-Reply") != "yes" ||
			strings.Join(headers.Values("Set-Cookie"), ",") != "a=1; Path=/,b=2" ||
			headers.Get("Access-Control-Allow-Origin") != "https://example.com" || headers.Get("Access-Control-Expose-Headers") != "x-reply" {
			t.Fatalf("URL invocation = %d %v %q", status, headers, body)
		}
		select {
		case event := <-events:
			rc := event["requestContext"].(map[string]any)
			info := rc["http"].(map[string]any)
			headers := event["headers"].(map[string]any)
			if event["version"] != "2.0" || event["routeKey"] != "$default" || event["rawPath"] != path ||
				event["rawQueryString"] != "item=one&item=two" || event["body"] != "hello" || event["isBase64Encoded"] != false ||
				event["queryStringParameters"].(map[string]any)["item"] != "one,two" || headers["x-example"] != "one,two" ||
				strings.Join([]string{event["cookies"].([]any)[0].(string), event["cookies"].([]any)[1].(string)}, ",") != "one=1,two=2" ||
				event["executedVersion"] != aws.ToString(created.Version) ||
				rc["domainName"] != domain.Hostname() || rc["accountId"] != account || rc["apiId"] != id ||
				rc["timeEpoch"] != float64(clock.Now().UnixMilli()) ||
				info["method"] != "POST" || info["path"] != path || info["userAgent"] != "lambda-url-test" {
				t.Fatalf("function received %+v", event)
			}
		default:
			t.Fatal("function received no event")
		}
	}
	status, _, body = send("POST", "/fail", domain.Host, auth, false)
	if status != 502 || strings.TrimSpace(string(body)) != `{"Message":"Internal Server Error"}` {
		t.Fatalf("function error = %d %s", status, body)
	}
	<-events
	must[*sdk.DeleteFunctionOutput](t)(client.DeleteFunction(ctx, &sdk.DeleteFunctionInput{FunctionName: fn.FunctionName}))
	status, _, body = send("POST", prefix+"/echo", "", auth, false)
	if status != 403 || strings.TrimSpace(string(body)) != `{"Message":"Forbidden"}` {
		t.Fatalf("deleted function URL = %d %s", status, body)
	}
}
