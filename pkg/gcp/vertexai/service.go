// Package vertexai serves local Vertex AI inference endpoints.
package vertexai

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"time"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/rest"

	pb "cloud.google.com/go/aiplatform/apiv1/aiplatformpb"
	beta "cloud.google.com/go/aiplatform/apiv1beta1/aiplatformpb"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

type Service struct {
	config gcplocal.VertexAIConfig
	now    func() time.Time
	client *http.Client
}

// New creates a stateless inference service.
func New(config gcplocal.VertexAIConfig, now func() time.Time) *Service {
	if now == nil {
		now = time.Now
	}
	if config.Backend == "" {
		config.Backend = "stub"
	}
	if config.OllamaURL == "" {
		config.OllamaURL = "http://localhost:11434"
	}
	if config.Models == nil {
		config.Models = map[string]string{
			"gemini-2.5-flash": "", "gemini-2.5-pro": "", "gemini-embedding-001": "",
			"text-embedding-004": "", "text-embedding-005": "", "textembedding-gecko": "",
		}
	} else {
		config.Models = maps.Clone(config.Models)
	}
	return &Service{config: config, now: now, client: &http.Client{
		Timeout:       5 * time.Minute,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

func (s *Service) Handler() http.Handler {
	server := grpc.NewServer()
	v1, vBeta := &grpcV1{service: s}, &grpcBeta{service: s}
	pb.RegisterPredictionServiceServer(server, v1)
	beta.RegisterPredictionServiceServer(server, vBeta)
	pb.RegisterLlmUtilityServiceServer(server, v1)
	beta.RegisterLlmUtilityServiceServer(server, vBeta)
	pb.RegisterModelGardenServiceServer(server, v1)
	beta.RegisterModelGardenServiceServer(server, vBeta)
	return rest.Mux(server, http.HandlerFunc(s.serveREST))
}

var modelPath = regexp.MustCompile(`^/(v1|v1beta1)/(?:projects/[^/]+/locations/[^/]+/)?publishers/google/models(?:/([^/:]+)(?::([^/]+))?)?$`)
var chatPath = regexp.MustCompile(`^/(?:v1|v1beta1)/projects/[^/]+/locations/[^/]+/endpoints/openapi/chat/completions$`)

func jsonInt[T ~int | ~uint32](n T) string { return strconv.FormatInt(int64(n), 10) }
func sortedKeys(m object) []string         { return slices.Sorted(maps.Keys(m)) }

type apiError struct {
	code    int
	message string
}

func (e *apiError) Error() string      { return e.message }
func invalid(message string) *apiError { return &apiError{400, message} }

func writeJSON(w http.ResponseWriter, code int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(value)
}

func errorBody(err *apiError) object {
	status := map[int]string{400: "INVALID_ARGUMENT", 404: "NOT_FOUND", 501: "UNIMPLEMENTED", 503: "UNAVAILABLE"}[err.code]
	return object{"error": object{"code": err.code, "status": status, "message": err.message}}
}

func (s *Service) serveREST(w http.ResponseWriter, r *http.Request) {
	if err := s.route(w, r); err != nil {
		writeJSON(w, err.code, errorBody(err))
	}
}

func (s *Service) route(w http.ResponseWriter, r *http.Request) *apiError {
	match := modelPath.FindStringSubmatch(r.URL.Path)
	chat := chatPath.MatchString(r.URL.Path)
	if match != nil && r.Method == http.MethodGet && match[3] == "" {
		if match[2] != "" {
			name, err := s.publisherModel(match[2])
			if err != nil {
				return err
			}
			writeJSON(w, 200, object{"name": name})
		} else {
			models := make([]object, 0, len(s.config.Models))
			for _, name := range slices.Sorted(maps.Keys(s.config.Models)) {
				models = append(models, object{"name": publisherName(name)})
			}
			writeJSON(w, 200, object{"publisherModels": models})
		}
		return nil
	}
	if match == nil && !chat {
		// Datasets, endpoints, training and the rest of Vertex AI: Terraform's
		// vertex_ai_custom_endpoint sends them here too.
		return &apiError{501, fmt.Sprintf("gcp-local's Vertex AI serves model inference only. It doesn't emulate %s %s.", r.Method, r.URL.Path)}
	}
	if r.Method != http.MethodPost || (!chat && match[3] == "") {
		return &apiError{404, "Requested entity was not found."}
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 32<<20))
	if err != nil {
		return invalid("Unable to read request body: " + err.Error())
	}
	if chat {
		return s.serveChat(w, r, raw)
	}
	model, action := match[2], match[3]
	req, failure := decodeRequest(match[1], action, raw)
	if failure != nil {
		return failure
	}
	if action == "streamGenerateContent" {
		return s.serveStream(w, r, match[1], model, req)
	}
	response, failure := s.unary(r.Context(), match[1], model, action, req)
	if failure != nil {
		return failure
	}
	writeJSON(w, 200, response)
	return nil
}

func publisherName(model string) string { return "publishers/google/models/" + model }

func (s *Service) publisherModel(model string) (string, *apiError) {
	name := publisherName(model)
	if _, exists := s.config.Models[model]; !exists {
		return "", &apiError{404, "Publisher Model " + name + " was not found."}
	}
	return name, nil
}

func requestProto(version, action string) proto.Message {
	switch action {
	case "generateContent", "streamGenerateContent":
		if version == "v1beta1" {
			return &beta.GenerateContentRequest{}
		}
		return &pb.GenerateContentRequest{}
	case "countTokens":
		if version == "v1beta1" {
			return &beta.CountTokensRequest{}
		}
		return &pb.CountTokensRequest{}
	case "computeTokens":
		if version == "v1beta1" {
			return &beta.ComputeTokensRequest{}
		}
		return &pb.ComputeTokensRequest{}
	case "predict":
		if version == "v1beta1" {
			return &beta.PredictRequest{}
		}
		return &pb.PredictRequest{}
	}
	return nil
}

var unknownField = regexp.MustCompile(`unknown field "([^"]+)"`)

func decodeRequest(version, action string, raw []byte) (object, *apiError) {
	if message := requestProto(version, action); message != nil {
		if err := protojson.Unmarshal(raw, message); err != nil {
			if field := unknownField.FindStringSubmatch(err.Error()); field != nil {
				return nil, invalid(fmt.Sprintf("Invalid JSON payload received. Unknown name %q: Cannot find field.", field[1]))
			}
			return nil, invalid("Invalid JSON payload received. " + err.Error())
		}
		raw, _ = protojson.Marshal(message)
	} else if action != "embedContent" {
		return nil, &apiError{404, "Requested entity was not found."}
	}
	var req object
	if err := json.Unmarshal(raw, &req); err != nil || req == nil {
		return nil, invalid("Invalid JSON payload received.")
	}
	return req, nil
}

func role(content object) string {
	if value := str(content["role"]); value != "" {
		return value
	}
	return "user"
}

func validateContents(req object, conversation bool) *apiError {
	contents := list(req["contents"])
	if len(contents) == 0 {
		return invalid("Unable to submit request because it must include at least one contents field.")
	}
	previousRole := "model" // A conversation starts with a user turn.
	for _, value := range contents {
		content := obj(value)
		currentRole := role(content)
		if currentRole != "user" && currentRole != "model" {
			return invalid("Please use a valid role: user, model.")
		}
		if conversation && previousRole == currentRole {
			return invalid("Please ensure that multiturn requests alternate between user and model.")
		}
		previousRole = currentRole
		parts := list(content["parts"])
		if len(parts) == 0 {
			return invalid("Unable to submit request because it has an empty contents.parts field.")
		}
		for _, value := range parts {
			part := obj(value)
			if part["text"] == nil && part["inlineData"] == nil && part["fileData"] == nil && part["functionCall"] == nil && part["functionResponse"] == nil {
				return invalid("Unable to submit request because it has an empty contents.parts field.")
			}
		}
	}
	return nil
}

func (s *Service) unary(ctx context.Context, version, model, action string, req object) (object, *apiError) {
	switch action {
	case "predict", "embedContent":
		return s.embeddingResponse(ctx, model, action, req)
	case "countTokens", "computeTokens":
		if err := validateContents(req, false); err != nil {
			return nil, err
		}
		if action == "computeTokens" {
			return computeTokens(req), nil
		}
		tokens, chars := promptCounts(req)
		return object{"totalTokens": tokens, "totalBillableCharacters": chars}, nil
	default:
		if err := validateContents(req, true); err != nil {
			return nil, err
		}
		meta := s.metadata(model, req)
		var result object
		err := s.generate(ctx, model, req, false, func(chunk completion) error {
			result = vertexResponse(version, meta, chunk)
			return nil
		})
		return result, err
	}
}

func (s *Service) metadata(model string, req object) object {
	now := s.now().UTC().Format(time.RFC3339Nano)
	data, _ := json.Marshal(req)
	hash := sha256.Sum256(append([]byte(model+now), data...))
	return object{"modelVersion": model, "createTime": now, "responseId": fmt.Sprintf("%x", hash[:12])}
}

func vertexResponse(version string, meta object, chunk completion) object {
	result := maps.Clone(meta)
	parts := make([]object, 0)
	if chunk.text != "" {
		parts = append(parts, object{"text": chunk.text})
	}
	for _, call := range chunk.calls {
		function := object{"name": call.Function.Name, "args": call.Function.Arguments}
		if version == "v1beta1" && call.ID != "" {
			function["id"] = call.ID
		}
		parts = append(parts, object{"functionCall": function})
	}
	candidate := object{"index": 0, "safetyRatings": []any{}}
	if len(parts) > 0 {
		candidate["content"] = object{"role": "model", "parts": parts}
	}
	if chunk.finish != "" {
		candidate["finishReason"] = vertexFinish(chunk.finish)
	}
	if len(parts) > 0 || chunk.finish != "" {
		result["candidates"] = []object{candidate}
	}
	if chunk.finish != "" || chunk.prompt != 0 || chunk.output != 0 {
		total := chunk.total
		if total == 0 {
			total = chunk.prompt + chunk.output
		}
		result["usageMetadata"] = object{"promptTokenCount": chunk.prompt, "candidatesTokenCount": chunk.output, "totalTokenCount": total}
	}
	return result
}

func vertexFinish(reason string) string {
	switch reason {
	case "stop", "tool_calls", "function_call":
		return "STOP"
	case "length":
		return "MAX_TOKENS"
	case "content_filter":
		return "SAFETY"
	default:
		return "OTHER"
	}
}

type streamWriter struct {
	w       http.ResponseWriter
	sse     bool
	started bool
}

func (s *streamWriter) emit(value object) error {
	if err := s.writing(); err != nil {
		return err
	}
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	if s.sse {
		_, err = fmt.Fprintf(s.w, "data: %s\n\n", data)
	} else {
		_, err = s.w.Write(data)
	}
	if err != nil {
		return err
	}
	return http.NewResponseController(s.w).Flush()
}

func (s *streamWriter) writing() error {
	if s.started {
		if !s.sse {
			_, err := io.WriteString(s.w, ",\n")
			return err
		}
		return nil
	}
	s.started = true
	if s.sse {
		s.w.Header().Set("Content-Type", "text/event-stream")
		return nil
	}
	s.w.Header().Set("Content-Type", "application/json")
	_, err := io.WriteString(s.w, "[\n")
	return err
}

func (s *Service) serveStream(w http.ResponseWriter, r *http.Request, version, model string, req object) *apiError {
	if err := validateContents(req, true); err != nil {
		return err
	}
	meta := s.metadata(model, req)
	stream := streamWriter{w: w, sse: r.URL.Query().Get("alt") == "sse"}
	err := s.generate(r.Context(), model, req, true, func(chunk completion) error {
		return stream.emit(vertexResponse(version, meta, chunk))
	})
	if !stream.started && err != nil {
		return err
	}
	if err != nil {
		_ = stream.emit(errorBody(err))
	}
	if !stream.sse {
		_, _ = io.WriteString(w, "\n]\n")
	}
	return nil
}
