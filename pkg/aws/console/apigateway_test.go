package console_test

import "testing"

// The console lists REST APIs, their resources and stages, and API keys by
// the catalog's member names: lists are "item", and an item's id is "id".
func TestCallAPIGateway(t *testing.T) {
	_, h, _ := open(t)
	code, out := call(t, h, "", "apigateway", "CreateRestApi", `{"name":"shop"}`)
	if code != 200 || out["id"] == nil {
		t.Fatalf("create: %d %v", code, out)
	}
	id := out["id"].(string)
	code, out = call(t, h, "", "apigateway", "GetRestApis", `{}`)
	items, _ := out["item"].([]any)
	if code != 200 || len(items) != 1 || items[0].(map[string]any)["id"] != id {
		t.Fatalf("list: %d %v", code, out)
	}
	if _, out = call(t, h, "", "apigateway", "GetResources", `{"restApiId":"`+id+`"}`); len(out["item"].([]any)) != 1 {
		t.Errorf("resources: %v", out)
	}
	if _, out = call(t, h, "", "apigateway", "GetStages", `{"restApiId":"`+id+`"}`); len(out["item"].([]any)) != 0 {
		t.Errorf("stages: %v", out)
	}
	if code, out = call(t, h, "", "apigateway", "CreateApiKey", `{"name":"k","enabled":true}`); code != 200 {
		t.Fatalf("create key: %d %v", code, out)
	}
	if _, out = call(t, h, "", "apigateway", "GetApiKeys", `{}`); len(out["item"].([]any)) != 1 {
		t.Errorf("keys: %v", out)
	}
	if code, _ = call(t, h, "", "apigateway", "DeleteRestApi", `{"restApiId":"`+id+`"}`); code != 200 {
		t.Errorf("delete: %d", code)
	}
	if code, _ = call(t, h, "", "apigateway", "GetRestApi", `{"restApiId":"`+id+`"}`); code != 404 {
		t.Errorf("get after delete: %d", code)
	}
}

func TestCallAPIGatewayHTTP(t *testing.T) {
	_, h, _ := open(t)
	code, out := call(t, h, "", "apigatewayv2", "CreateApi", `{"name":"http","protocolType":"HTTP"}`)
	if code != 200 || out["apiId"] == nil {
		t.Fatalf("create: %d %v", code, out)
	}
	id := out["apiId"].(string)
	code, out = call(t, h, "", "apigatewayv2", "GetApis", `{}`)
	if items, _ := out["items"].([]any); code != 200 || len(items) != 1 || items[0].(map[string]any)["apiId"] != id {
		t.Fatalf("list: %d %v", code, out)
	}
	for _, op := range []string{"GetRoutes", "GetStages"} {
		code, out = call(t, h, "", "apigatewayv2", op, `{"apiId":"`+id+`"}`)
		if items, ok := out["items"].([]any); code != 200 || !ok || len(items) != 0 {
			t.Errorf("%s: %d %v", op, code, out)
		}
	}
}
