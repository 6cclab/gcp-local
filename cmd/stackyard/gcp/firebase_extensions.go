package gcp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/iamcheck"
)

var extensionID = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)

// Recent firebase-tools writes a manifest for ext:install. A local install
// records the requested instance directly and needs no publisher lookup.
func installFirebaseExtension(out io.Writer, args []string, gatewayURL, defaultProject string) error {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return fmt.Errorf("usage: stackyard gcp firebase ext:install EXTENSION [--project PROJECT]")
	}
	project := firebaseProject(args[1:])
	for i := 1; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--project" || arg == "-P":
			i++
		case strings.HasPrefix(arg, "--project="), arg == "--force", arg == "--non-interactive", arg == "--debug":
		default:
			return fmt.Errorf("unknown ext:install argument %q", arg)
		}
	}
	project = extensionProject(project, defaultProject)
	if err := gcplocal.ValidateProjectID(project); err != nil {
		return err
	}
	ref := args[0]
	var id, version string
	var config map[string]any
	if strings.HasPrefix(ref, "./") || strings.HasPrefix(ref, "../") || filepath.IsAbs(ref) {
		data, err := os.ReadFile(filepath.Join(ref, "extension.yaml"))
		if err != nil {
			return err
		}
		var spec struct{ Name, Version string }
		if err := yaml.Unmarshal(data, &spec); err != nil {
			return fmt.Errorf("read extension.yaml: %w", err)
		}
		id, version = spec.Name, spec.Version
		config = map[string]any{"source": map[string]any{"spec": map[string]string{"name": id, "version": version}}}
	} else {
		identity, v, _ := strings.Cut(ref, "@")
		publisher, name, ok := strings.Cut(identity, "/")
		if !ok || !extensionID.MatchString(publisher) {
			return fmt.Errorf("use a publisher/extension[@version] reference or a local extension directory")
		}
		id, version = name, v
		config = map[string]any{"extensionRef": identity, "extensionVersion": version, "source": map[string]any{"spec": map[string]string{"name": id, "version": version}}}
	}
	if !extensionID.MatchString(id) {
		return fmt.Errorf("invalid extension instance ID %q", id)
	}
	name := "projects/" + project + "/instances/" + id
	body, err := json.Marshal(map[string]any{"name": name, "config": config})
	if err != nil {
		return err
	}
	req, err := http.NewRequest(http.MethodPost, strings.TrimSuffix(gatewayURL, "/")+"/firebase_extensions/v1beta/projects/"+project+"/instances", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+iamcheck.OwnerToken)
	client := http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		var result struct{ Error struct{ Message string } }
		_ = json.NewDecoder(resp.Body).Decode(&result)
		return fmt.Errorf("install extension %s: %s %s", id, resp.Status, result.Error.Message)
	}
	fmt.Fprintf(out, "Stored extension instance %s in project %s.\n", id, project)
	return nil
}

func extensionProject(project, fallback string) string {
	dir, err := os.Getwd()
	for err == nil {
		data, err := os.ReadFile(filepath.Join(dir, ".firebaserc"))
		if err == nil {
			var rc struct{ Projects map[string]string }
			if json.Unmarshal(data, &rc) == nil {
				alias := project
				if alias == "" {
					alias = "default"
				}
				if id := rc.Projects[alias]; id != "" {
					return id
				}
			}
			break
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	if project == "" {
		return fallback
	}
	return project
}
