package console

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"local-stack/pkg/iac"
)

// terraformDirsFile, in local-stack's home, lists the configuration
// directories `local-stack terraform` and `tofu` have run in.
const terraformDirsFile = "terraform-dirs.json"

// RecordTerraformDir adds a configuration directory to the list the console
// reads Terraform state from.
func RecordTerraformDir(home, dir string) error {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	dirs := readTerraformDirs(home)
	if contains(dirs, abs) {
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
	Address string `json:"address"` // e.g. google_pubsub_topic.orders
	Dir     string `json:"dir"`     // the configuration directory, with ~ for the home folder
	Type    string `json:"type"`
	// Attributes are the instance's top-level values that are strings,
	// numbers or booleans, without the ones Terraform marks sensitive: what
	// the console needs to match a resource and show the HCL that keeps a
	// change.
	Attributes map[string]any `json:"attributes"`
}

// ReadTerraform reads the state of every recorded configuration. A
// directory that no longer has state is skipped; one whose state can't be
// read is reported.
func ReadTerraform(home string) ([]TerraformResource, []error) {
	out := []TerraformResource{}
	var errs []error
	for _, dir := range readTerraformDirs(home) {
		data, err := os.ReadFile(filepath.Join(dir, iac.StateFile))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err == nil {
			var resources []TerraformResource
			if resources, err = parseState(tildePath(dir), data); err == nil {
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
func parseState(dir string, data []byte) ([]TerraformResource, error) {
	var st struct {
		Version   int `json:"version"`
		Resources []struct {
			Module    string `json:"module"`
			Mode      string `json:"mode"`
			Type      string `json:"type"`
			Name      string `json:"name"`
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
			hidden := sensitiveNames(inst.SensitiveAttributes)
			attrs := map[string]any{}
			for k, v := range inst.Attributes {
				switch v.(type) {
				case string, float64, bool:
					if !hidden[k] {
						attrs[k] = v
					}
				}
			}
			out = append(out, TerraformResource{Address: addr, Dir: dir, Type: r.Type, Attributes: attrs})
		}
	}
	return out, nil
}

// sensitiveNames are the top-level attributes a sensitive path starts
// with. Terraform writes each path either as a list of steps
// ([{"type":"get_attr","value":"password"}]) or, in newer versions, as an
// object with the steps under "path".
func sensitiveNames(paths []json.RawMessage) map[string]bool {
	type step struct {
		Type  string `json:"type"`
		Value any    `json:"value"`
	}
	names := map[string]bool{}
	for _, raw := range paths {
		var steps []step
		if json.Unmarshal(raw, &steps) != nil {
			var wrapped struct {
				Path []step `json:"path"`
			}
			if json.Unmarshal(raw, &wrapped) != nil {
				continue
			}
			steps = wrapped.Path
		}
		if len(steps) > 0 && steps[0].Type == "get_attr" {
			if name, ok := steps[0].Value.(string); ok {
				names[name] = true
			}
		}
	}
	return names
}
