package vertexai

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"unicode/utf8"
)

type object = map[string]any

func obj(v any) object     { value, _ := v.(map[string]any); return value }
func str(v any) string     { value, _ := v.(string); return value }
func list(v any) []any     { value, _ := v.([]any); return value }
func number(v any) float64 { value, _ := v.(float64); return value }

// tokenPieces uses up to four Unicode characters per token, including whitespace.
func tokenPieces(text string) []string {
	runes := []rune(text)
	pieces := make([]string, 0, (len(runes)+3)/4)
	for len(runes) > 0 {
		n := min(4, len(runes))
		pieces = append(pieces, string(runes[:n]))
		runes = runes[n:]
	}
	return pieces
}

func tokenCount(text string) int { return (utf8.RuneCountInString(text) + 3) / 4 }

func contentText(content object) string {
	var result strings.Builder
	for _, value := range list(content["parts"]) {
		part := obj(value)
		result.WriteString(str(part["text"]))
		for _, key := range []string{"functionCall", "functionResponse"} {
			if v := part[key]; v != nil {
				data, _ := json.Marshal(v)
				result.Write(data)
			}
		}
	}
	return result.String()
}

func promptCounts(req object) (tokens, characters int) {
	contents := append([]any{req["systemInstruction"]}, list(req["contents"])...)
	for _, value := range contents {
		text := contentText(obj(value))
		tokens += tokenCount(text)
		characters += utf8.RuneCountInString(text)
	}
	return
}

func computeTokens(req object) object {
	infos := make([]object, 0)
	for _, value := range list(req["contents"]) {
		content := obj(value)
		tokens := make([]string, 0)
		ids := make([]string, 0)
		for _, piece := range tokenPieces(contentText(content)) {
			hash := sha256.Sum256([]byte(piece))
			tokens = append(tokens, base64.StdEncoding.EncodeToString([]byte(piece)))
			ids = append(ids, jsonInt(binary.BigEndian.Uint32(hash[:])))
		}
		infos = append(infos, object{"role": role(content), "tokens": tokens, "tokenIds": ids})
	}
	return object{"tokensInfo": infos}
}

func stubEmbedding(text string, dimension int) []float64 {
	vector := make([]float64, dimension)
	state := sha256.Sum256([]byte(text))
	var norm float64
	for i := range vector {
		if i > 0 && i%8 == 0 {
			state = sha256.Sum256(state[:])
		}
		vector[i] = (float64(binary.BigEndian.Uint32(state[i%8*4:]))+.5)/4294967296*2 - 1
		norm += vector[i] * vector[i]
	}
	for i := range vector {
		vector[i] /= math.Sqrt(norm)
	}
	return vector
}

func stubGenerate(req object) (completion, error) {
	var result completion
	if functionMode(req) == "ANY" {
		for _, fn := range functions(req) {
			if allowedFunction(req, str(fn["name"])) {
				args := object{}
				if schema := schemaFor(fn, "parameters", "parametersJsonSchema"); schema != nil {
					value, err := schemaExample(schema)
					if err != nil {
						return result, fmt.Errorf("function %s: %w", str(fn["name"]), err)
					}
					args = obj(value)
					if args == nil {
						return result, fmt.Errorf("function %s arguments must be an object", str(fn["name"]))
					}
				}
				result.calls = []toolCall{{Function: functionCall{Name: str(fn["name"]), Arguments: args}}}
				break
			}
		}
	}
	if len(result.calls) == 0 {
		cfg := obj(req["generationConfig"])
		schema := schemaFor(cfg, "responseSchema", "responseJsonSchema")
		switch {
		case schema != nil:
			value, err := schemaExample(schema)
			if err != nil {
				return result, err
			}
			data, _ := json.Marshal(value)
			result.text = string(data)
		case str(cfg["responseMimeType"]) == "application/json":
			result.text = "{}"
		default:
			contents := list(req["contents"])
			for i := len(contents) - 1; i >= 0; i-- {
				if c := obj(contents[i]); role(c) == "user" {
					runes := []rune(contentText(c))
					result.text = "stub response to: " + string(runes[:min(len(runes), 200)])
					break
				}
			}
		}
	}
	result.finish = "stop"
	result.prompt, _ = promptCounts(req)
	result.output = tokenCount(result.text)
	for _, call := range result.calls {
		data, _ := json.Marshal(call.Function.Arguments)
		result.output += tokenCount(call.Function.Name + string(data))
	}
	return result, nil
}
