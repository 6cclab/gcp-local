package vertexai

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"
)

func chatRequest(raw []byte) (string, object, bool, *apiError) {
	var input object
	if err := json.Unmarshal(raw, &input); err != nil {
		return "", nil, false, invalid("Invalid JSON payload received.")
	}
	model := strings.TrimPrefix(str(input["model"]), "google/")
	if model == "" {
		return "", nil, false, invalid("The model field is required.")
	}
	req := object{}
	var contents, system, tools []any
	names := map[string]string{}
	for _, item := range list(input["messages"]) {
		message := obj(item)
		var parts []any
		switch content := message["content"].(type) {
		case string:
			if content != "" {
				parts = append(parts, object{"text": content})
			}
		case []any:
			for _, item := range content {
				part := obj(item)
				switch str(part["type"]) {
				case "text":
					parts = append(parts, object{"text": str(part["text"])})
				case "image_url":
					url := str(obj(part["image_url"])["url"])
					if mime, data, ok := strings.Cut(strings.TrimPrefix(url, "data:"), ";base64,"); ok && strings.HasPrefix(url, "data:") {
						parts = append(parts, object{"inlineData": object{"mimeType": mime, "data": data}})
					} else {
						parts = append(parts, object{"fileData": object{"mimeType": "image/jpeg", "fileUri": url}})
					}
				default:
					return "", nil, false, invalid("Unsupported message content type.")
				}
			}
		}
		role := str(message["role"])
		switch role {
		case "system", "developer":
			system = append(system, parts...)
			continue
		case "assistant":
			role = "model"
			for _, item := range list(message["tool_calls"]) {
				call := obj(item)
				id := str(call["id"])
				fn := obj(call["function"])
				name := str(fn["name"])
				var args object
				if err := json.Unmarshal([]byte(str(fn["arguments"])), &args); err != nil {
					return "", nil, false, invalid("Invalid tool call arguments.")
				}
				names[id] = name
				parts = append(parts, object{"functionCall": object{"id": id, "name": name, "args": args}})
			}
		case "tool":
			role = "user"
			id := str(message["tool_call_id"])
			if names[id] == "" {
				return "", nil, false, invalid("Unknown tool_call_id.")
			}
			result := object{}
			if err := json.Unmarshal([]byte(str(message["content"])), &result); err != nil || result == nil {
				result = object{"output": message["content"]}
			}
			parts = []any{object{"functionResponse": object{"id": id, "name": names[id], "response": result}}}
		case "user":
		default:
			return "", nil, false, invalid("Invalid message role.")
		}
		contents = append(contents, object{"role": role, "parts": parts})
	}
	req["contents"] = contents
	if len(system) > 0 {
		req["systemInstruction"] = object{"parts": system}
	}
	for _, item := range list(input["tools"]) {
		if fn := obj(obj(item)["function"]); fn != nil {
			tools = append(tools, fn)
		}
	}
	if len(tools) > 0 {
		req["tools"] = []any{object{"functionDeclarations": tools}}
	}
	choice := object{}
	switch str(input["tool_choice"]) {
	case "none":
		choice["mode"] = "NONE"
	case "required":
		choice["mode"] = "ANY"
	}
	if name := str(obj(obj(input["tool_choice"])["function"])["name"]); name != "" {
		choice["mode"] = "ANY"
		choice["allowedFunctionNames"] = []any{name}
	}
	if len(choice) > 0 {
		req["toolConfig"] = object{"functionCallingConfig": choice}
	}
	cfg := object{}
	for source, target := range map[string]string{"temperature": "temperature", "top_p": "topP", "max_tokens": "maxOutputTokens", "seed": "seed", "presence_penalty": "presencePenalty", "frequency_penalty": "frequencyPenalty"} {
		if v := input[source]; v != nil {
			cfg[target] = v
		}
	}
	if v := input["max_completion_tokens"]; v != nil {
		cfg["maxOutputTokens"] = v
	}
	if v := input["stop"]; v != nil {
		if single, ok := v.(string); ok {
			v = []string{single}
		}
		cfg["stopSequences"] = v
	}
	format := obj(input["response_format"])
	switch str(format["type"]) {
	case "json_object":
		cfg["responseMimeType"] = "application/json"
	case "json_schema":
		cfg["responseMimeType"] = "application/json"
		cfg["responseJsonSchema"] = obj(format["json_schema"])["schema"]
	}
	req["generationConfig"] = cfg
	req["includeStreamUsage"] = obj(input["stream_options"])["include_usage"] == true
	stream, _ := input["stream"].(bool)
	return model, req, stream, validateContents(req, false)
}

func chatResult(meta object, created int64, chunk completion, stream bool) object {
	answer := object{}
	if chunk.text != "" || !stream {
		answer["content"] = chunk.text
	}
	if len(chunk.calls) > 0 {
		calls := make([]object, 0, len(chunk.calls))
		for i, call := range chunk.calls {
			id := call.ID
			if id == "" {
				id = "call_" + jsonInt(i)
			}
			arguments, _ := json.Marshal(call.Function.Arguments)
			tool := object{"id": id, "type": "function", "function": object{"name": call.Function.Name, "arguments": string(arguments)}}
			if stream {
				tool["index"] = i
			}
			calls = append(calls, tool)
		}
		answer["tool_calls"] = calls
		if chunk.text == "" && !stream {
			answer["content"] = nil
		}
	}
	kind, field := "chat.completion", "message"
	if stream {
		kind, field = "chat.completion.chunk", "delta"
	} else {
		answer["role"] = "assistant"
	}
	finish := any(nil)
	if chunk.finish != "" {
		finish = chunk.finish
		if len(chunk.calls) > 0 && chunk.finish == "stop" {
			finish = "tool_calls"
		}
	}
	result := object{"id": "chatcmpl-" + str(meta["responseId"]), "created": created, "model": meta["modelVersion"], "object": kind,
		"choices": []object{{"index": 0, field: answer, "finish_reason": finish}}}
	if !stream {
		result["usage"] = chatUsage(chunk)
	}
	return result
}

func chatUsage(chunk completion) object {
	total := chunk.total
	if total == 0 {
		total = chunk.prompt + chunk.output
	}
	return object{"prompt_tokens": chunk.prompt, "completion_tokens": chunk.output, "total_tokens": total}
}

func (s *Service) serveChat(w http.ResponseWriter, r *http.Request, raw []byte) *apiError {
	model, req, stream, err := chatRequest(raw)
	if err != nil {
		return err
	}
	meta := s.metadata(model, req)
	timestamp, _ := time.Parse(time.RFC3339Nano, str(meta["createTime"]))
	created := timestamp.Unix()
	sse := streamWriter{w: w, sse: true}
	err = s.generate(r.Context(), model, req, stream, func(chunk completion) error {
		result := chatResult(meta, created, chunk, stream)
		if stream {
			if !sse.started {
				initial := chatResult(meta, created, completion{}, true)
				initial["choices"] = []object{{"index": 0, "delta": object{"role": "assistant"}, "finish_reason": nil}}
				if err := sse.emit(initial); err != nil {
					return err
				}
			}
			if req["includeStreamUsage"] == true {
				result["usage"] = nil
			}
			if err := sse.emit(result); err != nil {
				return err
			}
			if req["includeStreamUsage"] == true && chunk.finish != "" {
				result["choices"] = []object{}
				result["usage"] = chatUsage(chunk)
				return sse.emit(result)
			}
			return nil
		}
		writeJSON(w, 200, result)
		return nil
	})
	if !sse.started {
		return err
	}
	if err != nil {
		_ = sse.emit(object{"error": object{"message": err.message}})
		return nil
	}
	_, _ = io.WriteString(w, "data: [DONE]\n\n")
	return nil
}
