package vertexai

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	pb "cloud.google.com/go/aiplatform/apiv1/aiplatformpb"
	"google.golang.org/protobuf/encoding/protojson"
)

func (s *Service) embeddingResponse(ctx context.Context, model, action string, req object) (object, *apiError) {
	var texts []string
	rawDimensions := req["outputDimensionality"]
	if action == "predict" {
		if !strings.HasPrefix(model, "text-embedding-") && !strings.HasPrefix(model, "textembedding-gecko") && !strings.HasPrefix(model, "gemini-embedding-") {
			return nil, invalid("This model does not support predict.")
		}
		rawDimensions = obj(req["parameters"])["outputDimensionality"]
		for _, instance := range list(req["instances"]) {
			content, ok := obj(instance)["content"].(string)
			if !ok {
				return nil, invalid("Each instance must include a content string.")
			}
			texts = append(texts, content)
		}
	} else {
		for _, key := range sortedKeys(req) {
			switch key {
			case "model", "content", "outputDimensionality", "taskType", "title", "embedContentConfig":
			default:
				return nil, invalid(fmt.Sprintf("Invalid JSON payload received. Unknown name %q: Cannot find field.", key))
			}
		}
		if raw := req["embedContentConfig"]; raw != nil {
			config := obj(raw)
			if config == nil {
				return nil, invalid("embedContentConfig must be an object.")
			}
			for _, key := range sortedKeys(config) {
				switch key {
				case "taskType", "title", "outputDimensionality", "autoTruncate", "documentOcr", "audioTrackExtraction":
				default:
					return nil, invalid(fmt.Sprintf("Invalid JSON payload received. Unknown name %q: Cannot find field.", key))
				}
			}
			if config["outputDimensionality"] != nil {
				rawDimensions = config["outputDimensionality"]
			}
		}
		var content pb.Content
		data, _ := json.Marshal(req["content"])
		if err := protojson.Unmarshal(data, &content); err != nil {
			return nil, invalid("Invalid content field. " + err.Error())
		}
		if len(content.GetParts()) == 0 {
			return nil, invalid("The content field is required.")
		}
		var text strings.Builder
		for _, part := range content.GetParts() {
			if _, ok := part.GetData().(*pb.Part_Text); !ok {
				return nil, invalid("Embedding content parts must contain text.")
			}
			text.WriteString(part.GetText())
		}
		texts = append(texts, text.String())
	}
	if len(texts) == 0 {
		return nil, invalid("At least one instance is required.")
	}
	dimension := 0
	if rawDimensions != nil {
		n, ok := rawDimensions.(float64)
		if !ok || n < 1 || n > 3072 || n != float64(int(n)) {
			return nil, invalid("outputDimensionality must be an integer between 1 and 3072.")
		}
		dimension = int(n)
	}
	vectors, err := s.embed(ctx, model, texts, dimension)
	if err != nil {
		return nil, err
	}
	if action == "embedContent" {
		tokens := tokenCount(texts[0])
		return object{"embedding": object{"values": vectors[0]}, "truncated": false,
			"usageMetadata": object{"promptTokenCount": tokens, "totalTokenCount": tokens}}, nil
	}
	predictions := make([]object, len(vectors))
	for i, values := range vectors {
		predictions[i] = object{"embeddings": object{"values": values, "statistics": object{"truncated": false, "token_count": tokenCount(texts[i])}}}
	}
	return object{"predictions": predictions}, nil
}

func (s *Service) embed(ctx context.Context, model string, texts []string, dimension int) ([][]float64, *apiError) {
	if s.config.Backend == "stub" {
		if dimension == 0 {
			dimension = 768
			if strings.HasPrefix(model, "gemini-embedding-") {
				dimension = 3072
			}
		}
		vectors := make([][]float64, len(texts))
		for i, text := range texts {
			vectors[i] = stubEmbedding(text, dimension)
		}
		return vectors, nil
	}
	path := "/v1/embeddings"
	if s.config.Backend == "ollama" {
		path = "/api/embed"
	}
	body := object{"model": s.upstreamModel(model, true), "input": texts}
	if dimension > 0 {
		body["dimensions"] = dimension
	}
	res, err := s.upstream(ctx, "embed", path, body)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	var response struct {
		Embeddings [][]float64
		Data       []struct {
			Index     int
			Embedding []float64
		}
	}
	if err := json.NewDecoder(res.Body).Decode(&response); err != nil {
		return nil, s.upstreamError(503, "embed", err.Error())
	}
	vectors := response.Embeddings
	if s.config.Backend == "openai" {
		slices.SortFunc(response.Data, func(a, b struct {
			Index     int
			Embedding []float64
		}) int {
			return a.Index - b.Index
		})
		for _, entry := range response.Data {
			vectors = append(vectors, entry.Embedding)
		}
	}
	if len(vectors) != len(texts) {
		return nil, s.upstreamError(503, "embed", "unexpected number of embeddings")
	}
	for _, vector := range vectors {
		if len(vector) == 0 || (dimension > 0 && len(vector) != dimension) {
			return nil, s.upstreamError(503, "embed", "unexpected embedding dimension")
		}
	}
	return vectors, nil
}
