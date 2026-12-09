package functions

// Pure rules of the Cloud Functions API, kept free of I/O so they can be
// unit-tested.

import (
	"archive/zip"
	"bytes"
	"fmt"
	"github.com/6cclab/stackyard/pkg/gcp/events"
	"github.com/6cclab/stackyard/pkg/gcp/firestore"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"cloud.google.com/go/functions/apiv2/functionspb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

// functionName is a parsed "projects/{project}/locations/{location}/functions/{id}".
type functionName struct{ Project, Location, ID string }

func (n functionName) String() string {
	return "projects/" + n.Project + "/locations/" + n.Location + "/functions/" + n.ID
}

func (n functionName) parent() string {
	return "projects/" + n.Project + "/locations/" + n.Location
}

// serviceID is the function's Cloud Run service name, as Google derives it:
// lowercase, with underscores as hyphens (Function_1 runs as function-1).
// Image, container, revision and trigger names use it, since they can't
// hold capitals.
func (n functionName) serviceID() string {
	return strings.ToLower(strings.ReplaceAll(n.ID, "_", "-"))
}

var (
	functionIDPattern = regexp.MustCompile(`^[A-Za-z]([A-Za-z0-9_-]{0,61}[A-Za-z0-9])?$`)
	locationPattern   = regexp.MustCompile(`^[a-z]+-[a-z]+[0-9]+$`)
	runtimePattern    = regexp.MustCompile(`^(nodejs|python|go|java|ruby|dotnet|php)[0-9]+$`)
)

// parseParent reads "projects/{project}/locations/{location}".
func parseParent(parent string) (project, location string, err error) {
	parts := strings.Split(parent, "/")
	if len(parts) != 4 || parts[0] != "projects" || parts[2] != "locations" {
		return "", "", status.Errorf(codes.InvalidArgument, "Invalid parent %q: use projects/PROJECT_ID/locations/REGION.", parent)
	}
	if gcplocal.ValidateProjectID(parts[1]) != nil {
		return "", "", status.Errorf(codes.InvalidArgument, "Invalid project ID in %q.", parent)
	}
	if !locationPattern.MatchString(parts[3]) {
		return "", "", status.Errorf(codes.InvalidArgument, "Invalid region %q: use a region such as europe-west1.", parts[3])
	}
	return parts[1], parts[3], nil
}

func parseFunctionName(name string) (functionName, error) {
	i := strings.LastIndex(name, "/functions/")
	if i < 0 {
		return functionName{}, status.Errorf(codes.InvalidArgument, "Invalid function name %q: use projects/PROJECT_ID/locations/REGION/functions/FUNCTION_ID.", name)
	}
	project, location, err := parseParent(name[:i])
	if err != nil {
		return functionName{}, err
	}
	id := name[i+len("/functions/"):]
	if !functionIDPattern.MatchString(id) {
		return functionName{}, status.Errorf(codes.InvalidArgument, "Invalid function ID %q: use up to 63 letters, digits, hyphens and underscores, starting with a letter and ending with a letter or digit.", id)
	}
	return functionName{project, location, id}, nil
}

// ---- Validation and defaults ----

// pubsubEvent is the event type of Pub/Sub triggers.
const pubsubEvent = events.PubSubPublished

// storageEvents maps Cloud Storage trigger event types to the notification
// event they come from.
var storageEvents = events.StorageNotifications

// firestoreTrigger reads a Firestore trigger's filters, and whether failed
// events are retried.
func firestoreTrigger(et *functionspb.EventTrigger) (firestore.Trigger, error) {
	var filters []firestore.Filter
	for _, f := range et.GetEventFilters() {
		filters = append(filters, firestore.Filter{Attribute: f.Attribute, Value: f.Value, Operator: f.Operator})
	}
	t, err := firestore.NewTrigger(et.GetEventType(), filters)
	t.Retry = et.GetRetryPolicy() == functionspb.EventTrigger_RETRY_POLICY_RETRY
	return t, err
}

// triggerBucket returns a Cloud Storage trigger's bucket (its "bucket"
// event filter), or "" for other triggers.
func triggerBucket(et *functionspb.EventTrigger) string {
	if _, ok := storageEvents[et.GetEventType()]; !ok {
		return ""
	}
	for _, f := range et.EventFilters {
		if f.Attribute == "bucket" {
			return f.Value
		}
	}
	return ""
}

// validateFunction checks what gcp-local needs to build and run a function.
func validateFunction(f *functionspb.Function) error {
	if _, _, err := functionLimits(f.GetServiceConfig()); err != nil {
		return err
	}
	bc := f.GetBuildConfig()
	if bc == nil {
		return status.Error(codes.InvalidArgument, "The function needs a build_config with a runtime, an entry point and a source.")
	}
	if !runtimePattern.MatchString(bc.Runtime) {
		return status.Errorf(codes.InvalidArgument, "Invalid runtime %q: use a runtime ID such as nodejs22, python312 or go125.", bc.Runtime)
	}
	if bc.EntryPoint == "" {
		return status.Error(codes.InvalidArgument, "The function needs build_config.entry_point: the name of the function to run.")
	}
	src := bc.GetSource()
	switch {
	case src.GetStorageSource() != nil:
		if src.GetStorageSource().Bucket == "" || src.GetStorageSource().Object == "" {
			return status.Error(codes.InvalidArgument, "build_config.source.storage_source needs a bucket and an object.")
		}
	case src.GetRepoSource() != nil, src.GetGitUri() != "":
		return status.Error(codes.Unimplemented, "gcp-local only builds functions from a Cloud Storage source (storage_source).")
	default:
		return status.Error(codes.InvalidArgument, "The function needs build_config.source.storage_source: the zip archive of its code.")
	}
	if et := f.GetEventTrigger(); et != nil {
		_, isStorage := storageEvents[et.EventType]
		switch {
		case isStorage:
			if len(et.EventFilters) != 1 || et.EventFilters[0].Attribute != "bucket" || et.EventFilters[0].Operator != "" || et.EventFilters[0].Value == "" {
				return status.Error(codes.InvalidArgument, "A Cloud Storage trigger takes exactly one event filter: attribute bucket, set to the bucket's name.")
			}
		case et.EventType == pubsubEvent:
			if len(et.EventFilters) > 0 {
				return status.Error(codes.Unimplemented, "gcp-local doesn't emulate event filters on Pub/Sub triggers.")
			}
		case firestore.EventType(et.EventType):
			if _, err := firestoreTrigger(et); err != nil {
				return err
			}
		default:
			return status.Errorf(codes.Unimplemented, "gcp-local delivers Pub/Sub, Cloud Storage and Firestore events, not %s.", et.EventType)
		}
		if et.PubsubTopic != "" {
			if _, err := parseTopic(et.PubsubTopic); err != nil {
				return err
			}
		}
	}
	return nil
}

func parseTopic(topic string) (string, error) {
	parts := strings.Split(topic, "/")
	if len(parts) != 4 || parts[0] != "projects" || parts[2] != "topics" {
		return "", status.Errorf(codes.InvalidArgument, "Invalid event_trigger.pubsub_topic %q: use projects/PROJECT_ID/topics/TOPIC_ID.", topic)
	}
	return parts[1], nil
}

// computeServiceAccount is the default service account functions run as.
func computeServiceAccount(project string) string {
	return gcplocal.ProjectNumber(project) + "-compute@developer.gserviceaccount.com"
}

// fillDefaults sets the fields Cloud Functions fills in for a deployed
// function. baseURL is the functions port's URL; rev numbers the revision.
func fillDefaults(f *functionspb.Function, n functionName, baseURL string, rev int, now time.Time) {
	f.Name = n.String()
	if f.Environment != functionspb.Environment_GEN_1 {
		f.Environment = functionspb.Environment_GEN_2
	}
	f.UpdateTime = timestampOf(now)
	if f.CreateTime == nil {
		f.CreateTime = timestampOf(now)
	}
	bc := f.BuildConfig
	if bc.DockerRepository == "" {
		bc.DockerRepository = n.parent() + "/repositories/gcf-artifacts"
	}
	bc.DockerRegistry = functionspb.BuildConfig_ARTIFACT_REGISTRY
	if bc.ServiceAccount == "" {
		bc.ServiceAccount = "projects/" + n.Project + "/serviceAccounts/" + computeServiceAccount(n.Project)
	}
	if bc.RuntimeUpdatePolicy == nil {
		bc.RuntimeUpdatePolicy = &functionspb.BuildConfig_AutomaticUpdatePolicy{AutomaticUpdatePolicy: &functionspb.AutomaticUpdatePolicy{}}
	}

	if f.ServiceConfig == nil {
		f.ServiceConfig = &functionspb.ServiceConfig{}
	}
	sc := f.ServiceConfig
	sc.Service = n.parent() + "/services/" + n.serviceID()
	sc.Uri = functionURL(baseURL, n)
	sc.Revision = fmt.Sprintf("%s-%05d-lcl", n.serviceID(), rev)
	if sc.TimeoutSeconds == 0 {
		sc.TimeoutSeconds = 60
	}
	if sc.AvailableMemory == "" {
		sc.AvailableMemory = "256M"
	}
	if sc.AvailableCpu == "" {
		sc.AvailableCpu = "0.1666"
	}
	if sc.MaxInstanceCount == 0 {
		sc.MaxInstanceCount = 100
	}
	if sc.MaxInstanceRequestConcurrency == 0 {
		sc.MaxInstanceRequestConcurrency = 1
	}
	if sc.IngressSettings == functionspb.ServiceConfig_INGRESS_SETTINGS_UNSPECIFIED {
		sc.IngressSettings = functionspb.ServiceConfig_ALLOW_ALL
	}
	if sc.ServiceAccountEmail == "" {
		sc.ServiceAccountEmail = computeServiceAccount(n.Project)
	}
	sc.AllTrafficOnLatestRevision = true
	f.Url = sc.Uri
}

// functionURL is where a function answers: the functions port, then
// /{project}/{region}/{function}.
func functionURL(baseURL string, n functionName) string {
	return strings.TrimSuffix(baseURL, "/") + "/" + n.Project + "/" + n.Location + "/" + n.ID
}

// signatureType is the Functions Framework signature a function is built
// with: event-triggered functions take CloudEvents.
func signatureType(f *functionspb.Function) string {
	if f.GetEventTrigger() != nil {
		if f.Environment == functionspb.Environment_GEN_1 {
			return "event"
		}
		return "cloudevent"
	}
	return "http"
}

// buildEnv is the environment Google's buildpacks read to build a function.
func buildEnv(f *functionspb.Function) map[string]string {
	env := map[string]string{}
	for k, v := range f.BuildConfig.EnvironmentVariables {
		env[k] = v
	}
	env["GOOGLE_FUNCTION_TARGET"] = f.BuildConfig.EntryPoint
	env["GOOGLE_FUNCTION_SIGNATURE_TYPE"] = signatureType(f)
	env["GOOGLE_RUNTIME"] = f.BuildConfig.Runtime
	return env
}

// needsRebuild reports whether an update changes what's built.
func needsRebuild(old, next *functionspb.Function) bool {
	a, b := old.GetBuildConfig(), next.GetBuildConfig()
	return a.GetRuntime() != b.GetRuntime() || a.GetEntryPoint() != b.GetEntryPoint() ||
		!sameMap(a.GetEnvironmentVariables(), b.GetEnvironmentVariables()) ||
		a.GetSource().GetStorageSource().GetBucket() != b.GetSource().GetStorageSource().GetBucket() ||
		a.GetSource().GetStorageSource().GetObject() != b.GetSource().GetStorageSource().GetObject() ||
		a.GetSource().GetStorageSource().GetGeneration() != b.GetSource().GetStorageSource().GetGeneration() ||
		signatureType(old) != signatureType(next)
}

func sameMap(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if bv, ok := b[k]; !ok || bv != v {
			return false
		}
	}
	return true
}

// ---- Containers ----

// imageName is the Docker image of one build of a function:
// gcp-local-fn/<state key>/<project>/<region>/<function>:<build>. The state
// key keeps two gcp-local homes (two test runs, say) from sharing images.
// Each part has its own path segment, so imagePrefix can pick out one
// project's images (project IDs can't contain "/").
func imageName(stateKey string, n functionName, build string) string {
	return imagePrefix(stateKey, n.Project) + n.Location + "/" + n.serviceID() + ":" + build
}

// imagePrefix starts the names of a project's function images, or of every
// project's when project is "".
func imagePrefix(stateKey, project string) string {
	p := imageRepo + "/" + stateKey + "/"
	if project != "" {
		p += project + "/"
	}
	return p
}

const imageRepo = "gcp-local-fn"

// containerName is the running container of a function.
func containerName(stateKey string, n functionName) string {
	return "gcp-local-fn-" + stateKey + "-" + n.Project + "-" + n.Location + "-" + n.serviceID()
}

// ---- Source archives ----

// maxSourceBytes caps an unzipped function source.
const maxSourceBytes = 512 << 20

// unzip extracts a source archive into dir, refusing entries that would
// land outside it.
func unzip(data []byte, dir string) error {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return fmt.Errorf("not a zip archive: %w", err)
	}
	var total int64
	root := filepath.Clean(dir) + string(os.PathSeparator)
	for _, zf := range zr.File {
		path := filepath.Join(dir, zf.Name)
		if !strings.HasPrefix(path, root) {
			return fmt.Errorf("an entry is outside the archive's root: %q", zf.Name)
		}
		if zf.FileInfo().IsDir() {
			if err := os.MkdirAll(path, 0o755); err != nil {
				return err
			}
			continue
		}
		if !zf.Mode().IsRegular() {
			continue // symlinks and devices: skipped
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		rc, err := zf.Open()
		if err != nil {
			return err
		}
		out, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, zf.Mode().Perm()|0o600)
		if err != nil {
			rc.Close()
			return err
		}
		n, err := io.Copy(out, io.LimitReader(rc, maxSourceBytes-total+1))
		rc.Close()
		out.Close()
		if err != nil {
			return err
		}
		if total += n; total > maxSourceBytes {
			return fmt.Errorf("unzipped, it's larger than %d MB", maxSourceBytes>>20)
		}
	}
	return nil
}
