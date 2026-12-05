package main

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestVertexAIStartup(t *testing.T) {
	s := newStack(t, 5)
	s.start()
	defer s.stop()

	url := fmt.Sprintf("http://localhost:%d/v1/projects/my-project/locations/us-central1/publishers/google/models/gemini-2.5-flash:generateContent", s.base+25)
	response, err := http.Post(url, "application/json", strings.NewReader(`{"contents":[{"parts":[{"text":"startup check"}]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil || response.StatusCode != http.StatusOK || !strings.Contains(string(body), "stub response to: startup check") {
		t.Fatalf("Vertex AI response: %d %s (%v)", response.StatusCode, body, err)
	}
}
