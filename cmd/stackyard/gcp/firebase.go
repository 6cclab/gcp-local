package gcp

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

// firebaseEndpoints are the variables firebase-tools reads each Google API's
// address from (its src/api.ts), and the gcp-local service, or gateway path,
// that serves the API. APIs not listed go to Google's hosts, which the
// gateway refuses as a proxy.
var firebaseEndpoints = map[string]string{
	"FIREBASE_FUNCTIONS_URL":       "functions",
	"FIREBASE_FUNCTIONS_V2_URL":    "functions",
	"CLOUD_RUN_URL":                "run",
	"CLOUD_RUN_API_URL":            "run",
	"EVENTARC_URL":                 "eventarc",
	"FIREBASE_PUBSUB_URL":          "pubsub",
	"FIREBASE_CLOUDSCHEDULER_URL":  "scheduler",
	"FIREBASE_CLOUD_TAKS_URL":      "tasks", // sic
	"FIREBASE_STORAGE_URL":         "storage",
	"FIREBASE_IAM_URL":             "iam",
	"ARTIFACT_REGISTRY_DOMAIN":     "artifactregistry",
	"CLOUD_SECRET_MANAGER_URL":     "secretmanager",
	"FIREBASE_CLOUDLOGGING_URL":    "logging",
	"CLOUD_MONITORING_URL":         "monitoring",
	"FIRESTORE_URL":                "firestore",
	"FIREBASE_RULES_URL":           "gateway/firebaserules",
	"FIREBASE_SERVICE_USAGE_URL":   "gateway/service_usage",
	"FIREBASE_RESOURCEMANAGER_URL": "gateway/resource_manager",
	"FIREBASE_CLOUDBILLING_URL":    "gateway/firebase_billing",
	"FIREBASE_API_URL":             "gateway/firebase",
	"FIREBASE_TOKEN_URL":           "gateway/oauth_refresh",
	"FIREBASE_HOSTING_API_URL":     "gateway/firebasehosting",
	"FIREBASE_FIREBASESTORAGE_URL": "gateway/firebasestorage",
	"FIREBASE_RTDB_MANAGEMENT_URL": "gateway/firebasedatabase",
	"FIREBASE_REALTIME_URL":        "gateway/firebase_database_rules/",
	"FIREBASE_RUNTIMECONFIG_URL":   "gateway/runtimeconfig",
	"FIREBASE_EXT_URL":             "gateway/firebase_extensions",
}

// firebaseAPIs are the APIs firebase-tools enables by name to deploy
// functions: its STANDARD_APIS (src/deploy/functions/prepare.ts), which a
// function's code can ask for, including Runtime Config, billing and
// extensions. (APIs it names
// by endpoint are on localhost, which counts as enabled.) It waits 10
// seconds after enabling each, so they're entered in its cache of enabled
// APIs instead: nothing in gcp-local checks whether an API is enabled.
const runtimeConfigAPI = "runtimeconfig.googleapis.com"

var firebaseAPIs = []string{"cloudfunctions.googleapis.com", "cloudbuild.googleapis.com",
	"artifactregistry.googleapis.com", "run.googleapis.com", "eventarc.googleapis.com", "pubsub.googleapis.com",
	"storage.googleapis.com", "secretmanager.googleapis.com", "cloudscheduler.googleapis.com", "cloudtasks.googleapis.com",
	"cloudbilling.googleapis.com", "firebaseextensions.googleapis.com", runtimeConfigAPI}

func newFirebaseCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "firebase [ARGS...]",
		Short: "Run the Firebase CLI against gcp-local",
		Long: `Runs the Firebase CLI (firebase-tools) with every Google API it calls
pointed at gcp-local. Your Firebase login isn't used or changed. With IAM
enforcement on, deploys run as gcp-local:admin: the Firebase CLI sends its
emulator token ("owner") to local addresses, never your credentials.

  stackyard gcp firebase deploy --only functions --project my-project

Deploys Firebase rules, indexes, Hosting, and functions. Calls to any other host are blocked. The CLI's
own settings for these runs are kept in ~/.gcp-local/firebase.`,
		DisableFlagParsing: true,
		RunE:               runFirebase,
	}
}

func runFirebase(cmd *cobra.Command, args []string) error {
	bin, err := exec.LookPath("firebase")
	if err != nil {
		return errors.New("the Firebase CLI isn't installed, or isn't on your PATH. Install it with `npm install -g firebase-tools`")
	}
	rs, err := readRunState()
	if err != nil {
		return err
	}
	if !rs.running() {
		return errors.New("gcp-local isn't running. Start it with `stackyard gcp start`, then run this again")
	}
	configPath, _ := cmd.Flags().GetString("config")
	cfg, err := gcplocal.LoadConfig(configPath)
	if err != nil {
		return err
	}

	if len(args) > 0 && args[0] == "ext:install" {
		return installFirebaseExtension(cmd.OutOrStdout(), args[1:], rs.URL("gateway"), cfg.DefaultProject)
	}

	// firebase-tools keeps its sign-in in XDG_CONFIG_HOME/configstore; a
	// directory of gcp-local's own keeps the real one out of these runs.
	xdg := filepath.Join(gcplocal.Home(), "firebase")
	store := filepath.Join(xdg, "configstore", "firebase-tools.json")
	existing, err := os.ReadFile(store)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	// A project has no state until something uses it, so the default
	// project and the one named on the command line count too.
	projects, err := gcplocal.ListProjects(cfg.StateDir)
	if err != nil {
		return err
	}
	for _, p := range []string{cfg.DefaultProject, firebaseProject(args)} {
		if p != "" {
			projects = append(projects, p)
		}
	}
	data, err := firebaseConfig(existing, projects, time.Now())
	if err != nil {
		return fmt.Errorf("%s: %w", store, err)
	}
	if err := os.MkdirAll(filepath.Dir(store), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(store, data, 0o600); err != nil {
		return err
	}

	env := append(os.Environ(), "XDG_CONFIG_HOME="+xdg, "NO_UPDATE_NOTIFIER=1")
	env = append(env, firebaseEnv(rs.serviceURLs())...)
	env = append(env, proxyEnv(rs)...)
	return runChild(cmd, bin, args, env)
}

// firebaseEnv points firebase-tools at the running services.
func firebaseEnv(services map[string]string) []string {
	var env []string
	for variable, target := range firebaseEndpoints {
		service, path, _ := strings.Cut(target, "/")
		base, ok := services[service]
		if !ok {
			continue
		}
		if path != "" {
			base = strings.TrimSuffix(base, "/") + "/" + path
		}
		env = append(env, variable+"="+base)
	}
	sort.Strings(env)
	return env
}

// firebaseConfig returns firebase-tools' settings (its configstore file),
// keeping what else the CLI stored there (which APIs it found enabled):
// signed in, as the CLI insists on, though it never sends the token here.
// To http:// endpoints it sends iamcheck.OwnerToken instead, so deploys run
// as gcp-local:admin. If the CLI refreshes the token, gcp-local's token
// endpoint hands the refresh token back. The message of the day, fetched
// from the internet, counts as just fetched, so it isn't. Each project has
// firebaseAPIs cached as enabled.
func firebaseConfig(existing []byte, projects []string, now time.Time) ([]byte, error) {
	conf := map[string]any{}
	if len(existing) > 0 {
		if err := json.Unmarshal(existing, &conf); err != nil {
			return nil, err
		}
	}
	conf["user"] = map[string]any{"email": "gcp-local"}
	conf["tokens"] = map[string]any{
		"access_token": "gcp-local", "refresh_token": "gcp-local", "token_type": "Bearer",
		"expires_at": now.Add(24 * time.Hour).UnixMilli(),
		"scopes":     []string{"email", "openid", "https://www.googleapis.com/auth/cloudplatformprojects.readonly", "https://www.googleapis.com/auth/firebase", "https://www.googleapis.com/auth/cloud-platform"},
	}
	conf["usage"] = false
	motd, _ := conf["motd"].(map[string]any)
	if motd == nil {
		motd = map[string]any{}
	}
	motd["fetched"] = now.UnixMilli()
	conf["motd"] = motd
	cache, _ := conf["apiEnablementCache"].(map[string]any)
	if cache == nil {
		cache = map[string]any{}
	}
	var numbers []string
	for _, p := range projects {
		numbers = append(numbers, gcplocal.ProjectNumber(p))
	}
	for _, p := range append(projects, numbers...) {
		apis, _ := cache[p].(map[string]any)
		if apis == nil {
			apis = map[string]any{}
		}
		for _, api := range firebaseAPIs {
			apis[api] = true
		}
		cache[p] = apis
	}
	conf["apiEnablementCache"] = cache
	return json.MarshalIndent(conf, "", "  ")
}

// firebaseProject returns the project a firebase-tools command line names
// (--project P, --project=P, -P P), or "".
func firebaseProject(args []string) string {
	for i, a := range args {
		if a == "--" {
			break
		}
		if v, ok := strings.CutPrefix(a, "--project="); ok {
			return v
		}
		if (a == "--project" || a == "-P") && i+1 < len(args) {
			return args[i+1]
		}
	}
	return ""
}
