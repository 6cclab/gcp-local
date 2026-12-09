package console

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"cloud.google.com/go/functions/apiv2/functionspb"
	"cloud.google.com/go/iam/admin/apiv1/adminpb"
	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	"cloud.google.com/go/run/apiv2/runpb"
	"cloud.google.com/go/secretmanager/apiv1/secretmanagerpb"

	"github.com/6cclab/stackyard/pkg/gcp/alloydb"
	"github.com/6cclab/stackyard/pkg/gcp/artifactregistry"
	"github.com/6cclab/stackyard/pkg/gcp/bigquery"
	"github.com/6cclab/stackyard/pkg/gcp/bigtable"
	"github.com/6cclab/stackyard/pkg/gcp/cloudsql"
	"github.com/6cclab/stackyard/pkg/gcp/compute"
	"github.com/6cclab/stackyard/pkg/gcp/datastore"
	"github.com/6cclab/stackyard/pkg/gcp/dns"
	"github.com/6cclab/stackyard/pkg/gcp/eventarc"
	"github.com/6cclab/stackyard/pkg/gcp/firestore"
	"github.com/6cclab/stackyard/pkg/gcp/functions"
	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/iam"
	"github.com/6cclab/stackyard/pkg/gcp/kms"
	"github.com/6cclab/stackyard/pkg/gcp/logging"
	"github.com/6cclab/stackyard/pkg/gcp/monitoring"
	"github.com/6cclab/stackyard/pkg/gcp/pubsub"
	"github.com/6cclab/stackyard/pkg/gcp/redis"
	"github.com/6cclab/stackyard/pkg/gcp/run"
	"github.com/6cclab/stackyard/pkg/gcp/scheduler"
	"github.com/6cclab/stackyard/pkg/gcp/secretmanager"
	"github.com/6cclab/stackyard/pkg/gcp/spanner"
	"github.com/6cclab/stackyard/pkg/gcp/storage"
	"github.com/6cclab/stackyard/pkg/gcp/tasks"
	"github.com/6cclab/stackyard/pkg/gcp/workflows"
)

// Services are the running services the console reads directly, for the
// facts their GCP APIs don't return (a subscription's backlog, a function's
// build log, a load balancer's local URL). A nil service isn't running.
type Services struct {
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
	BigQuery         *bigquery.Service
	Workflows        *workflows.Service
	AlloyDB          *alloydb.Service
	RegistryHost     func() string
}

// ---- Summary ----

// Summary is what the services hold for one project, section by section,
// with the facts each resource's API doesn't have.
type Summary struct {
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
	BigQuery  section[bigquery.DatasetSummary]
	Workflows section[workflows.WorkflowSummary]
	AlloyDB   section[alloydb.ClusterSummary]
}

type serviceRow struct {
	ID, Location, State, URL, Image, Message string
	Running                                  bool
}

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

// section is one service's part of a summary.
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
	BuildLog                                                        bool // the function has a build log
}

// Summary reads every running service's part of a project.
func (d *Services) Summary(ctx context.Context, project string) Summary {
	var p Summary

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
			row.BuildLog = s.BuildLog != ""
			p.Functions.Rows = append(p.Functions.Rows, row)
		}
	}
	if d.Firestore != nil {
		p.Firestore.Running = true
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		sum, err := d.Firestore.Summary(ctx, project)
		cancel()
		p.Firestore.Err = errText(err)
		p.Firestore.State, p.Firestore.Error, p.Firestore.Rows = sum.State, sum.Error, sum.Databases
	}
	if d.Bigtable != nil {
		p.Bigtable.Running = true
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		sum, err := d.Bigtable.Summary(ctx, project)
		cancel()
		p.Bigtable.Err = errText(err)
		p.Bigtable.State, p.Bigtable.Error, p.Bigtable.Rows = sum.State, sum.Error, sum.Instances
	}
	if d.Datastore != nil {
		p.Datastore.Running = true
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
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
	if d.Workflows != nil {
		rows, err := d.Workflows.Summaries(project)
		p.Workflows.Running, p.Workflows.Rows, p.Workflows.Err = true, rows, errText(err)
	}
	if d.AlloyDB != nil {
		rows, err := d.AlloyDB.Summaries(project)
		p.AlloyDB.Running, p.AlloyDB.Rows, p.AlloyDB.Err = true, rows, errText(err)
	}
	if d.BigQuery != nil {
		rows, err := d.BigQuery.Summaries(project)
		p.BigQuery.Running, p.BigQuery.Rows, p.BigQuery.Err = true, rows, errText(err)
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
	return p
}

// ---- Build and task logs ----

// BuildLog is a function's build output, or false if it has none.
func (d *Services) BuildLog(function string) (string, bool) {
	if d.Functions == nil {
		return "", false
	}
	path := d.Functions.BuildLog(function)
	data, err := os.ReadFile(path)
	if path == "" || err != nil {
		return "", false
	}
	return string(data), true
}

// TaskLog is what a Cloud Run job's task printed, or false if there's no
// such task.
func (d *Services) TaskLog(task string) (string, bool) {
	if d.Run == nil {
		return "", false
	}
	log, err := d.Run.TaskLog(task)
	if err != nil {
		return "", false
	}
	return log, true
}

// PolicyIncidents lists an alert policy's incidents (projects/P/alertPolicies/ID),
// open ones first. Cloud Monitoring has no API for them, so the console
// reads them here. Never nil, so the JSON is a list.
func (d *Services) PolicyIncidents(policy string) []monitoring.Incident {
	out := []monitoring.Incident{}
	parts := strings.Split(policy, "/")
	if d.Monitoring == nil || len(parts) != 4 || parts[0] != "projects" || parts[2] != "alertPolicies" || gcplocal.ValidateProjectID(parts[1]) != nil {
		return out
	}
	for _, inc := range d.Monitoring.Incidents(parts[1], 0) {
		if inc.PolicyName == policy {
			out = append(out, inc)
		}
	}
	return out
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
