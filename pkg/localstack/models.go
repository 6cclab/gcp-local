package localstack

// Placeholder types for Cloud Functions (Phase 4). The other services use
// their APIs' own types (generated protobuf, or the storage JSON shapes).

import (
	"time"
)

// FunctionConfig represents a deployable serverless function.
type FunctionConfig struct {
	Name        string            `json:"name"`
	Project     string            `json:"project"`
	Location    string            `json:"location"`
	Runtime     string            `json:"runtime"`
	Entrypoint  string            `json:"entrypoint"`
	Source      string            `json:"sourceCodeUri"` // base64 or file path
	Handler     string            `json:"handler"`
	TriggerHTTP bool              `json:"triggerHttp"`
	Labels      map[string]string `json:"labels,omitempty"`
	Tags        []string          `json:"availableSecretMounts,omitempty"`
}

// FunctionInvocationRequest represents an invocation to a function.
type FunctionInvocationRequest struct {
	URL     string            `json:"url"`
	Method  string            `json:"method"`
	Headers map[string]string `json:"headers,omitempty"`
	Body    []byte            `json:"body,omitempty"`
}

// FunctionInvocationResponse holds the result of invoking a function.
type FunctionInvocationResponse struct {
	Status   int               `json:"status"`
	Headers  map[string]string `json:"headers,omitempty"`
	Body     string            `json:"body,omitempty"`
	Duration time.Duration     `json:"duration"`
}
