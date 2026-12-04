// Package dashboard serves a read-only view of local-stack's state, per
// project: buckets and objects, topics and subscriptions with their backlogs,
// secrets (never their values), service accounts, functions with their
// build logs, Cloud Run services, and Firestore databases. It's served on the gateway port under /_local-stack/.
package dashboard

import (
	"context"
	"embed"
	"fmt"
	"html/template"
	"io"
	"local-stack/pkg/artifactregistry"
	"local-stack/pkg/bigtable"
	"local-stack/pkg/cloudsql"
	"local-stack/pkg/compute"
	"local-stack/pkg/datastore"
	"local-stack/pkg/scheduler"
	"local-stack/pkg/tasks"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"cloud.google.com/go/functions/apiv2/functionspb"
	"cloud.google.com/go/iam/admin/apiv1/adminpb"
	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	"cloud.google.com/go/run/apiv2/runpb"
	"cloud.google.com/go/secretmanager/apiv1/secretmanagerpb"

	"local-stack/pkg/dns"
	"local-stack/pkg/eventarc"
	"local-stack/pkg/firestore"
	"local-stack/pkg/functions"
	"local-stack/pkg/iam"
	"local-stack/pkg/kms"
	"local-stack/pkg/localstack"
	"local-stack/pkg/logging"
	"local-stack/pkg/monitoring"
	"local-stack/pkg/pubsub"
	"local-stack/pkg/redis"
	"local-stack/pkg/run"
	"local-stack/pkg/secretmanager"
	"local-stack/pkg/spanner"
	"local-stack/pkg/storage"
)

// Prefix is where the dashboard is served.
const Prefix = "/_local-stack/"

// maxObjects caps a bucket page's listing.
const maxObjects = 1000

//go:embed templates/*.html
var templateFS embed.FS

var templates = template.Must(template.New("").Funcs(template.FuncMap{
	"bytes": humanBytes,
	"when":  func(t time.Time) string { return t.Local().Format("2006-01-02 15:04:05") },
	"last":  func(name string) string { return name[strings.LastIndex(name, "/")+1:] },
	// taskLog links to a Cloud Run job task's output.
	"taskLog": func(task string) string { return Prefix + "task-log?task=" + url.QueryEscape(task) },
	// logsFor links to a log's newest entries.
	"logsFor": func(project, id string) string {
		return Prefix + "projects/" + project + "/logs?filter=" + url.QueryEscape(`log_id("`+id+`")`)
	},
}).ParseFS(templateFS, "templates/*.html"))

// Dashboard reads the services directly. A nil service is shown as not running.
type Dashboard struct {
	StateDir       string
	DefaultProject string
	// StorageURL is the Cloud Storage port's URL, for download links.
	StorageURL string

	Storage   *storage.Service
	PubSub    *pubsub.Service
	Secrets   *secretmanager.Service
	IAM       *iam.Service
	Functions *functions.Service
	Run       *run.Service
	Firestore *firestore.Service
	Bigtable  *bigtable.Service
	Datastore *datastore.Service
	Compute   *compute.Service
	Tasks     *tasks.Service
	Scheduler *scheduler.Service
	KMS       *kms.Service
	// ArtifactRegistry lists repositories; RegistryHost is where its
	// registry listens, for push addresses.
	ArtifactRegistry *artifactregistry.Service
	Eventarc         *eventarc.Service
	Logging          *logging.Service
	Monitoring       *monitoring.Service
	DNS              *dns.Service
	Redis            *redis.Service
	CloudSQL         *cloudsql.Service
	Spanner          *spanner.Service
	RegistryHost     func() string
}

// Mount serves the dashboard under Prefix, redirects "/" to it, and passes
// everything else to next.
func (d *Dashboard) Mount(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/" && r.Method == http.MethodGet:
			http.Redirect(w, r, Prefix, http.StatusFound)
		case strings.HasPrefix(r.URL.Path, Prefix):
			d.ServeHTTP(w, r)
		default:
			next.ServeHTTP(w, r)
		}
	})
}

func (d *Dashboard) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "The dashboard is read-only.", http.StatusMethodNotAllowed)
		return
	}
	path := strings.TrimPrefix(r.URL.Path, Prefix)
	parts := strings.Split(path, "/")
	switch {
	case path == "":
		http.Redirect(w, r, Prefix+"projects/"+d.DefaultProject, http.StatusFound)
	case path == "build-log":
		d.serveBuildLog(w, r.URL.Query().Get("function"))
	case path == "task-log":
		d.serveTaskLog(w, r.URL.Query().Get("task"))
	case len(parts) == 2 && parts[0] == "projects":
		d.serveProject(w, parts[1])
	case len(parts) == 3 && parts[0] == "projects" && parts[2] == "logs":
		d.serveLogs(w, parts[1], r.URL.Query().Get("filter"))
	case len(parts) == 4 && parts[0] == "projects" && parts[2] == "buckets":
		d.serveBucket(w, parts[1], parts[3])
	default:
		http.NotFound(w, r)
	}
}

// ---- Project page ----

type projectPage struct {
	Project   string
	Projects  []string
	Buckets   section[bucketRow]
	Topics    section[*pubsubpb.Topic]
	Subs      section[subRow]
	Secrets   section[secretRow]
	Accounts  section[accountRow]
	Functions section[functionRow]
	Services  section[serviceRow]
	RunJobs   section[run.JobSummary]
	Firestore firestoreSection
	Bigtable  bigtableSection
	Datastore datastoreSection
	LBs       section[compute.Summary]
	Queues    section[tasks.QueueSummary]
	Jobs      section[scheduler.JobSummary]
	Keys      section[kms.KeySummary]
	Repos     section[artifactregistry.RepositorySummary]
	Triggers  section[eventarc.TriggerSummary]
	Logs      section[logging.LogSummary]
	Metrics   section[monitoring.MetricSummary]
	Alerting  monitoring.ConfigCounts
	Zones     section[dns.ZoneSummary]
	Instances section[redis.InstanceSummary]
	SQL       section[cloudsql.InstanceSummary]
	Spanner   section[spanner.InstanceSummary]
}

type serviceRow struct {
	ID, Location, State, URL, Image, Message string
	Running                                  bool
}

// section is one service's part of a page.
// firestoreSection is the emulator's state and the project's databases.
type firestoreSection struct {
	section[firestore.DatabaseSummary]
	State, Error string
}

// bigtableSection is the emulator's state and the project's instances.
type bigtableSection struct {
	section[bigtable.InstanceSummary]
	State, Error string
}

// datastoreSection is the emulator's state and the project's kinds.
type datastoreSection struct {
	Running      bool
	Err          string
	State, Error string
	Kinds        []string
}

type section[T any] struct {
	Running bool   // the service is running
	Err     string // reading it failed
	Rows    []T
}

type bucketRow struct {
	Name, Location string
	Objects        int
	Bytes          int64
}

type subRow struct {
	Name, Topic, Push string
	Backlog           pubsub.Backlog
}

type secretRow struct {
	Name     string
	Versions int
	Latest   string // the newest version's number and state
}

type accountRow struct {
	Email, DisplayName string
	Disabled           bool
	Keys               int
}

type functionRow struct {
	ID, Location, State, URL, Runtime, EntryPoint, Trigger, Message string
	Running                                                         bool
	BuildLog                                                        string // link, or ""
}

func (d *Dashboard) serveProject(w http.ResponseWriter, project string) {
	if localstack.ValidateProjectID(project) != nil {
		http.Error(w, fmt.Sprintf("%q isn't a valid project ID.", project), http.StatusNotFound)
		return
	}
	ctx := context.Background()
	p := projectPage{Project: project}
	p.Projects, _ = localstack.ListProjects(d.StateDir)
	if !contains(p.Projects, project) {
		p.Projects = append(p.Projects, project)
		sort.Strings(p.Projects)
	}

	if d.Storage != nil {
		p.Buckets.Running = true
		buckets, err := d.Storage.ListBuckets(project)
		p.Buckets.Err = errText(err)
		for _, b := range buckets {
			row := bucketRow{Name: b.Name, Location: b.Location}
			objects, _ := d.Storage.ListObjects(b.Name, "", false)
			for _, o := range objects {
				row.Objects++
				row.Bytes += o.Size
			}
			p.Buckets.Rows = append(p.Buckets.Rows, row)
		}
	}

	if d.PubSub != nil {
		p.Topics.Running, p.Subs.Running = true, true
		topics, err := d.PubSub.ListTopics(ctx, &pubsubpb.ListTopicsRequest{Project: "projects/" + project})
		p.Topics.Err = errText(err)
		p.Topics.Rows = topics.GetTopics()
		subs, err := d.PubSub.ListSubscriptions(ctx, &pubsubpb.ListSubscriptionsRequest{Project: "projects/" + project})
		backlogs, err2 := d.PubSub.Backlogs(project)
		p.Subs.Err = errText(firstErr(err, err2))
		for _, s := range subs.GetSubscriptions() {
			p.Subs.Rows = append(p.Subs.Rows, subRow{Name: s.Name, Topic: s.Topic, Push: s.GetPushConfig().GetPushEndpoint(), Backlog: backlogs[s.Name]})
		}
	}

	if d.Secrets != nil {
		p.Secrets.Running = true
		secrets, err := d.Secrets.ListSecrets(ctx, &secretmanagerpb.ListSecretsRequest{Parent: "projects/" + project})
		p.Secrets.Err = errText(err)
		for _, s := range secrets.GetSecrets() {
			row := secretRow{Name: s.Name}
			versions, _ := d.Secrets.ListSecretVersions(ctx, &secretmanagerpb.ListSecretVersionsRequest{Parent: s.Name})
			row.Versions = len(versions.GetVersions())
			if latest := newest(versions.GetVersions()); latest != nil {
				row.Latest = fmt.Sprintf("%s (%s)", latest.Name[strings.LastIndex(latest.Name, "/")+1:], strings.ToLower(latest.State.String()))
			}
			p.Secrets.Rows = append(p.Secrets.Rows, row)
		}
	}

	if d.IAM != nil {
		p.Accounts.Running = true
		accounts, err := d.IAM.ListServiceAccounts(ctx, &adminpb.ListServiceAccountsRequest{Name: "projects/" + project})
		p.Accounts.Err = errText(err)
		for _, a := range accounts.GetAccounts() {
			keys, _ := d.IAM.ListServiceAccountKeys(ctx, &adminpb.ListServiceAccountKeysRequest{Name: a.Name, KeyTypes: []adminpb.ListServiceAccountKeysRequest_KeyType{adminpb.ListServiceAccountKeysRequest_USER_MANAGED}})
			p.Accounts.Rows = append(p.Accounts.Rows, accountRow{Email: a.Email, DisplayName: a.DisplayName, Disabled: a.Disabled, Keys: len(keys.GetKeys())})
		}
	}

	if d.Functions != nil {
		p.Functions.Running = true
		sums, err := d.Functions.Summaries(project)
		p.Functions.Err = errText(err)
		for _, s := range sums {
			f := s.Function
			parts := strings.Split(f.Name, "/")
			row := functionRow{
				ID: parts[len(parts)-1], Location: parts[3], State: strings.ToLower(f.State.String()),
				Runtime: f.GetBuildConfig().GetRuntime(), EntryPoint: f.GetBuildConfig().GetEntryPoint(),
				Trigger: triggerText(f.GetEventTrigger()), Running: s.Running,
			}
			if f.State == functionspb.Function_ACTIVE {
				row.URL = f.Url
			}
			if len(f.StateMessages) > 0 {
				row.Message = f.StateMessages[0].Message
			}
			if s.BuildLog != "" {
				row.BuildLog = Prefix + "build-log?function=" + url.QueryEscape(f.Name)
			}
			p.Functions.Rows = append(p.Functions.Rows, row)
		}
	}
	if d.Firestore != nil {
		p.Firestore.Running = true
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		sum, err := d.Firestore.Summary(ctx, project)
		cancel()
		p.Firestore.Err = errText(err)
		p.Firestore.State, p.Firestore.Error, p.Firestore.Rows = sum.State, sum.Error, sum.Databases
	}
	if d.Bigtable != nil {
		p.Bigtable.Running = true
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		sum, err := d.Bigtable.Summary(ctx, project)
		cancel()
		p.Bigtable.Err = errText(err)
		p.Bigtable.State, p.Bigtable.Error, p.Bigtable.Rows = sum.State, sum.Error, sum.Instances
	}
	if d.Datastore != nil {
		p.Datastore.Running = true
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		sum, err := d.Datastore.Summary(ctx, project)
		cancel()
		p.Datastore.Err = errText(err)
		p.Datastore.State, p.Datastore.Error, p.Datastore.Kinds = sum.State, sum.Error, sum.Kinds
	}
	if d.Run != nil {
		p.RunJobs.Running = true
		rows, err := d.Run.JobSummaries(project)
		p.RunJobs.Rows, p.RunJobs.Err = rows, errText(err)
	}
	if d.Run != nil {
		p.Services.Running = true
		sums, err := d.Run.Summaries(project)
		p.Services.Err = errText(err)
		for _, s := range sums {
			svc := s.Service
			parts := strings.Split(svc.Name, "/")
			row := serviceRow{ID: parts[len(parts)-1], Location: parts[3], Image: svc.GetTemplate().GetContainers()[0].GetImage(), Running: s.Running}
			switch {
			case svc.Reconciling:
				row.State = "deploying"
			case svc.GetTerminalCondition().GetState() == runpb.Condition_CONDITION_FAILED:
				row.State, row.Message = "failed", svc.TerminalCondition.Message
			default:
				row.State = "ready"
			}
			if svc.LatestReadyRevision != "" {
				row.URL = svc.Uri
			}
			p.Services.Rows = append(p.Services.Rows, row)
		}
	}
	if d.Compute != nil {
		p.LBs.Running = true
		rows, err := d.Compute.Summaries(project)
		p.LBs.Rows, p.LBs.Err = rows, errText(err)
	}
	if d.Logging != nil {
		p.Logs.Running, p.Logs.Rows = true, d.Logging.Summaries(project)
	}
	if d.Monitoring != nil {
		p.Metrics.Running = true
		p.Metrics.Rows, p.Alerting = d.Monitoring.Summaries(project)
	}
	if d.DNS != nil {
		p.Zones.Running = true
		rows, err := d.DNS.Summaries(project)
		p.Zones.Rows, p.Zones.Err = rows, errText(err)
	}
	if d.CloudSQL != nil {
		p.SQL.Running, p.SQL.Rows = true, d.CloudSQL.Summaries(project)
	}
	if d.Eventarc != nil {
		p.Triggers.Running, p.Triggers.Rows = true, d.Eventarc.Summaries(project)
	}
	if d.Redis != nil {
		p.Instances.Running, p.Instances.Rows = true, d.Redis.Summaries(project)
	}
	if d.Spanner != nil {
		rows, err := d.Spanner.Summaries(project)
		p.Spanner.Running, p.Spanner.Rows, p.Spanner.Err = true, rows, errText(err)
	}
	if d.ArtifactRegistry != nil {
		host := ""
		if d.RegistryHost != nil {
			host = d.RegistryHost()
		}
		p.Repos.Running, p.Repos.Rows = true, d.ArtifactRegistry.Summaries(project, host)
	}
	if d.KMS != nil {
		p.Keys.Running, p.Keys.Rows = true, d.KMS.Summaries(project)
	}
	if d.Scheduler != nil {
		p.Jobs.Running, p.Jobs.Rows = true, d.Scheduler.Summaries(project)
	}
	if d.Tasks != nil {
		p.Queues.Running, p.Queues.Rows = true, d.Tasks.Summaries(project)
	}
	render(w, "project.html", p)
}

// ---- Bucket page ----

type bucketPage struct {
	Project, Bucket string
	Objects         []objectRow
	Total           int
	Err             string
}

type objectRow struct {
	Name, ContentType, Download string
	Size                        int64
	Updated                     time.Time
}

func (d *Dashboard) serveBucket(w http.ResponseWriter, project, bucket string) {
	if d.Storage == nil {
		http.Error(w, "Cloud Storage isn't running.", http.StatusNotFound)
		return
	}
	p := bucketPage{Project: project, Bucket: bucket}
	objects, err := d.Storage.ListObjects(bucket, "", false)
	p.Err = errText(err)
	p.Total = len(objects)
	for i, o := range objects {
		if i == maxObjects {
			break
		}
		p.Objects = append(p.Objects, objectRow{
			Name: o.Name, ContentType: o.ContentType, Size: o.Size, Updated: o.Updated,
			Download: strings.TrimSuffix(d.StorageURL, "/") + "/storage/v1/b/" + url.PathEscape(bucket) + "/o/" + url.PathEscape(o.Name) + "?alt=media",
		})
	}
	render(w, "bucket.html", p)
}

// ---- Logs ----

// maxEntries caps the logs page.
const maxEntries = 200

type logsPage struct {
	Project, Filter, Err string
	Entries              []logging.EntryRow
	Max                  int
}

func (d *Dashboard) serveLogs(w http.ResponseWriter, project, filter string) {
	if d.Logging == nil {
		http.Error(w, "Cloud Logging isn't running.", http.StatusNotFound)
		return
	}
	p := logsPage{Project: project, Filter: filter, Max: maxEntries}
	entries, err := d.Logging.Recent(project, filter, maxEntries)
	p.Entries, p.Err = entries, errText(err)
	render(w, "logs.html", p)
}

// ---- Build logs ----

func (d *Dashboard) serveBuildLog(w http.ResponseWriter, function string) {
	path := ""
	if d.Functions != nil {
		path = d.Functions.BuildLog(function)
	}
	data, err := os.ReadFile(path)
	if path == "" || err != nil {
		http.Error(w, "This function has no build log.", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Write(data)
}

// serveTaskLog shows what a Cloud Run job's task printed.
func (d *Dashboard) serveTaskLog(w http.ResponseWriter, task string) {
	if d.Run == nil {
		http.Error(w, "Cloud Run isn't running.", http.StatusNotFound)
		return
	}
	log, err := d.Run.TaskLog(task)
	if err != nil {
		http.Error(w, "This task has no log.", http.StatusNotFound)
		return
	}
	if log == "" {
		log = "The task hasn't printed anything yet.\n"
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	io.WriteString(w, log)
}

// triggerText describes what calls a function: "HTTP", "Pub/Sub: orders" or
// "Cloud Storage: uploads (finalized)".
func triggerText(et *functionspb.EventTrigger) string {
	if et == nil {
		return "HTTP"
	}
	if event, ok := strings.CutPrefix(et.EventType, "google.cloud.firestore.document.v1."); ok {
		doc := ""
		for _, f := range et.EventFilters {
			if f.Attribute == "document" {
				doc = f.Value
			}
		}
		return "Firestore: " + doc + " (" + strings.TrimSuffix(event, ".withAuthContext") + ")"
	}
	if strings.HasPrefix(et.EventType, "google.cloud.storage.object.v1.") {
		bucket := ""
		for _, f := range et.EventFilters {
			if f.Attribute == "bucket" {
				bucket = f.Value
			}
		}
		return "Cloud Storage: " + bucket + " (" + strings.TrimPrefix(et.EventType, "google.cloud.storage.object.v1.") + ")"
	}
	return "Pub/Sub: " + et.PubsubTopic[strings.LastIndex(et.PubsubTopic, "/")+1:]
}

// ---- Helpers ----

func render(w http.ResponseWriter, name string, data any) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := templates.ExecuteTemplate(w, name, data); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

// newest returns the highest-numbered version.
func newest(versions []*secretmanagerpb.SecretVersion) *secretmanagerpb.SecretVersion {
	var latest *secretmanagerpb.SecretVersion
	best := -1
	for _, v := range versions {
		if n, err := strconv.Atoi(v.Name[strings.LastIndex(v.Name, "/")+1:]); err == nil && n > best {
			latest, best = v, n
		}
	}
	return latest
}

func humanBytes(n int64) string {
	switch {
	case n < 1024:
		return fmt.Sprintf("%d B", n)
	case n < 1024*1024:
		return fmt.Sprintf("%.1f KiB", float64(n)/1024)
	case n < 1024*1024*1024:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1024*1024))
	}
	return fmt.Sprintf("%.1f GiB", float64(n)/(1024*1024*1024))
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func firstErr(errs ...error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}
