package logging

// Cloud Logging's naming and routing rules, as pure functions.

import (
	"net/url"
	"regexp"
	"strings"

	"cloud.google.com/go/logging/apiv2/loggingpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

var (
	logIDPattern    = regexp.MustCompile(`^[A-Za-z0-9/_.\-]{1,512}$`)
	sinkIDPattern   = regexp.MustCompile(`^[A-Za-z0-9_.\-]{1,100}$`)
	bucketIDPattern = regexp.MustCompile(`^[A-Za-z0-9_\-]{1,100}$`)
	metricPattern   = regexp.MustCompile(`^[A-Za-z0-9_.\-,+!*'()%/]{1,100}$`)
	locationPattern = regexp.MustCompile(`^(global|[a-z]+(-[a-z]+)*[0-9]*)$`)
)

// Built-in buckets and sinks every project has.
const (
	defaultID  = "_Default"
	requiredID = "_Required"
	allLogs    = "_AllLogs"
)

// requiredFilter is what the _Required sink routes: audit logs Cloud
// Logging always keeps.
const requiredFilter = `LOG_ID("cloudaudit.googleapis.com/activity") OR LOG_ID("externalaudit.googleapis.com/activity") OR ` +
	`LOG_ID("cloudaudit.googleapis.com/system_event") OR LOG_ID("externalaudit.googleapis.com/system_event") OR ` +
	`LOG_ID("cloudaudit.googleapis.com/access_transparency") OR LOG_ID("externalaudit.googleapis.com/access_transparency")`

// defaultFilter is what the _Default sink routes: everything else.
const defaultFilter = `NOT LOG_ID("cloudaudit.googleapis.com/activity") AND NOT LOG_ID("externalaudit.googleapis.com/activity") AND ` +
	`NOT LOG_ID("cloudaudit.googleapis.com/system_event") AND NOT LOG_ID("externalaudit.googleapis.com/system_event") AND ` +
	`NOT LOG_ID("cloudaudit.googleapis.com/access_transparency") AND NOT LOG_ID("externalaudit.googleapis.com/access_transparency")`

func bucketName(project, location, id string) string {
	return scopeName(project) + "/locations/" + location + "/buckets/" + id
}

// scopeName reconstructs the parent from its storage key.
func scopeName(key string) string {
	if strings.Contains(key, "/") {
		return key
	}
	return "projects/" + key
}

var numericID = regexp.MustCompile(`^[0-9]+$`)
var billingID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]*$`)

func parseScope(parent string) (string, error) {
	kind, id, _ := strings.Cut(parent, "/")
	switch kind {
	case "projects":
		return parseProject(parent)
	case "organizations", "folders":
		if numericID.MatchString(id) {
			return parent, nil
		}
	case "billingAccounts":
		if billingID.MatchString(id) {
			return parent, nil
		}
	}
	return "", status.Errorf(codes.InvalidArgument, "Invalid Logging parent %q.", parent)
}

func parseProject(parent string) (string, error) {
	p := strings.Split(parent, "/")
	if len(p) != 2 || p[0] != "projects" || gcplocal.ValidateProjectID(p[1]) != nil {
		return "", status.Errorf(codes.InvalidArgument, "Invalid resource %q: use projects/PROJECT_ID.", parent)
	}
	return p[1], nil
}

// parseChild reads projects/P/KIND/ID and checks the ID.
func parseChild(name, kind string, id *regexp.Regexp) (project, childID string, err error) {
	i := strings.Index(name, "/"+kind+"/")
	if i < 0 {
		return "", "", status.Errorf(codes.InvalidArgument, "Invalid name %q: use projects/PROJECT_ID/%s/ID.", name, kind)
	}
	parse := parseScope
	if kind == "metrics" {
		parse = parseProject
	}
	project, err = parse(name[:i])
	if err != nil {
		return "", "", err
	}
	childID = name[i+len(kind)+2:]
	if kind == "metrics" {
		if u, uerr := url.PathUnescape(childID); uerr == nil {
			childID = u
		}
	}
	if !id.MatchString(childID) {
		return "", "", status.Errorf(codes.InvalidArgument, "Invalid %s ID %q.", strings.TrimSuffix(kind, "s"), childID)
	}
	return project, childID, nil
}

// parseLogName reads projects/P/logs/ID; the ID is URL-encoded
// (run.googleapis.com%2Fstdout). It returns the project and decoded ID.
func parseLogName(name string) (project, id string, err error) {
	i := strings.Index(name, "/logs/")
	if i < 0 {
		return "", "", status.Errorf(codes.InvalidArgument, "Invalid log name %q: use projects/PROJECT_ID/logs/LOG_ID.", name)
	}
	if project, err = parseScope(name[:i]); err != nil {
		return "", "", err
	}
	id, uerr := url.PathUnescape(name[i+len("/logs/"):])
	if uerr != nil || !logIDPattern.MatchString(id) {
		return "", "", status.Errorf(codes.InvalidArgument, "Invalid log ID %q: use letters, digits, /, _, - and ., up to 512 characters.", name[i+len("/logs/"):])
	}
	return project, id, nil
}

// logName is the canonical form of a log's name, with the ID encoded.
func logName(project, id string) string {
	return scopeName(project) + "/logs/" + strings.ReplaceAll(url.PathEscape(id), "/", "%2F")
}

// parseBucketName reads projects/P/locations/L/buckets/B.
func parseBucketName(name string) (project, location, id string, err error) {
	p := strings.Split(name, "/")
	if len(p) != 6 || p[2] != "locations" || p[4] != "buckets" {
		return "", "", "", status.Errorf(codes.InvalidArgument, "Invalid bucket name %q: use projects/PROJECT_ID/locations/LOCATION/buckets/BUCKET_ID.", name)
	}
	if project, err = parseScope(p[0] + "/" + p[1]); err != nil {
		return "", "", "", err
	}
	if !locationPattern.MatchString(p[3]) || !bucketIDPattern.MatchString(p[5]) {
		return "", "", "", status.Errorf(codes.InvalidArgument, "Invalid bucket name %q.", name)
	}
	return project, p[3], p[5], nil
}

func parseLocationParent(parent string) (project, location string, err error) {
	p := strings.Split(parent, "/")
	if len(p) != 4 || p[2] != "locations" || !locationPattern.MatchString(p[3]) {
		return "", "", status.Errorf(codes.InvalidArgument, "Invalid parent %q: use projects/PROJECT_ID/locations/LOCATION.", parent)
	}
	project, err = parseScope(p[0] + "/" + p[1])
	return project, p[3], err
}

// destination is where a sink sends entries.
type destination struct {
	kind string // "bucket", "pubsub", "storage", "bigquery"
	name string // the bucket's resource name, topic, Cloud Storage bucket or dataset
}

// parseDestination reads a sink's destination.
func parseDestination(d string) (destination, error) {
	switch {
	case strings.HasPrefix(d, "logging.googleapis.com/"):
		name := strings.TrimPrefix(d, "logging.googleapis.com/")
		if _, _, _, err := parseBucketName(name); err == nil {
			return destination{kind: "bucket", name: name}, nil
		}
		if _, err := parseProject(name); err == nil {
			return destination{kind: "project", name: name}, nil
		}
	case strings.HasPrefix(d, "pubsub.googleapis.com/"):
		topic := strings.TrimPrefix(d, "pubsub.googleapis.com/")
		if p := strings.Split(topic, "/"); len(p) == 4 && p[0] == "projects" && p[2] == "topics" && p[3] != "" {
			return destination{kind: "pubsub", name: topic}, nil
		}
	case strings.HasPrefix(d, "storage.googleapis.com/"):
		if b := strings.TrimPrefix(d, "storage.googleapis.com/"); b != "" && !strings.Contains(b, "/") {
			return destination{kind: "storage", name: b}, nil
		}
	case strings.HasPrefix(d, "bigquery.googleapis.com/"):
		ds := strings.TrimPrefix(d, "bigquery.googleapis.com/")
		if p := strings.Split(ds, "/"); len(p) == 4 && p[0] == "projects" && p[2] == "datasets" && p[3] != "" {
			return destination{kind: "bigquery", name: ds}, nil
		}
	}
	return destination{}, status.Errorf(codes.InvalidArgument, "Invalid sink destination %q: use logging.googleapis.com/projects/P/locations/L/buckets/B, "+
		"pubsub.googleapis.com/projects/P/topics/T, storage.googleapis.com/BUCKET or bigquery.googleapis.com/projects/P/datasets/D.", d)
}

func scopeNumber(key string) string {
	if _, id, ok := strings.Cut(key, "/"); ok {
		return id
	}
	return gcplocal.ProjectNumber(key)
}

// writerIdentity is the account a sink writes as: none for a log bucket in
// its own project, otherwise the project's Logging service agent.
func writerIdentity(project string, d destination) string {
	if d.kind == "bucket" && strings.HasPrefix(d.name, scopeName(project)+"/") {
		return ""
	}
	return "serviceAccount:service-" + scopeNumber(project) + "@gcp-sa-logging.iam.gserviceaccount.com"
}

// storageObjectName is where a Cloud Storage sink writes an entry: one file
// per log and hour, as Cloud Logging names them.
func storageObjectName(id string, e *loggingpb.LogEntry) string {
	t := e.GetTimestamp().AsTime().UTC()
	return id + "/" + t.Format("2006/01/02") + "/" + t.Format("15") + ":00:00_" + t.Format("15") + ":59:59_S0.json"
}

// monitoredResources are the resource types gcp-local's services log
// against, and global.
var monitoredResources = []struct{ typ, name string }{
	{"global", "Global"},
	{"cloud_run_revision", "Cloud Run Revision"},
	{"cloud_run_job", "Cloud Run Job"},
	{"cloud_function", "Cloud Function"},
	{"gcs_bucket", "GCS Bucket"},
	{"pubsub_topic", "Cloud Pub/Sub Topic"},
	{"cloud_tasks_queue", "Cloud Tasks Queue"},
	{"cloud_scheduler_job", "Cloud Scheduler Job"},
	{"http_load_balancer", "Cloud HTTP Load Balancer"},
}

func sinkIdentity(key string, sink *loggingpb.LogSink, unique bool, previous string) string {
	d, _ := parseDestination(sink.Destination)
	shared := writerIdentity(key, d)
	if shared == "" {
		return ""
	}
	if strings.Contains(previous, "@gcp-sa-logging.") && previous != writerIdentity(key, destination{}) {
		return previous
	}
	if !unique {
		return shared
	}
	return "serviceAccount:service-" + scopeNumber(key) + "-" + randomID() + "@gcp-sa-logging.iam.gserviceaccount.com"
}
