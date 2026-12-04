package console

import (
	"encoding/json"
	"testing"
)

func TestRedact(t *testing.T) {
	attrs := map[string]any{"list": []any{"a", "secret", "c"}, "m": map[string]any{"k": "v"}}
	redact(attrs, []step{{"get_attr", "list"}, {"index", float64(1)}})
	redact(attrs, []step{{"get_attr", "list"}, {"index", float64(9)}}) // out of range: ignored
	redact(attrs, []step{{"get_attr", "m"}, {"get_attr", "nope"}, {"get_attr", "deeper"}})
	data, _ := json.Marshal(attrs)
	if string(data) != `{"list":["a",null,"c"],"m":{"k":"v"}}` {
		t.Errorf("redacted: %s", data)
	}
}
