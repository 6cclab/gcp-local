package ses

import (
	"database/sql"
	"testing"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

func TestRender(t *testing.T) {
	template := Template{SubjectPart: "Hello {{user.name}}", TextPart: "{{#if ready}}{{#each items}}{{@index}}={{this.name}}/{{../user.name}};{{else}}empty{{/each}}{{else}}later{{/if}}", HtmlPart: "<p>{{user.name}}</p>"}
	for _, tt := range []struct{ data, body string }{
		{`{"user":{"name":"A&B"},"ready":true,"items":[{"name":"a"},{"name":"b"}]}`, "0=a/A&B;1=b/A&B;"},
		{`{"user":{"name":"A&B"},"ready":true,"items":[]}`, "empty"},
		{`{"user":{"name":"A&B"},"ready":false}`, "later"},
	} {
		got, err := render(template, tt.data)
		if err != nil || got.SubjectPart != "Hello A&B" || got.TextPart != tt.body || got.HtmlPart != "<p>A&B</p>" {
			t.Fatalf("render(%s) = %+v, %v", tt.data, got, err)
		}
	}
	_, err := render(template, `{"user":{}}`)
	if err == nil || protocol.AsError(err).Code != "MissingRenderingAttributeException" {
		t.Fatalf("missing rendering attribute: %v", err)
	}
}

func TestVerifiedIdentity(t *testing.T) {
	lookup := func(name string) (identity, error) {
		switch name {
		case "Exact@example.net", "example.org":
			return identity{Name: name}, nil
		default:
			return identity{}, sql.ErrNoRows
		}
	}
	for _, tt := range []struct{ source, want string }{
		{"Person <Exact@EXAMPLE.NET>", "Exact@example.net"},
		{"other@example.org", "example.org"},
		{"alias@sub.example.org", "example.org"},
		{"exact@example.net", ""},
		{"other@example.net", ""},
	} {
		got, err := findVerifiedIdentity(tt.source, "us-east-1", lookup)
		if tt.want == "" {
			if err == nil || protocol.AsError(err).Code != "MessageRejected" {
				t.Fatalf("source %s returned %v", tt.source, err)
			}
		} else if err != nil || got.Name != tt.want {
			t.Fatalf("source %s matched %s, %v", tt.source, got.Name, err)
		}
	}
}
