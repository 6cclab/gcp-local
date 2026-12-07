package workflow

import (
	"encoding/json"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestExpression(t *testing.T) {
	for _, tc := range []struct {
		in, want string
		ok       bool
	}{
		{"plain", "", false},
		{"${{ github.sha }}", "github.sha", true},
		{"sha ${{ github.sha }} done", "format('sha {0} done', github.sha)", true},
		{"${{ a }}-${{ b }}", "format('{0}-{1}', a, b)", true},
		{"it's {x} ${{ a }}", "format('it''s {{x}} {0}', a)", true},
	} {
		got, ok := Expression(tc.in)
		if got != tc.want || ok != tc.ok {
			t.Errorf("Expression(%q) = %q, %v; want %q, %v", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}

func TestToken(t *testing.T) {
	var n yaml.Node
	if err := yaml.Unmarshal([]byte(`
run: echo ${{ github.sha }}
shell: bash
retries: 3
enabled: true
nothing: null
list: [a, "${{ b }}"]
empty: {}
`), &n); err != nil {
		t.Fatal(err)
	}
	got, err := json.Marshal(Token(&n))
	if err != nil {
		t.Fatal(err)
	}
	want := `{"map":[` +
		`{"Key":"run","Value":{"expr":"format('echo {0}', github.sha)","type":3}},` +
		`{"Key":"shell","Value":"bash"},` +
		`{"Key":"retries","Value":3},` +
		`{"Key":"enabled","Value":true},` +
		`{"Key":"nothing","Value":null},` +
		`{"Key":"list","Value":{"seq":["a",{"expr":"b","type":3}],"type":1}},` +
		`{"Key":"empty","Value":{"type":2}}` +
		`],"type":2}`
	if string(got) != want {
		t.Errorf("token:\n got %s\nwant %s", got, want)
	}
}
