// Package iactest holds what aws-local's IaC acceptance test uses to check
// imports: it takes resources out of state and brings them all back in one
// apply with import blocks, then reads each one's state from one `show`.
// gcp-local's test still imports one resource at a time: in one apply, the
// Google provider also writes back what an import can't read, and for some
// resources that fails (a Pub/Sub subscription's labels go as an update with
// an empty update mask) or replaces them (a monitoring SLO).
package iactest

import (
	"encoding/json"
	"fmt"
	"strings"
)

// Import is a resource to import: its address and its import ID.
type Import struct{ Addr, ID string }

// ImportBlocks is a Terraform file importing each resource.
func ImportBlocks(imports []Import) string {
	var b strings.Builder
	for _, imp := range imports {
		fmt.Fprintf(&b, "import {\n  to = %s\n  id = %s\n}\n", imp.Addr, HCLString(imp.ID))
	}
	return b.String()
}

// HCLString quotes s as an HCL string, with interpolation markers escaped.
func HCLString(s string) string {
	q, _ := json.Marshal(s)
	return strings.NewReplacer("${", "$${", "%{", "%%{").Replace(string(q))
}

// ResourceBlocks splits `show` output into each resource's block, by the
// "# <address>:" line it starts with. Anything before the first one (a
// wrapper's notice) is dropped.
func ResourceBlocks(show string) map[string]string {
	blocks := map[string]string{}
	var addr string
	for _, line := range strings.SplitAfter(show, "\n") {
		if a, ok := strings.CutPrefix(line, "# "); ok && strings.HasSuffix(strings.TrimSpace(a), ":") {
			addr = strings.TrimSuffix(strings.TrimSpace(a), ":")
		}
		if addr != "" {
			blocks[addr] += line
		}
	}
	return blocks
}

// Outputs reads `output -json`, skipping any notice a wrapper printed before
// the JSON, and gives each output's value as a string.
func Outputs(out string) (map[string]string, error) {
	i := strings.Index("\n"+out, "\n{") // the first line that starts with {
	if i < 0 {
		return nil, fmt.Errorf("no JSON in output -json:\n%s", out)
	}
	var raw map[string]struct{ Value any }
	if err := json.Unmarshal([]byte(out[i:]), &raw); err != nil {
		return nil, fmt.Errorf("output -json: %v\n%s", err, out)
	}
	values := make(map[string]string, len(raw))
	for name, o := range raw {
		values[name] = fmt.Sprint(o.Value)
	}
	return values, nil
}
