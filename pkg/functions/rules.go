package functions

// Pure rules of the Cloud Functions API, kept free of I/O so they can be
// unit-tested.

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"local-stack/pkg/firestore"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"cloud.google.com/go/functions/apiv2/functionspb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"local-stack/pkg/localstack"
)

// functionName is a parsed "projects/{project}/locations/{location}/functions/{id}".
type functionName struct{ Project, Location, ID string }

func (n functionName) String() string {
	return "projects/" + n.Project + "/locations/" + n.Location + "/functions/" + n.ID
}

func (n functionName) parent() string {
	return "projects/" + n.Project + "/locations/" + n.Location
}

var (
	functionIDPattern = regexp.MustCompile(`^[a-z][a-z0-9-]{0,61}[a-z0-9]$|^[a-z]$`)
	locationPattern   = regexp.MustCompile(`^[a-z]+-[a-z]+[0-9]+$`)
	runtimePattern    = regexp.MustCompile(`^(nodejs|python|go|java|ruby|dotnet|php)[0-9]+$`)
)

// parseParent reads "projects/{project}/locations/{location}".
func parseParent(parent string) (project, location string, err error) {
	parts := strings.Split(parent, "/")
	if len(parts) != 4 || parts[0] != "projects" || parts[2] != "locations" {
		return "", "", status.Errorf(codes.InvalidArgument, "Invalid parent %q: use projects/PROJECT_ID/locations/REGION.", parent)
	}
	if localstack.ValidateProjectID(parts[1]) != nil {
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
		return functionName{}, status.Errorf(codes.InvalidArgument, "Invalid function ID %q: use up to 63 lowercase letters, digits and hyphens, starting with a letter and not ending with a hyphen.", id)
	}
	return functionName{project, location, id}, nil
}

// ---- Validation and defaults ----

// pubsubEvent is the event type of Pub/Sub triggers.
const pubsubEvent = "google.cloud.pubsub.topic.v1.messagePublished"

// storageEvents maps Cloud Storage trigger event types to the notification
// event they come from.
var storageEvents = map[string]string{
	"google.cloud.storage.object.v1.finalized":       "OBJECT_FINALIZE",
	"google.cloud.storage.object.v1.deleted":         "OBJECT_DELETE",
	"google.cloud.storage.object.v1.archived":        "OBJECT_ARCHIVE",
	"google.cloud.storage.object.v1.metadataUpdated": "OBJECT_METADATA_UPDATE",
}

// firestoreEvents are the Firestore event types functions can take, as
// Eventarc names them; the emulator delivers them itself.
var firestoreEvents = func() map[string]bool {
	m := map[string]bool{}
	for _, t := range []string{"created", "updated", "deleted", "written"} {
		m["google.cloud.firestore.document.v1."+t] = true
		m["google.cloud.firestore.document.v1."+t+".withAuthContext"] = true
	}
	return m
}()

// firestoreTrigger reads a Firestore trigger's filters: database and
// document (exact, or a pattern with the match-path-pattern operator), and
// optionally namespace.
func firestoreTrigger(et *functionspb.EventTrigger) (firestore.Trigger, error) {
	t := firestore.Trigger{EventType: et.GetEventType()}
	for _, f := range et.GetEventFilters() {
		switch {
		case f.Attribute == "database" && f.Operator == "":
			t.Database = f.Value
		case f.Attribute == "namespace" && f.Operator == "":
			t.Namespace = f.Value
		case f.Attribute == "document" && (f.Operator == "" || f.Operator == "match-path-pattern"):
			t.Document, t.Pattern = f.Value, f.Operator != ""
		default:
			return t, status.Errorf(codes.InvalidArgument, "A Firestore trigger takes the event filters database, document (exact, or with the match-path-pattern operator) and namespace, not %s.", f.Attribute)
		}
	}
	if t.Database == "" || t.Document == "" {
		return t, status.Error(codes.InvalidArgument, "A Firestore trigger needs the event filters database and document.")
	}
	return t, nil
}

// storageEventTypes is the inverse of storageEvents.
var storageEventTypes = func() map[string]string {
	m := map[string]string{}
	for k, v := range storageEvents {
		m[v] = k
	}
	return m
}()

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

// validateFunction checks what local-stack needs to build and run a function.
func validateFunction(f *functionspb.Function) error {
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
		return status.Error(codes.Unimplemented, "local-stack only builds functions from a Cloud Storage source (storage_source).")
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
				return status.Error(codes.Unimplemented, "local-stack doesn't emulate event filters on Pub/Sub triggers.")
			}
		case firestoreEvents[et.EventType]:
			if _, err := firestoreTrigger(et); err != nil {
				return err
			}
		default:
			return status.Errorf(codes.Unimplemented, "local-stack delivers Pub/Sub, Cloud Storage and Firestore events, not %s.", et.EventType)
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
	return localstack.ProjectNumber(project) + "-compute@developer.gserviceaccount.com"
}

// fillDefaults sets the fields Cloud Functions fills in for a deployed
// function. baseURL is the functions port's URL; rev numbers the revision.
func fillDefaults(f *functionspb.Function, n functionName, baseURL string, rev int, now time.Time) {
	f.Name = n.String()
	f.Environment = functionspb.Environment_GEN_2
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
	sc.Service = n.parent() + "/services/" + n.ID
	sc.Uri = functionURL(baseURL, n)
	sc.Revision = fmt.Sprintf("%s-%05d-lcl", n.ID, rev)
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
// local-stack-fn/<state key>/<project>/<region>/<function>:<build>. The state
// key keeps two local-stack homes (two test runs, say) from sharing images.
// Each part has its own path segment, so imagePrefix can pick out one
// project's images (project IDs can't contain "/").
func imageName(stateKey string, n functionName, build string) string {
	return imagePrefix(stateKey, n.Project) + n.Location + "/" + n.ID + ":" + build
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

const imageRepo = "local-stack-fn"

// containerName is the running container of a function.
func containerName(stateKey string, n functionName) string {
	return "local-stack-fn-" + stateKey + "-" + n.Project + "-" + n.Location + "-" + n.ID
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

// ---- Events ----

// storageCloudEvent turns the push of a Cloud Storage notification into the
// CloudEvent Eventarc delivers for a storage trigger: ce-* headers, and the
// object resource (the notification's payload) as the data.
func storageCloudEvent(pushBody []byte) (map[string]string, []byte, error) {
	var push struct {
		Message struct {
			Data        []byte            `json:"data"`
			Attributes  map[string]string `json:"attributes"`
			MessageID   string            `json:"messageId"`
			PublishTime string            `json:"publishTime"`
		} `json:"message"`
	}
	if err := json.Unmarshal(pushBody, &push); err != nil || push.Message.MessageID == "" {
		return nil, nil, fmt.Errorf("not a Pub/Sub push request")
	}
	a := push.Message.Attributes
	eventType, ok := storageEventTypes[a["eventType"]]
	if !ok || a["bucketId"] == "" {
		return nil, nil, fmt.Errorf("not a Cloud Storage notification")
	}
	t := a["eventTime"]
	if t == "" {
		t = push.Message.PublishTime
	}
	headers := map[string]string{
		"Ce-Specversion": "1.0",
		"Ce-Id":          push.Message.MessageID,
		"Ce-Source":      "//storage.googleapis.com/projects/_/buckets/" + a["bucketId"],
		"Ce-Type":        eventType,
		"Ce-Subject":     "objects/" + a["objectId"],
		"Ce-Time":        t,
		"Content-Type":   "application/json",
	}
	return headers, push.Message.Data, nil
}

// cloudEvent turns a Pub/Sub push request body into the CloudEvent Eventarc
// delivers for google.cloud.pubsub.topic.v1.messagePublished, in binary mode:
// ce-* headers, and the push body (message and subscription) as the data.
func cloudEvent(pushBody []byte, topic string) (map[string]string, []byte, error) {
	var push struct {
		Message struct {
			MessageID   string `json:"messageId"`
			PublishTime string `json:"publishTime"`
		} `json:"message"`
		Subscription string `json:"subscription"`
	}
	if err := json.Unmarshal(pushBody, &push); err != nil || push.Message.MessageID == "" {
		return nil, nil, fmt.Errorf("not a Pub/Sub push request")
	}
	headers := map[string]string{
		"Ce-Specversion": "1.0",
		"Ce-Id":          push.Message.MessageID,
		"Ce-Source":      "//pubsub.googleapis.com/" + topic,
		"Ce-Type":        pubsubEvent,
		"Ce-Time":        push.Message.PublishTime,
		"Content-Type":   "application/json",
	}
	return headers, pushBody, nil
}
