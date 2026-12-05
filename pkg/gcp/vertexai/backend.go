package vertexai

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
)

type functionCall struct {
	Name      string
	Arguments object
}

type toolCall struct {
	ID       string
	Function functionCall
}

type completion struct {
	text, finish          string
	calls                 []toolCall
	prompt, output, total int
}

func functions(req object) []object {
	var result []object
	for _, tool := range list(req["tools"]) {
		for _, fn := range list(obj(tool)["functionDeclarations"]) {
			result = append(result, obj(fn))
		}
	}
	return result
}

func functionConfig(req object) object { return obj(obj(req["toolConfig"])["functionCallingConfig"]) }
func functionMode(req object) string   { return str(functionConfig(req)["mode"]) }

func allowedFunction(req object, name string) bool {
	names := list(functionConfig(req)["allowedFunctionNames"])
	return len(names) == 0 || slices.Contains(names, any(name))
}

func schemaFor(config object, first, second string) object {
	if schema := obj(config[first]); schema != nil {
		return schema
	}
	return obj(config[second])
}

// providerSchema converts Vertex's OpenAPI enum names and int64 JSON strings.
func providerSchema(schema object) object {
	result := object{}
	for key, value := range schema {
		switch key {
		case "type":
			if kind := str(value); kind != "" {
				value = strings.ToLower(kind)
			}
		case "minItems", "maxItems", "minLength", "maxLength", "minProperties", "maxProperties":
			if raw := str(value); raw != "" {
				var n json.Number
				if json.Unmarshal([]byte(raw), &n) == nil {
					value = n
				}
			}
		case "properties", "$defs":
			properties := object{}
			for name, prop := range obj(value) {
				properties[name] = providerSchema(obj(prop))
			}
			value = properties
		case "items", "additionalProperties", "not":
			if nested := obj(value); nested != nil {
				value = providerSchema(nested)
			}
		case "anyOf", "oneOf", "allOf", "prefixItems":
			var choices []object
			for _, choice := range list(value) {
				choices = append(choices, providerSchema(obj(choice)))
			}
			value = choices
		case "propertyOrdering":
			continue
		}
		result[key] = value
	}
	return result
}

func (s *Service) upstreamModel(model string, embedding bool) string {
	if mapped := s.config.Models[model]; mapped != "" {
		return mapped
	}
	if s.config.DefaultModel != "" {
		return s.config.DefaultModel
	}
	if s.config.Backend == "ollama" {
		if embedding {
			return "nomic-embed-text"
		}
		return "llama3.2"
	}
	return model
}

func (s *Service) upstreamError(code int, operation, message string) *apiError {
	return &apiError{code, fmt.Sprintf("%s backend %s: %s", s.config.Backend, operation, message)}
}

func (s *Service) upstream(ctx context.Context, operation, path string, body object) (*http.Response, *apiError) {
	base := s.config.OllamaURL
	if s.config.Backend == "openai" {
		base = strings.TrimSuffix(strings.TrimRight(s.config.OpenAIURL, "/"), "/v1")
	}
	data, err := json.Marshal(body)
	if err != nil {
		return nil, s.upstreamError(400, operation, err.Error())
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(base, "/")+path, bytes.NewReader(data))
	if err != nil {
		return nil, s.upstreamError(400, operation, err.Error())
	}
	req.Header.Set("Content-Type", "application/json")
	if s.config.Backend == "openai" && s.config.APIKeyEnv != "" {
		key := os.Getenv(s.config.APIKeyEnv)
		if key == "" {
			return nil, s.upstreamError(503, operation, "environment variable "+s.config.APIKeyEnv+" is empty")
		}
		req.Header.Set("Authorization", "Bearer "+key)
	}
	res, err := s.client.Do(req)
	if err != nil {
		return nil, s.upstreamError(503, operation, err.Error())
	}
	if res.StatusCode >= 200 && res.StatusCode < 300 {
		return res, nil
	}
	defer res.Body.Close()
	data, _ = io.ReadAll(io.LimitReader(res.Body, 4096))
	code := 503
	switch res.StatusCode {
	case 400, 404, 422:
		code = 400
	}
	return nil, s.upstreamError(code, operation, strings.TrimSpace(res.Status+" "+string(data)))
}

func (s *Service) backendRequest(model string, req object, stream bool) (object, error) {
	ollama := s.config.Backend == "ollama"
	messages, err := translateMessages(req, ollama)
	if err != nil {
		return nil, err
	}
	body := object{"model": s.upstreamModel(model, false), "messages": messages, "stream": stream}
	cfg := obj(req["generationConfig"])
	options := body
	if ollama {
		options = object{}
		body["options"] = options
	}
	maxTokens := "max_tokens"
	if ollama {
		maxTokens = "num_predict"
	}
	for source, dest := range map[string]string{"temperature": "temperature", "topP": "top_p", "maxOutputTokens": maxTokens, "seed": "seed", "stopSequences": "stop", "presencePenalty": "presence_penalty", "frequencyPenalty": "frequency_penalty"} {
		if v := cfg[source]; v != nil {
			options[dest] = v
		}
	}
	if ollama && cfg["topK"] != nil {
		options["top_k"] = cfg["topK"]
	}
	if schema := schemaFor(cfg, "responseSchema", "responseJsonSchema"); schema != nil {
		converted := providerSchema(schema)
		if ollama {
			body["format"] = converted
		} else {
			body["response_format"] = object{"type": "json_schema", "json_schema": object{"name": "response", "schema": converted}}
		}
	} else if str(cfg["responseMimeType"]) == "application/json" {
		if ollama {
			body["format"] = "json"
		} else {
			body["response_format"] = object{"type": "json_object"}
		}
	}
	mode := functionMode(req)
	tools := make([]object, 0)
	for _, declaration := range functions(req) {
		name := str(declaration["name"])
		if mode == "NONE" || !allowedFunction(req, name) {
			continue
		}
		fn := object{"name": name, "description": str(declaration["description"])}
		if schema := schemaFor(declaration, "parameters", "parametersJsonSchema"); schema != nil {
			fn["parameters"] = providerSchema(schema)
		}
		tools = append(tools, object{"type": "function", "function": fn})
	}
	if mode == "ANY" && len(tools) == 0 {
		return nil, fmt.Errorf("no allowed function declarations")
	}
	if len(tools) > 0 {
		body["tools"] = tools
		if mode == "ANY" {
			if ollama {
				instruction := "Call at least one of the provided tools before answering."
				if len(messages) > 0 && messages[0]["role"] == "system" {
					messages[0]["content"] = str(messages[0]["content"]) + "\n" + instruction
				} else {
					body["messages"] = append([]object{{"role": "system", "content": instruction}}, messages...)
				}
			} else {
				body["tool_choice"] = "required"
			}
		}
	}
	if stream && !ollama {
		body["stream_options"] = object{"include_usage": true}
	}
	return body, nil
}

func translateMessages(req object, ollama bool) ([]object, error) {
	messages := make([]object, 0)
	if instruction := obj(req["systemInstruction"]); instruction != nil {
		messages = append(messages, object{"role": "system", "content": contentText(instruction)})
	}
	var lastCalls []toolCall
	callIndex := 0
	for _, value := range list(req["contents"]) {
		content := obj(value)
		name := role(content)
		if name == "model" {
			name = "assistant"
		}
		var text strings.Builder
		var media, calls []object
		var hasImage bool
		var imageData []string
		for _, partValue := range list(content["parts"]) {
			part := obj(partValue)
			switch {
			case part["text"] != nil:
				value := str(part["text"])
				text.WriteString(value)
				media = append(media, object{"type": "text", "text": value})
			case part["inlineData"] != nil:
				blob := obj(part["inlineData"])
				mime, data := str(blob["mimeType"]), str(blob["data"])
				if !strings.HasPrefix(mime, "image/") {
					return nil, fmt.Errorf("unsupported inline media type %q", mime)
				}
				imageData = append(imageData, data)
				hasImage = true
				media = append(media, object{"type": "image_url", "image_url": object{"url": "data:" + mime + ";base64," + data}})
			case part["fileData"] != nil:
				file := obj(part["fileData"])
				uri := str(file["fileUri"])
				if ollama || !strings.HasPrefix(str(file["mimeType"]), "image/") || !(strings.HasPrefix(uri, "https://") || strings.HasPrefix(uri, "http://")) {
					return nil, fmt.Errorf("unsupported fileData image URI")
				}
				hasImage = true
				media = append(media, object{"type": "image_url", "image_url": object{"url": uri}})
			case part["functionCall"] != nil:
				fn := obj(part["functionCall"])
				id := str(fn["id"])
				if id == "" {
					id = "call_" + jsonInt(callIndex)
					callIndex++
				}
				args := obj(fn["args"])
				if args == nil {
					args = object{}
				}
				lastCalls = append(lastCalls, toolCall{ID: id, Function: functionCall{Name: str(fn["name"])}})
				var arguments any = args
				entry := object{"type": "function"}
				if !ollama {
					data, _ := json.Marshal(args)
					arguments = string(data)
					entry["id"] = id
				}
				entry["function"] = object{"name": fn["name"], "arguments": arguments}
				calls = append(calls, entry)
			case part["functionResponse"] != nil:
				fn := obj(part["functionResponse"])
				data, _ := json.Marshal(fn["response"])
				entry := object{"role": "tool", "content": string(data)}
				if ollama {
					entry["tool_name"] = fn["name"]
				} else {
					id := str(fn["id"])
					for i, previous := range lastCalls {
						if (id != "" && previous.ID == id) || (id == "" && previous.Function.Name == str(fn["name"])) {
							id = previous.ID
							lastCalls = slices.Delete(lastCalls, i, i+1)
							break
						}
					}
					if id == "" {
						return nil, fmt.Errorf("no matching call for function response %q", str(fn["name"]))
					}
					entry["tool_call_id"] = id
				}
				messages = append(messages, entry)
			}
		}
		if text.Len() == 0 && len(calls) == 0 && !hasImage {
			continue
		}
		entry := object{"role": name, "content": text.String()}
		if len(calls) > 0 {
			entry["tool_calls"] = calls
		}
		if hasImage {
			if ollama {
				entry["images"] = imageData
			} else {
				entry["content"] = media
			}
		}
		messages = append(messages, entry)
	}
	return messages, nil
}

type wireCall struct {
	Index    int
	ID       string
	Function struct {
		Name      string
		Arguments json.RawMessage
	}
}

type wireMessage struct {
	Content   string
	ToolCalls []wireCall `json:"tool_calls"`
}

type wireCompletion struct {
	Message         wireMessage
	Done            bool
	DoneReason      string `json:"done_reason"`
	PromptEvalCount int    `json:"prompt_eval_count"`
	EvalCount       int    `json:"eval_count"`
	Choices         []struct {
		Message, Delta wireMessage
		FinishReason   string `json:"finish_reason"`
	}
	Usage struct {
		Prompt int `json:"prompt_tokens"`
		Output int `json:"completion_tokens"`
		Total  int `json:"total_tokens"`
	}
	Error json.RawMessage
}

func (s *Service) generate(ctx context.Context, model string, req object, stream bool, emit func(completion) error) *apiError {
	if s.config.Backend == "stub" {
		chunk, err := stubGenerate(req)
		if err != nil {
			return s.upstreamError(400, "chat", err.Error())
		}
		if functionMode(req) == "ANY" && len(chunk.calls) == 0 {
			return s.upstreamError(400, "chat", "no allowed function declarations")
		}
		if err := emit(chunk); err != nil {
			return s.upstreamError(503, "chat", err.Error())
		}
		return nil
	}
	body, err := s.backendRequest(model, req, stream)
	if err != nil {
		return s.upstreamError(400, "chat", err.Error())
	}
	ollama := s.config.Backend == "ollama"
	path := "/v1/chat/completions"
	if ollama {
		path = "/api/chat"
	}
	res, failure := s.upstream(ctx, "chat", path, body)
	if failure != nil {
		return failure
	}
	defer res.Body.Close()
	var result completion
	calls := map[int]wireCall{}
	args := map[int]string{}
	finished := false
	err = readCompletions(res.Body, stream, ollama, func(w wireCompletion) error {
		if len(w.Error) > 0 && string(w.Error) != "null" {
			return fmt.Errorf("%s", w.Error)
		}
		message := w.Message
		if ollama {
			if w.Done {
				finished = true
				result.finish = w.DoneReason
				if result.finish == "" {
					result.finish = "stop"
				}
				result.prompt, result.output = w.PromptEvalCount, w.EvalCount
			}
		} else {
			if len(w.Choices) > 0 {
				c := w.Choices[0]
				message = c.Message
				if stream {
					message = c.Delta
				}
				if c.FinishReason != "" {
					finished = true
					result.finish = c.FinishReason
				}
			}
			if w.Usage.Total != 0 || w.Usage.Prompt != 0 || w.Usage.Output != 0 {
				result.prompt, result.output, result.total = w.Usage.Prompt, w.Usage.Output, w.Usage.Total
			}
		}
		for i, call := range message.ToolCalls {
			index := call.Index
			if ollama || !stream {
				index = i
				if ollama && stream {
					index = len(calls)
				}
			}
			existing := calls[index]
			existing.ID += call.ID
			existing.Function.Name += call.Function.Name
			calls[index] = existing
			if raw := call.Function.Arguments; len(raw) > 0 && string(raw) != "null" {
				if raw[0] == '"' {
					var piece string
					if err := json.Unmarshal(raw, &piece); err != nil {
						return err
					}
					args[index] += piece
				} else {
					args[index] += string(raw)
				}
			}
		}
		if stream && message.Content != "" {
			return emit(completion{text: message.Content})
		}
		result.text += message.Content
		return nil
	})
	if err != nil {
		return s.upstreamError(503, "chat", err.Error())
	}
	if !finished {
		return s.upstreamError(503, "chat", "incomplete response")
	}
	indexes := make([]int, 0, len(calls))
	for index := range calls {
		indexes = append(indexes, index)
	}
	slices.Sort(indexes)
	for _, index := range indexes {
		call := calls[index]
		arguments := object{}
		if args[index] != "" {
			if err := json.Unmarshal([]byte(args[index]), &arguments); err != nil {
				return s.upstreamError(503, "chat", "invalid function arguments: "+err.Error())
			}
		}
		result.calls = append(result.calls, toolCall{ID: call.ID, Function: functionCall{Name: call.Function.Name, Arguments: arguments}})
	}
	if functionMode(req) == "ANY" && len(result.calls) == 0 {
		return s.upstreamError(503, "chat", "model did not call a required function")
	}
	if err := emit(result); err != nil {
		return s.upstreamError(503, "chat", err.Error())
	}
	return nil
}

func readCompletions(reader io.Reader, stream, ollama bool, consume func(wireCompletion) error) error {
	if !stream {
		var response wireCompletion
		if err := json.NewDecoder(reader).Decode(&response); err != nil {
			return err
		}
		return consume(response)
	}
	if ollama {
		decoder := json.NewDecoder(reader)
		for {
			var chunk wireCompletion
			err := decoder.Decode(&chunk)
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return err
			}
			if err := consume(chunk); err != nil {
				return err
			}
			if chunk.Done {
				return nil
			}
		}
	}
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 4096), 16<<20)
	var event []string
	for scanner.Scan() {
		line := scanner.Text()
		if data, ok := strings.CutPrefix(line, "data:"); ok {
			event = append(event, strings.TrimPrefix(data, " "))
		}
		if line != "" || len(event) == 0 {
			continue
		}
		data := strings.Join(event, "\n")
		event = event[:0]
		if data == "[DONE]" {
			return nil
		}
		var chunk wireCompletion
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			return err
		}
		if err := consume(chunk); err != nil {
			return err
		}
	}
	return scanner.Err()
}
