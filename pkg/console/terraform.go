package console

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// terraformDirsFile, in a binary's home, lists the configuration
// directories its terraform command has run in.
const terraformDirsFile = "terraform-dirs.json"

// RecordTerraformDir adds a configuration directory to the list the console
// reads Terraform state from.
func RecordTerraformDir(home, dir string) error {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	dirs := readTerraformDirs(home)
	if Contains(dirs, abs) {
		return nil
	}
	dirs = append(dirs, abs)
	sort.Strings(dirs)
	data, _ := json.MarshalIndent(dirs, "", "  ")
	return os.WriteFile(filepath.Join(home, terraformDirsFile), append(data, '\n'), 0o644)
}

func readTerraformDirs(home string) []string {
	var dirs []string
	data, err := os.ReadFile(filepath.Join(home, terraformDirsFile))
	if err == nil {
		json.Unmarshal(data, &dirs)
	}
	return dirs
}

// TerraformResource is one resource instance Terraform manages.
type TerraformResource struct {
	Address        string          `json:"address"` // e.g. google_pubsub_topic.orders
	Dir            string          `json:"dir"`     // the configuration directory, with ~ for the home folder
	Type           string          `json:"type"`
	Schema         *terraformBlock `json:"schema,omitempty"`
	SensitivePaths [][]string      `json:"sensitive_paths,omitempty"`
	// Attributes are the instance's values (nested blocks and maps too, as
	// the state has them), without the ones Terraform marks sensitive, at any
	// depth: what the console needs to match a resource and show the HCL
	// that keeps a change.
	Attributes map[string]any `json:"attributes"`
}

// ReadTerraform reads the stateFile (gcp-local.tfstate, aws-local.tfstate) of
// every recorded configuration. A
// directory that no longer has state is skipped; one whose state can't be
// read is reported.
func ReadTerraform(home, stateFile string) ([]TerraformResource, []error) {
	out := []TerraformResource{}
	var errs []error
	for _, dir := range readTerraformDirs(home) {
		data, err := os.ReadFile(filepath.Join(dir, stateFile))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err == nil {
			var resources []TerraformResource
			if resources, err = parseState(tildePath(dir), data, readTerraformSchemas(dir, stateFile)); err == nil {
				out = append(out, resources...)
				continue
			}
		}
		errs = append(errs, fmt.Errorf("%s: %w", dir, err))
	}
	return out, errs
}

// tildePath shortens a path in the user's home folder to ~/...
func tildePath(p string) string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return p
	}
	if rel, ok := strings.CutPrefix(p, home+string(filepath.Separator)); ok {
		return "~" + string(filepath.Separator) + rel
	}
	return p
}

// parseState reads the managed resources of a state file (format 4, which
// Terraform and OpenTofu both write).
func parseState(dir string, data []byte, schemas terraformSchemas) ([]TerraformResource, error) {
	var st struct {
		Version   int `json:"version"`
		Resources []struct {
			Module    string `json:"module"`
			Mode      string `json:"mode"`
			Type      string `json:"type"`
			Name      string `json:"name"`
			Provider  string `json:"provider"`
			Instances []struct {
				IndexKey            any               `json:"index_key"`
				Attributes          map[string]any    `json:"attributes"`
				SensitiveAttributes []json.RawMessage `json:"sensitive_attributes"`
			} `json:"instances"`
		} `json:"resources"`
	}
	if err := json.Unmarshal(data, &st); err != nil {
		return nil, err
	}
	if st.Version != 4 {
		return nil, fmt.Errorf("state format %d isn't supported (only 4)", st.Version)
	}
	var out []TerraformResource
	for _, r := range st.Resources {
		if r.Mode != "managed" {
			continue
		}
		schema := schemas.resource(r.Provider, r.Type)
		for _, inst := range r.Instances {
			addr := r.Type + "." + r.Name
			if r.Module != "" {
				addr = r.Module + "." + addr
			}
			switch k := inst.IndexKey.(type) {
			case string:
				addr += fmt.Sprintf("[%q]", k)
			case float64:
				addr += fmt.Sprintf("[%d]", int(k))
			}
			attrs := map[string]any{}
			for k, v := range inst.Attributes {
				if v != nil {
					attrs[k] = v
				}
			}
			var sensitive [][]string
			for _, path := range sensitivePaths(inst.SensitiveAttributes) {
				redact(attrs, path)
				// Ignore numeric indices when comparing API values. The API can
				// return a keyed list in a different order from the state.
				var names []string
				for _, segment := range path {
					if name, ok := segment.Value.(string); ok {
						names = append(names, name)
					}
				}
				if len(names) > 0 {
					sensitive = append(sensitive, names)
				}
			}
			if schema != nil {
				schema.redact(attrs)
			}
			out = append(out, TerraformResource{Schema: schema, SensitivePaths: sensitive, Address: addr, Dir: dir, Type: r.Type, Attributes: attrs})
		}
	}
	return out, nil
}

// step is one step of a sensitive path: an attribute name, or an index into
// a list or a map.
type step struct {
	Type  string `json:"type"`
	Value any    `json:"value"`
}

// sensitivePaths reads the paths Terraform marks sensitive. It writes each
// path either as a list of steps ([{"type":"get_attr","value":"password"}])
// or, in newer versions, as an object with the steps under "path". An index
// step's value is a plain value or {"value":..., "type":...}.
func sensitivePaths(raw []json.RawMessage) [][]step {
	var out [][]step
	for _, r := range raw {
		var steps []step
		if json.Unmarshal(r, &steps) != nil {
			var wrapped struct {
				Path []step `json:"path"`
			}
			if json.Unmarshal(r, &wrapped) != nil {
				continue
			}
			steps = wrapped.Path
		}
		for i, st := range steps {
			if m, ok := st.Value.(map[string]any); ok {
				steps[i].Value = m["value"]
			}
		}
		if len(steps) > 0 {
			out = append(out, steps)
		}
	}
	return out
}

// redact removes the value at a sensitive path from attrs: an attribute or a
// map key is deleted; a list element is set to null, so the others keep
// their places.
func redact(attrs map[string]any, path []step) {
	var cur any = attrs
	for i, st := range path {
		last := i == len(path)-1
		switch c := cur.(type) {
		case map[string]any:
			key, ok := st.Value.(string)
			if !ok {
				return
			}
			if last {
				delete(c, key)
				return
			}
			cur = c[key]
		case []any:
			n, ok := st.Value.(float64)
			if !ok || n < 0 || int(n) >= len(c) {
				return
			}
			if last {
				c[int(n)] = nil
				return
			}
			cur = c[int(n)]
		default:
			return
		}
	}
}
