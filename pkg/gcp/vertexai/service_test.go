package vertexai

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"

	aiplatform "cloud.google.com/go/aiplatform/apiv1"
	pb "cloud.google.com/go/aiplatform/apiv1/aiplatformpb"
	vertexbeta "cloud.google.com/go/aiplatform/apiv1beta1"
	beta "cloud.google.com/go/aiplatform/apiv1beta1/aiplatformpb"
	vertexrest "google.golang.org/api/aiplatform/v1"
	"google.golang.org/api/option"
	"google.golang.org/genai"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/types/known/structpb"
)

const model = "gemini-2.5-flash"
const modelResource = "projects/test-project/locations/us-central1/publishers/google/models/" + model
const embeddingResource = "projects/test-project/locations/us-central1/publishers/google/models/text-embedding-005"
const textRequest = `{"contents":[{"role":"user","parts":[{"text":"hello world"}]}]}`

func testServer(t *testing.T, config gcplocal.VertexAIConfig) *httptest.Server {
	t.Helper()
	server := httptest.NewUnstartedServer(New(config, func() time.Time { return time.Unix(1000, 0) }).Handler())
	server.Config.Protocols = new(http.Protocols)
	server.Config.Protocols.SetHTTP1(true)
	server.Config.Protocols.SetUnencryptedHTTP2(true)
	server.Start()
	t.Cleanup(server.Close)
	return server
}

func post(t *testing.T, server *httptest.Server, path, body string, code int) string {
	t.Helper()
	res, err := server.Client().Post(server.URL+path, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	data, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != code {
		t.Fatalf("status %d, want %d: %s", res.StatusCode, code, data)
	}
	return string(data)
}

func TestGenAIClient(t *testing.T) {
	server := testServer(t, gcplocal.VertexAIConfig{})
	ctx := context.Background()
	for _, version := range []string{"v1", "v1beta1"} {
		t.Run(version, func(t *testing.T) {
			client, err := genai.NewClient(ctx, &genai.ClientConfig{
				Backend: genai.BackendVertexAI, Project: "test-project", Location: "us-central1", HTTPClient: server.Client(),
				HTTPOptions: genai.HTTPOptions{BaseURL: server.URL, APIVersion: version},
			})
			if err != nil {
				t.Fatal(err)
			}
			content := genai.Text("hello world")
			generated, err := client.Models.GenerateContent(ctx, model, content, nil)
			if err != nil {
				t.Fatal(err)
			}
			if generated.Text() != "stub response to: hello world" || generated.UsageMetadata.PromptTokenCount != 3 || generated.ModelVersion != model || generated.ResponseID == "" {
				t.Fatalf("unexpected response: %+v", generated)
			}
			var text strings.Builder
			for chunk, err := range client.Models.GenerateContentStream(ctx, model, content, nil) {
				if err != nil {
					t.Fatal(err)
				}
				text.WriteString(chunk.Text())
			}
			if text.String() != generated.Text() {
				t.Fatalf("stream: %s", text.String())
			}
			count, err := client.Models.CountTokens(ctx, model, content, nil)
			if err != nil {
				t.Fatal(err)
			}
			if count.TotalTokens != 3 {
				t.Fatalf("count: %+v", count)
			}
			for _, name := range []string{"text-embedding-005", "gemini-embedding-001"} {
				embedded, err := client.Models.EmbedContent(ctx, name, content, &genai.EmbedContentConfig{OutputDimensionality: genai.Ptr(int32(12))})
				if err != nil {
					t.Fatalf("embed %s: %v", name, err)
				}
				if len(embedded.Embeddings) != 1 || len(embedded.Embeddings[0].Values) != 12 {
					t.Fatalf("embed %s: %+v", name, embedded)
				}
			}
		})
	}
}

func TestPredictionClient(t *testing.T) {
	server := testServer(t, gcplocal.VertexAIConfig{})
	ctx := context.Background()
	client, err := vertexbeta.NewPredictionRESTClient(ctx, option.WithEndpoint(server.URL), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	params, err := structpb.NewValue(object{"outputDimensionality": 7})
	if err != nil {
		t.Fatal(err)
	}
	instance, err := structpb.NewValue(object{"content": "hello"})
	if err != nil {
		t.Fatal(err)
	}
	predicted, err := client.Predict(ctx, &beta.PredictRequest{
		Endpoint:  embeddingResource,
		Instances: []*structpb.Value{instance}, Parameters: params,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(predicted.Predictions) != 1 || len(predicted.Predictions[0].GetStructValue().Fields["embeddings"].GetStructValue().Fields["values"].GetListValue().Values) != 7 {
		t.Fatalf("unexpected predict response: %v", predicted)
	}
	restClient, err := vertexrest.NewService(ctx, option.WithEndpoint(server.URL+"/"), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	restPrediction, err := restClient.Projects.Locations.Publishers.Models.Predict(embeddingResource, &vertexrest.GoogleCloudAiplatformV1PredictRequest{
		Instances:  []any{object{"content": "hello"}},
		Parameters: object{"outputDimensionality": 7},
	}).Context(ctx).Do()
	if err != nil {
		t.Fatal(err)
	}
	if len(restPrediction.Predictions) != 1 || len(list(obj(obj(restPrediction.Predictions[0])["embeddings"])["values"])) != 7 {
		t.Fatalf("unexpected v1 REST predict response: %v", restPrediction)
	}
	req := &pb.GenerateContentRequest{Model: modelResource, Contents: []*pb.Content{{Role: "user", Parts: []*pb.Part{{Data: &pb.Part_Text{Text: "hello"}}}}}}
	generated, err := client.GenerateContent(ctx, &beta.GenerateContentRequest{Model: modelResource, Contents: []*beta.Content{{Role: "user", Parts: []*beta.Part{{Data: &beta.Part_Text{Text: "hello"}}}}}})
	if err != nil {
		t.Fatal(err)
	}
	if generated.GetCandidates()[0].GetContent().GetParts()[0].GetText() != "stub response to: hello" {
		t.Fatalf("unexpected response: %v", generated)
	}

	conn, err := grpc.NewClient(strings.TrimPrefix(server.URL, "http://"), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	grpcClient, err := aiplatform.NewPredictionClient(ctx, option.WithGRPCConn(conn))
	if err != nil {
		t.Fatal(err)
	}
	defer grpcClient.Close()
	stream, err := grpcClient.StreamGenerateContent(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	chunk, err := stream.Recv()
	if err != nil {
		t.Fatal(err)
	}
	if chunk.GetCandidates()[0].GetFinishReason() != pb.Candidate_STOP {
		t.Fatalf("unexpected chunk: %v", chunk)
	}
	if _, err := stream.Recv(); err != io.EOF {
		t.Fatalf("stream termination: %v", err)
	}
	tokens, err := pb.NewLlmUtilityServiceClient(conn).ComputeTokens(ctx, &pb.ComputeTokensRequest{Model: modelResource, Contents: req.Contents})
	if err != nil {
		t.Fatal(err)
	}
	if len(tokens.GetTokensInfo()[0].GetTokens()) != 2 {
		t.Fatalf("unexpected tokens: %v", tokens)
	}
}

func TestStub(t *testing.T) {
	var req object
	if err := json.Unmarshal([]byte(`{
		"contents":[{"role":"user","parts":[{"text":"hi"}]}],
		"generationConfig":{"responseSchema":{"type":"OBJECT","required":["items","flag"],"properties":{
			"items":{"type":"ARRAY","minItems":"1","items":{"type":"OBJECT","required":["kind","amount"],"properties":{
				"kind":{"type":"STRING","enum":["first","second"]},"amount":{"type":"INTEGER","minimum":4}
			}}},"flag":{"type":"BOOLEAN"}
		}}},
		"tools":[{"functionDeclarations":[{"name":"skip"},{"name":"select","parameters":{
			"type":"OBJECT","required":["key"],"properties":{"key":{"type":"STRING","enum":["value"]}}
		}},{"name":"later"}]}]
	}`), &req); err != nil {
		t.Fatal(err)
	}
	generated, err := stubGenerate(req)
	if err != nil {
		t.Fatal(err)
	}
	if got := generated.text; got != `{"flag":false,"items":[{"amount":4,"kind":"first"}]}` {
		t.Fatalf("schema response: %s", got)
	}
	req["toolConfig"] = object{"functionCallingConfig": object{"mode": "ANY", "allowedFunctionNames": []any{"later", "select"}}}
	got, err := stubGenerate(req)
	if err != nil {
		t.Fatal(err)
	}
	want := []toolCall{{Function: functionCall{Name: "select", Arguments: object{"key": "value"}}}}
	if !reflect.DeepEqual(got.calls, want) || got.text != "" {
		t.Fatalf("function selection: %+v", got)
	}
	for _, dimension := range []int{1, 19, 768, 3072} {
		vector := stubEmbedding("a", dimension)
		if len(vector) != dimension || !reflect.DeepEqual(vector, stubEmbedding("a", dimension)) || reflect.DeepEqual(vector, stubEmbedding("different", dimension)) && dimension > 1 {
			t.Fatalf("embedding dimension %d", dimension)
		}
		var sum float64
		for _, v := range vector {
			sum += v * v
		}
		if math.Abs(sum-1) > 1e-12 {
			t.Fatalf("embedding norm squared: %f", sum)
		}
	}
	if tokenCount("") != 0 || tokenCount("é🙂é🙂x") != 2 {
		t.Fatal("count is not based on Unicode characters")
	}
}

func TestRequestValidationAndREST(t *testing.T) {
	server := testServer(t, gcplocal.VertexAIConfig{Models: map[string]string{model: "mapped"}})
	for _, test := range []struct{ body, message string }{
		{`{}`, "must include at least one contents field"},
		{`{"contents":[{"role":"model","parts":[{"text":"hi"}]}]}`, "alternate between user and model"},
		{`{"contents":[{"role":"user","parts":[{"text":"hi"}]},{"role":"user","parts":[{"text":"again"}]}]}`, "alternate between user and model"},
		{`{"contents":[{"role":"tool","parts":[{"text":"hi"}]}]}`, "valid role"},
		{`{"contents":[{"parts":[]}]}`, "empty contents.parts"},
		{`{"contents":[{"parts":[{"typo":"hi"}]}]}`, "Cannot find field"},
	} {
		got := post(t, server, "/v1/"+modelResource+":generateContent", test.body, 400)
		if !strings.Contains(got, test.message) || !strings.Contains(got, "INVALID_ARGUMENT") {
			t.Fatalf("error response: %s", got)
		}
	}
	post(t, server, "/v1/"+modelResource+":generateContent", `{
		"contents":[
			{"role":"user","parts":[{"text":"initial"},{"inlineData":{"mimeType":"image/png","data":"AA=="}},{"fileData":{"mimeType":"image/png","fileUri":"gs://bucket/image.png"}}]},
			{"role":"model","parts":[{"functionCall":{"name":"get","args":{}}}]},
			{"role":"user","parts":[{"functionResponse":{"name":"get","response":{"result":"ok"}}}]}
		],
		"safetySettings":[{"category":"HARM_CATEGORY_HARASSMENT","threshold":"BLOCK_ONLY_HIGH"}]
	}`, 200)
	// A Vertex AI API outside inference says it isn't emulated, rather than "not found".
	if got := post(t, server, "/v1/projects/p/locations/us-central1/datasets", `{}`, 501); !strings.Contains(got, "UNIMPLEMENTED") || !strings.Contains(got, "/datasets") {
		t.Fatalf("dataset create: %s", got)
	}
	got := post(t, server, "/v1/"+modelResource+":computeTokens", textRequest, 200)
	if !strings.Contains(got, base64.StdEncoding.EncodeToString([]byte("hell"))) {
		t.Fatalf("compute: %s", got)
	}
	got = post(t, server, "/v1/"+modelResource+":embedContent", `{"content":{"parts":[{"text":"sample"}]},"outputDimensionality":2}`, 200)
	if !strings.Contains(got, "values") {
		t.Fatalf("embed: %s", got)
	}
	got = post(t, server, "/v1/"+modelResource+":streamGenerateContent", textRequest, 200)
	var chunks []object
	if err := json.Unmarshal([]byte(got), &chunks); err != nil || len(chunks) != 1 {
		t.Fatalf("array stream: %s (%v)", got, err)
	}
	for _, path := range []string{"/v1/" + modelResource, "/v1beta1/publishers/google/models"} {
		res, err := server.Client().Get(server.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(res.Body)
		res.Body.Close()
		if err != nil || res.StatusCode != 200 || !strings.Contains(string(data), model) {
			t.Fatalf("model response: %s (%v)", data, err)
		}
	}
}
