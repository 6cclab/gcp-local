package gcplocal

import (
	"fmt"
	"net/url"
)

// VertexAIConfig selects the inference backend and maps Vertex publisher model names.
type VertexAIConfig struct {
	Backend      string            `json:"backend"`
	OllamaURL    string            `json:"ollama_url"`
	OpenAIURL    string            `json:"openai_url,omitempty"`
	APIKeyEnv    string            `json:"api_key_env,omitempty"`
	Models       map[string]string `json:"models,omitempty"`
	DefaultModel string            `json:"default_model,omitempty"`
}

func (c VertexAIConfig) Validate() error {
	var endpoint string
	switch c.Backend {
	case "", "stub":
		return nil
	case "ollama":
		endpoint = c.OllamaURL
		if endpoint == "" {
			return nil
		}
	case "openai":
		endpoint = c.OpenAIURL
	default:
		return fmt.Errorf("vertex_ai.backend %q: use stub, ollama, or openai", c.Backend)
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("vertex_ai: set a valid HTTP URL for the %s backend", c.Backend)
	}
	return nil
}
