package vertexai

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

func TestBackendMapping(t *testing.T) {
	for _, backend := range []string{"ollama", "openai"} {
		t.Run(backend, func(t *testing.T) {
			t.Setenv("VERTEX_TEST_KEY", "test-key")
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body object
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
					http.Error(w, "invalid request", 400)
					return
				}
				if body["model"] != "local-model" {
					t.Errorf("model mapping: %v", body)
				}
				if backend == "openai" && r.Header.Get("Authorization") != "Bearer test-key" {
					t.Error("missing bearer token")
				}
				switch r.URL.Path {
				case "/api/embed", "/v1/embeddings":
					if body["dimensions"] != float64(2) || len(list(body["input"])) != 1 {
						t.Errorf("embedding request: %v", body)
					}
					if backend == "ollama" {
						fmt.Fprint(w, `{"embeddings":[[0.6,0.8]]}`)
					} else {
						fmt.Fprint(w, `{"data":[{"index":0,"embedding":[0.6,0.8]}]}`)
					}
				case "/api/chat", "/v1/chat/completions":
					messages := list(body["messages"])
					if len(messages) != 2 || obj(messages[0])["role"] != "system" || obj(messages[1])["content"] != "hello" {
						t.Errorf("messages: %v", messages)
					}
					tools := list(body["tools"])
					if len(tools) != 1 {
						t.Errorf("tools: %v", tools)
						http.Error(w, "missing tools", 400)
						return
					}
					fn := obj(obj(tools[0])["function"])
					if fn["name"] != "chosen" || obj(fn["parameters"])["type"] != "object" {
						t.Errorf("function: %v", fn)
					}
					if backend == "ollama" {
						if obj(body["format"])["type"] != "object" {
							t.Errorf("format: %v", body["format"])
						}
						if body["stream"] == true {
							fmt.Fprintln(w, `{"message":{"content":"part "},"done":false}`)
							fmt.Fprintln(w, `{"message":{"content":"two"},"done":false}`)
						}
						fmt.Fprintln(w, `{"message":{"tool_calls":[{"function":{"name":"chosen","arguments":{"n":1}}}]},"done":true,"done_reason":"stop","prompt_eval_count":9,"eval_count":4}`)
					} else {
						if body["tool_choice"] != "required" || obj(body["response_format"])["type"] != "json_schema" {
							t.Errorf("options: %v", body)
						}
						if body["stream"] == true {
							w.Header().Set("Content-Type", "text/event-stream")
							for _, chunk := range []string{
								`{"choices":[{"delta":{"content":"part "}}]}`,
								`{"choices":[{"delta":{"content":"two","tool_calls":[{"index":0,"id":"call_A","function":{"name":"chosen","arguments":"{\"n\":"}}]}}]}`,
								`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"1}"}}]},"finish_reason":"tool_calls"}]}`,
								`{"choices":[],"usage":{"prompt_tokens":9,"completion_tokens":4,"total_tokens":13}}`,
								"[DONE]",
							} {
								fmt.Fprintf(w, "data: %s\n\n", chunk)
							}
						} else {
							fmt.Fprint(w, `{"choices":[{"message":{"tool_calls":[{"id":"call_A","function":{"name":"chosen","arguments":"{\"n\":1}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":9,"completion_tokens":4,"total_tokens":13}}`)
						}
					}
				default:
					t.Errorf("unexpected path: %s", r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer upstream.Close()
			config := gcplocal.VertexAIConfig{Backend: backend, Models: map[string]string{model: "local-model", "text-embedding-005": "local-model"},
				OllamaURL: upstream.URL, OpenAIURL: upstream.URL + "/v1", APIKeyEnv: "VERTEX_TEST_KEY"}
			server := testServer(t, config)
			body := `{
				"contents":[{"role":"user","parts":[{"text":"hello"}]}],
				"systemInstruction":{"parts":[{"text":"system"}]},
				"tools":[{"functionDeclarations":[{"name":"omitted"},{"name":"chosen","parameters":{"type":"OBJECT","properties":{"n":{"type":"INTEGER"}}}}]}],
				"toolConfig":{"functionCallingConfig":{"mode":"ANY","allowedFunctionNames":["chosen"]}},
				"generationConfig":{"responseMimeType":"application/json","responseSchema":{"type":"OBJECT"}}
			}`
			prefix := "/v1/" + modelResource
			for _, action := range []string{":generateContent", ":streamGenerateContent?alt=sse", ":streamGenerateContent"} {
				got := post(t, server, prefix+action, body, 200)
				for _, want := range []string{`"args":{"n":1}`, `"name":"chosen"`, `"totalTokenCount":13`, `"finishReason":"STOP"`} {
					if !strings.Contains(got, want) {
						t.Fatalf("%s lacks %s: %s", action, want, got)
					}
				}
				if strings.Contains(action, "stream") && (!strings.Contains(got, `"text":"part "`) || !strings.Contains(got, `"text":"two"`)) {
					t.Fatalf("stream text: %s", got)
				}
			}
			path := "/v1/" + strings.ReplaceAll(modelResource, model, "text-embedding-005") + ":predict"
			if got := post(t, server, path, `{"instances":[{"content":"hello"}],"parameters":{"outputDimensionality":2}}`, 200); !strings.Contains(got, `"values":[0.6,0.8]`) {
				t.Fatalf("embedding: %s", got)
			}
		})
	}
}

func TestBackendErrors(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "model unavailable", http.StatusBadGateway)
	}))
	defer upstream.Close()
	server := testServer(t, gcplocal.VertexAIConfig{Backend: "ollama", OllamaURL: upstream.URL})
	got := post(t, server, "/v1/"+modelResource+":streamGenerateContent?alt=sse", textRequest, 503)
	if !strings.Contains(got, "ollama backend chat") || !strings.Contains(got, "model unavailable") {
		t.Fatalf("error: %s", got)
	}
}

func TestOpenAIChatEndpoint(t *testing.T) {
	server := testServer(t, gcplocal.VertexAIConfig{})
	body := `{"model":"google/gemini-2.5-flash","messages":[{"role":"user","content":"hello"}],
		"tools":[{"type":"function","function":{"name":"example","parameters":{"type":"object"}}}],
		"tool_choice":{"type":"function","function":{"name":"example"}}}`
	path := "/v1/projects/test-project/locations/us-central1/endpoints/openapi/chat/completions"
	got := post(t, server, path, body, 200)
	if !strings.Contains(got, `"finish_reason":"tool_calls"`) || !strings.Contains(got, `"name":"example"`) {
		t.Fatalf("chat: %s", got)
	}
	res, err := server.Client().Post(server.URL+path, "application/json", strings.NewReader(`{"stream":true,`+body[1:]))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	data, err := io.ReadAll(res.Body)
	if err != nil || res.StatusCode != 200 || res.Header.Get("Content-Type") != "text/event-stream" || !strings.Contains(string(data), "data: [DONE]") {
		t.Fatalf("chat stream: %d %s (%v)", res.StatusCode, data, err)
	}
}

func TestFunctionResultsMapToBackendMessages(t *testing.T) {
	raw := []byte(`{"contents":[
		{"role":"user","parts":[{"text":"hello"}]},
		{"role":"model","parts":[{"functionCall":{"name":"get","id":"call_a","args":{"x":2}}}]},
		{"role":"user","parts":[{"functionResponse":{"name":"get","id":"call_a","response":{"value":3}}}]}
	]}`)
	req, failure := decodeRequest("v1beta1", "generateContent", raw)
	if failure != nil {
		t.Fatal(failure)
	}
	for _, ollama := range []bool{false, true} {
		messages, err := translateMessages(req, ollama)
		if err != nil {
			t.Fatal(err)
		}
		if len(messages) != 3 || messages[1]["role"] != "assistant" || messages[2]["role"] != "tool" || messages[2]["content"] != `{"value":3}` {
			t.Fatalf("unexpected messages: %v", messages)
		}
		call := messages[1]["tool_calls"].([]object)[0]
		args := obj(call["function"])["arguments"]
		if ollama {
			if messages[2]["tool_name"] != "get" || obj(args)["x"] != float64(2) {
				t.Fatalf("unexpected Ollama messages: %v", messages)
			}
		} else if call["id"] != "call_a" || messages[2]["tool_call_id"] != "call_a" || args != `{"x":2}` {
			t.Fatalf("unexpected OpenAI messages: %v", messages)
		}
	}
}
