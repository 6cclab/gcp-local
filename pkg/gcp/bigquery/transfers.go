package bigquery

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	pb "cloud.google.com/go/bigquery/datatransfer/apiv1/datatransferpb"
	"github.com/google/uuid"
	bq "google.golang.org/api/bigquery/v2"
	spb "google.golang.org/genproto/googleapis/rpc/status"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/6cclab/stackyard/pkg/gcp/bqauth"
	"github.com/6cclab/stackyard/pkg/gcp/bqsql"
	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

const scheduledQuery = "scheduled_query"
const defaultTransferSchedule = "every day 00:00"

type transfers struct {
	pb.UnimplementedDataTransferServiceServer
	*adminStore
}

func newTransferConfig() *pb.TransferConfig { return &pb.TransferConfig{} }
func newTransferRun() *pb.TransferRun       { return &pb.TransferRun{} }

func transferParent(parent string) (string, error) {
	if strings.Count(parent, "/") == 1 {
		parent += "/locations/us"
	}
	return locationParent(parent)
}

func transferConfigName(name string) (string, error) {
	parent, id, ok := strings.Cut(name, "/transferConfigs/")
	if !ok || !resourceID.MatchString(id) {
		return "", status.Error(codes.InvalidArgument, "Invalid transfer config name.")
	}
	parent, err := transferParent(parent)
	return parent + "/transferConfigs/" + id, err
}

func transferRunName(name string) (string, error) {
	parent, id, ok := strings.Cut(name, "/runs/")
	if !ok || !resourceID.MatchString(id) {
		return "", status.Error(codes.InvalidArgument, "Invalid transfer run name.")
	}
	parent, err := transferConfigName(parent)
	return parent + "/runs/" + id, err
}

func transferNext(config *pb.TransferConfig, after time.Time) (*timestamppb.Timestamp, error) {
	if config.Disabled || config.ScheduleOptions.GetDisableAutoScheduling() || config.ScheduleOptionsV2.GetManualSchedule() != nil || config.ScheduleOptionsV2.GetEventDrivenSchedule() != nil {
		return nil, nil
	}
	spec := config.Schedule
	start, end := config.ScheduleOptions.GetStartTime(), config.ScheduleOptions.GetEndTime()
	if option := config.ScheduleOptionsV2.GetTimeBasedSchedule(); option != nil {
		spec, start, end = option.Schedule, option.StartTime, option.EndTime
	}
	if spec == "" {
		spec = defaultTransferSchedule
	}
	parsed, err := parseSchedule(spec)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if start != nil && start.AsTime().After(after) {
		if parsed.interval > 0 && parsed.days == nil && parsed.start == 0 && parsed.end == 23*60+59 {
			after = start.AsTime().Add(-parsed.interval)
		} else {
			after = start.AsTime().Add(-time.Nanosecond)
		}
	}
	next := parsed.next(after)
	if next.IsZero() || end != nil && next.After(end.AsTime()) {
		return nil, nil
	}
	return timestamppb.New(next), nil
}

func validateTransfer(c *pb.TransferConfig) error {
	if c.DisplayName == "" || c.DataSourceId == "" {
		return status.Error(codes.InvalidArgument, "Display name and data source ID are required.")
	}
	if c.ScheduleOptionsV2 != nil && (c.ScheduleOptions != nil || c.Schedule != "") {
		return status.Error(codes.InvalidArgument, "scheduleOptionsV2 cannot be used with schedule or scheduleOptions.")
	}
	if c.DataSourceId == scheduledQuery {
		if strings.TrimSpace(c.GetParams().GetFields()["query"].GetStringValue()) == "" {
			return status.Error(codes.InvalidArgument, "Scheduled queries require the query parameter.")
		}
		destination := c.GetParams().GetFields()["destination_table_name_template"].GetStringValue()
		if destination != "" && c.GetDestinationDatasetId() == "" {
			return status.Error(codes.InvalidArgument, "A destination dataset is required when a destination table is set.")
		}
		switch c.GetParams().GetFields()["write_disposition"].GetStringValue() {
		case "", "WRITE_APPEND", "WRITE_TRUNCATE":
		default:
			return status.Error(codes.InvalidArgument, "write_disposition must be WRITE_APPEND or WRITE_TRUNCATE.")
		}
	}
	return nil
}

func (s *transfers) CreateTransferConfig(ctx context.Context, req *pb.CreateTransferConfigRequest) (*pb.TransferConfig, error) {
	parent, err := transferParent(req.Parent)
	if err != nil {
		return nil, err
	}
	if req.TransferConfig == nil {
		return nil, status.Error(codes.InvalidArgument, "Transfer config is required.")
	}
	out := proto.CloneOf(req.TransferConfig)
	if err := validateTransfer(out); err != nil {
		return nil, err
	}
	out.Name, err = s.resourceName(parent, "transferConfigs", "")
	if err != nil {
		return nil, err
	}
	out.DatasetRegion = strings.Split(parent, "/")[3]
	out.State = pb.TransferState_PENDING
	now := s.s.opts.Now()
	out.UpdateTime = timestamppb.New(now)
	out.NextRunTime, err = transferNext(out, now)
	if err != nil {
		return nil, err
	}
	owner := bqauth.From(ctx).Member
	if req.ServiceAccountName != "" {
		owner = "serviceAccount:" + req.ServiceAccountName
	}
	db, err := s.db(out.Name)
	if err != nil {
		return nil, err
	}
	data, err := proto.Marshal(out)
	if err != nil {
		return nil, err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `INSERT INTO bigquery_admin_resources VALUES (?,?)`, out.Name, data); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO bigquery_transfer_owners VALUES (?,?)`, out.Name, owner); err != nil {
		return nil, err
	}
	return out, tx.Commit()
}

func (s *transfers) GetTransferConfig(ctx context.Context, req *pb.GetTransferConfigRequest) (*pb.TransferConfig, error) {
	name, err := transferConfigName(req.Name)
	if err != nil {
		return nil, err
	}
	out := newTransferConfig()
	return out, s.get(ctx, name, out)
}

func (s *transfers) UpdateTransferConfig(ctx context.Context, req *pb.UpdateTransferConfigRequest) (*pb.TransferConfig, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out, err := s.GetTransferConfig(ctx, &pb.GetTransferConfigRequest{Name: req.GetTransferConfig().GetName()})
	if err != nil {
		return nil, err
	}
	before := proto.CloneOf(out)
	if err := updateFields(out, req.TransferConfig, req.UpdateMask, "display_name", "destination_dataset_id", "params", "schedule", "schedule_options", "schedule_options_v2", "data_refresh_window_days", "disabled", "notification_pubsub_topic", "email_preferences", "encryption_configuration"); err != nil {
		return nil, err
	}
	if err := validateTransfer(out); err != nil {
		return nil, err
	}
	now := s.s.opts.Now()
	out.UpdateTime = timestamppb.New(now)
	if before.Schedule != out.Schedule || before.Disabled != out.Disabled || !proto.Equal(before.ScheduleOptions, out.ScheduleOptions) || !proto.Equal(before.ScheduleOptionsV2, out.ScheduleOptionsV2) {
		out.NextRunTime, err = transferNext(out, now)
		if err != nil {
			return nil, err
		}
	}
	if err := s.save(ctx, out); err != nil {
		return nil, err
	}
	if req.ServiceAccountName != "" {
		db, err := s.db(out.Name)
		if err != nil {
			return nil, err
		}
		_, err = db.ExecContext(ctx, `UPDATE bigquery_transfer_owners SET principal=? WHERE name=?`, "serviceAccount:"+req.ServiceAccountName, out.Name)
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (s *transfers) DeleteTransferConfig(ctx context.Context, req *pb.DeleteTransferConfigRequest) (*emptypb.Empty, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	name, err := transferConfigName(req.Name)
	if err != nil {
		return nil, err
	}
	if err := s.remove(ctx, name, true); err != nil {
		return nil, err
	}
	db, err := s.db(name)
	if err != nil {
		return nil, err
	}
	_, err = db.ExecContext(ctx, `DELETE FROM bigquery_transfer_owners WHERE name=?`, name)
	return &emptypb.Empty{}, err
}

func (s *transfers) ListTransferConfigs(ctx context.Context, req *pb.ListTransferConfigsRequest) (*pb.ListTransferConfigsResponse, error) {
	parent, err := transferParent(req.Parent)
	if err != nil {
		return nil, err
	}
	items, err := listAdmin(ctx, s.adminStore, parent+"/transferConfigs/", true, newTransferConfig)
	if err != nil {
		return nil, err
	}
	items = slices.DeleteFunc(items, func(c *pb.TransferConfig) bool {
		return len(req.DataSourceIds) > 0 && !slices.Contains(req.DataSourceIds, c.DataSourceId)
	})
	page, next, err := adminPage(items, req.PageSize, req.PageToken)
	return &pb.ListTransferConfigsResponse{TransferConfigs: page, NextPageToken: next}, err
}

func (s *transfers) GetTransferRun(ctx context.Context, req *pb.GetTransferRunRequest) (*pb.TransferRun, error) {
	name, err := transferRunName(req.Name)
	if err != nil {
		return nil, err
	}
	out := newTransferRun()
	return out, s.get(ctx, name, out)
}

func (s *transfers) DeleteTransferRun(ctx context.Context, req *pb.DeleteTransferRunRequest) (*emptypb.Empty, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	name, err := transferRunName(req.Name)
	if err != nil {
		return nil, err
	}
	return &emptypb.Empty{}, s.remove(ctx, name, false)
}

func (s *transfers) ListTransferRuns(ctx context.Context, req *pb.ListTransferRunsRequest) (*pb.ListTransferRunsResponse, error) {
	name, err := transferConfigName(req.Parent)
	if err != nil {
		return nil, err
	}
	if _, err := s.GetTransferConfig(ctx, &pb.GetTransferConfigRequest{Name: name}); err != nil {
		return nil, err
	}
	items, err := listAdmin(ctx, s.adminStore, name+"/runs/", true, newTransferRun)
	if err != nil {
		return nil, err
	}
	items = slices.DeleteFunc(items, func(r *pb.TransferRun) bool { return len(req.States) > 0 && !slices.Contains(req.States, r.State) })
	slices.SortStableFunc(items, func(a, b *pb.TransferRun) int { return b.RunTime.AsTime().Compare(a.RunTime.AsTime()) })
	page, next, err := adminPage(items, req.PageSize, req.PageToken)
	return &pb.ListTransferRunsResponse{TransferRuns: page, NextPageToken: next}, err
}

func (s *transfers) GetDataSource(ctx context.Context, req *pb.GetDataSourceRequest) (*pb.DataSource, error) {
	parent, id, ok := strings.Cut(req.Name, "/dataSources/")
	if !ok || !resourceID.MatchString(id) {
		return nil, status.Error(codes.InvalidArgument, "Invalid data source name.")
	}
	parent, err := transferParent(parent)
	if err != nil {
		return nil, err
	}
	if id == scheduledQuery {
		return &pb.DataSource{Name: parent + "/dataSources/" + id, DataSourceId: id, DisplayName: "Scheduled Query", SupportsCustomSchedule: true, SupportsMultipleTransfers: true, DefaultSchedule: defaultTransferSchedule, MinimumScheduleInterval: durationpb.New(5 * time.Minute)}, nil
	}
	return &pb.DataSource{Name: parent + "/dataSources/" + id, DataSourceId: id, DisplayName: id, Description: "Runs for this data source are not supported by gcp-local."}, nil
}

func (s *transfers) ListDataSources(ctx context.Context, req *pb.ListDataSourcesRequest) (*pb.ListDataSourcesResponse, error) {
	result, err := s.GetDataSource(ctx, &pb.GetDataSourceRequest{Name: req.Parent + "/dataSources/" + scheduledQuery})
	if err != nil {
		return nil, err
	}
	page, next, err := adminPage([]*pb.DataSource{result}, req.PageSize, req.PageToken)
	return &pb.ListDataSourcesResponse{DataSources: page, NextPageToken: next}, err
}

func (s *transfers) CheckValidCreds(ctx context.Context, req *pb.CheckValidCredsRequest) (*pb.CheckValidCredsResponse, error) {
	source, err := s.GetDataSource(ctx, &pb.GetDataSourceRequest{Name: req.Name})
	if err != nil {
		return nil, err
	}
	return &pb.CheckValidCredsResponse{HasValidCreds: source.DataSourceId == scheduledQuery}, nil
}

func (s *transfers) ListTransferLogs(ctx context.Context, req *pb.ListTransferLogsRequest) (*pb.ListTransferLogsResponse, error) {
	run, err := s.GetTransferRun(ctx, &pb.GetTransferRunRequest{Name: req.Parent})
	if err != nil {
		return nil, err
	}
	var logs []*pb.TransferMessage
	severity := pb.TransferMessage_ERROR
	if run.ErrorStatus != nil && (len(req.MessageTypes) == 0 || slices.Contains(req.MessageTypes, severity)) {
		logs = append(logs, &pb.TransferMessage{MessageText: run.ErrorStatus.Message, MessageTime: run.EndTime, Severity: severity})
	}
	page, next, err := adminPage(logs, req.PageSize, req.PageToken)
	return &pb.ListTransferLogsResponse{TransferMessages: page, NextPageToken: next}, err
}

func (s *transfers) enqueue(ctx context.Context, c *pb.TransferConfig, runTime, scheduled time.Time, deterministic bool) (*pb.TransferRun, error) {
	id := s.s.opts.NewID()
	if deterministic {
		id = uuid.NewSHA1(uuid.NameSpaceURL, []byte(c.Name+"/"+runTime.Format(time.RFC3339Nano))).String()
	}
	run := &pb.TransferRun{Name: c.Name + "/runs/" + id, RunTime: timestamppb.New(runTime), ScheduleTime: timestamppb.New(scheduled), UpdateTime: timestamppb.New(s.s.opts.Now()), State: pb.TransferState_PENDING, Params: proto.CloneOf(c.Params), DataSourceId: c.DataSourceId, Schedule: c.Schedule, EmailPreferences: proto.CloneOf(c.EmailPreferences), NotificationPubsubTopic: c.NotificationPubsubTopic}
	if c.GetDestinationDatasetId() != "" {
		run.Destination = &pb.TransferRun_DestinationDatasetId{DestinationDatasetId: c.GetDestinationDatasetId()}
	}
	if err := s.create(ctx, run); err != nil {
		if deterministic && status.Code(err) == codes.AlreadyExists {
			return s.GetTransferRun(ctx, &pb.GetTransferRunRequest{Name: run.Name})
		}
		return nil, err
	}
	return run, nil
}

func (s *transfers) manualRuns(ctx context.Context, parent string, start, end *timestamppb.Timestamp) ([]*pb.TransferRun, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	config, err := s.GetTransferConfig(ctx, &pb.GetTransferConfigRequest{Name: parent})
	if err != nil {
		return nil, err
	}
	now := s.s.opts.Now()
	if start == nil || start.CheckValid() != nil || start.AsTime().After(now) || end != nil && (!end.AsTime().After(start.AsTime()) || end.AsTime().After(now)) {
		return nil, status.Error(codes.InvalidArgument, "A run time or an increasing time range in the past is required.")
	}
	var times []time.Time
	if end == nil {
		times = append(times, start.AsTime())
	} else {
		spec := config.Schedule
		if spec == "" {
			spec = defaultTransferSchedule
		}
		schedule, err := parseSchedule(spec)
		if err != nil {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
		for next := start.AsTime(); !next.IsZero() && next.Before(end.AsTime()); next = schedule.next(next) {
			if len(times) >= 1000 {
				return nil, status.Error(codes.InvalidArgument, "Requested range contains more than 1000 runs.")
			}
			times = append(times, next)
		}
	}
	result := make([]*pb.TransferRun, 0, len(times))
	for _, ts := range times {
		run, err := s.enqueue(ctx, config, ts, now, false)
		if err != nil {
			return nil, err
		}
		result = append(result, run)
	}
	return result, nil
}

func (s *transfers) StartManualTransferRuns(ctx context.Context, req *pb.StartManualTransferRunsRequest) (*pb.StartManualTransferRunsResponse, error) {
	start, end := req.GetRequestedRunTime(), (*timestamppb.Timestamp)(nil)
	if ts := req.GetRequestedTimeRange(); ts != nil {
		start, end = ts.StartTime, ts.EndTime
	}
	runs, err := s.manualRuns(ctx, req.Parent, start, end)
	return &pb.StartManualTransferRunsResponse{Runs: runs}, err
}

func (s *transfers) ScheduleTransferRuns(ctx context.Context, req *pb.ScheduleTransferRunsRequest) (*pb.ScheduleTransferRunsResponse, error) {
	runs, err := s.manualRuns(ctx, req.Parent, req.StartTime, req.EndTime)
	return &pb.ScheduleTransferRunsResponse{Runs: runs}, err
}

func (s *Service) Tick(ctx context.Context) error {
	a := &transfers{adminStore: s.admin}
	a.mu.Lock()
	defer a.mu.Unlock()
	projects, err := gcplocal.ListProjects(s.stateDir)
	if err != nil {
		return err
	}
	var errs []error
	for _, project := range projects {
		if err := a.tickProject(ctx, project); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (s *transfers) tickProject(ctx context.Context, project string) error {
	db, err := s.db("projects/" + project)
	if err != nil {
		return err
	}
	rows, err := db.QueryContext(ctx, `SELECT name,principal FROM bigquery_transfer_owners ORDER BY name`)
	if err != nil {
		return err
	}
	type owner struct{ name, principal string }
	var owners []owner
	for rows.Next() {
		var item owner
		if err := rows.Scan(&item.name, &item.principal); err != nil {
			rows.Close()
			return err
		}
		owners = append(owners, item)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	now := s.s.opts.Now()
	for _, item := range owners {
		c, err := s.GetTransferConfig(ctx, &pb.GetTransferConfigRequest{Name: item.name})
		if status.Code(err) == codes.NotFound {
			continue
		}
		if err != nil {
			return err
		}
		// Bound catch-up per tick so a long downtime cannot monopolize the service.
		for i := 0; i < 100 && c.NextRunTime != nil && !c.NextRunTime.AsTime().After(now); i++ {
			due := c.NextRunTime.AsTime()
			if _, err := s.enqueue(ctx, c, due, due, true); err != nil {
				return err
			}
			c.NextRunTime, err = transferNext(c, due)
			if err != nil {
				return err
			}
		}
		runs, err := listAdmin(ctx, s.adminStore, c.Name+"/runs/", true, newTransferRun)
		if err != nil {
			return err
		}
		slices.SortStableFunc(runs, func(a, b *pb.TransferRun) int { return a.RunTime.AsTime().Compare(b.RunTime.AsTime()) })
		for _, run := range runs {
			if (run.State != pb.TransferState_PENDING && run.State != pb.TransferState_RUNNING) || run.ScheduleTime.AsTime().After(now) {
				continue
			}
			run.State = pb.TransferState_RUNNING
			run.StartTime = timestamppb.New(s.s.opts.Now())
			if err := s.save(ctx, run); err != nil {
				return err
			}
			runCtx := ctx
			if s.s.opts.TransferCaller != nil {
				runCtx = s.s.opts.TransferCaller(ctx, item.principal)
			} else if item.principal != "" {
				runCtx = bqauth.WithCaller(ctx, bqauth.Caller{Member: item.principal})
			}
			run.State = pb.TransferState_SUCCEEDED
			if err := s.runQuery(runCtx, project, run); err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				run.State = pb.TransferState_FAILED
				run.ErrorStatus = &spb.Status{Code: int32(status.Code(err)), Message: err.Error()}
			}
			run.EndTime = timestamppb.New(s.s.opts.Now())
			run.UpdateTime = run.EndTime
			c.State = run.State
			c.Error = run.ErrorStatus
			if err := s.save(ctx, run); err != nil {
				return err
			}
		}
		if err := s.save(ctx, c); err != nil {
			return err
		}
	}
	return nil
}

var runTemplate = regexp.MustCompile(`\{run_time(?:([+-][0-9]+(?:\.[0-9]+)?[hms]))?\|"([^"]+)"\}`)
var transferTable = regexp.MustCompile(`^[A-Za-z0-9_]+(?:\$[0-9]+)?$`)

func destinationForRun(template string, at time.Time) (string, error) {
	value := strings.ReplaceAll(template, "{run_date}", at.Format("20060102"))
	value = runTemplate.ReplaceAllStringFunc(value, func(match string) string {
		p := runTemplate.FindStringSubmatch(match)
		offset, _ := time.ParseDuration(p[1])
		layout := strings.NewReplacer("%Y", "2006", "%m", "01", "%d", "02", "%H", "15", "%M", "04", "%S", "05").Replace(p[2])
		return at.Add(offset).Format(layout)
	})
	if !transferTable.MatchString(value) {
		return "", fmt.Errorf("invalid destination table name %q", value)
	}
	return value, nil
}

func (s *transfers) runQuery(ctx context.Context, project string, run *pb.TransferRun) error {
	if run.DataSourceId != scheduledQuery {
		return status.Errorf(codes.Unimplemented, "Data source %q is stored, but gcp-local cannot run it.", run.DataSourceId)
	}
	params := run.GetParams().GetFields()
	query := params["query"].GetStringValue()
	at := run.RunTime.AsTime()
	bindings := []*bq.QueryParameter{}
	for _, p := range []struct{ name, typ, value string }{{"run_time", "TIMESTAMP", at.Format("2006-01-02 15:04:05.999999 UTC")}, {"run_date", "DATE", at.Format(time.DateOnly)}} {
		if strings.Contains(strings.ToLower(query), "@"+p.name) {
			bindings = append(bindings, &bq.QueryParameter{Name: p.name, ParameterType: &bq.QueryParameterType{Type: p.typ}, ParameterValue: &bq.QueryParameterValue{Value: p.value}})
		}
	}
	config := &bq.JobConfigurationQuery{Query: query, UseLegacySql: proto.Bool(false), QueryParameters: bindings, ParameterMode: "NAMED"}
	if template := params["destination_table_name_template"].GetStringValue(); template != "" {
		table, err := destinationForRun(template, at)
		if err != nil {
			return err
		}
		config.DestinationTable = &bq.TableReference{ProjectId: project, DatasetId: run.GetDestinationDatasetId(), TableId: table}
		config.WriteDisposition = params["write_disposition"].GetStringValue()

	}
	parts := strings.Split(run.Name, "/")
	jobID := "scheduled_" + strings.ReplaceAll(parts[len(parts)-1], "-", "_")
	job := &bq.Job{JobReference: &bq.JobReference{ProjectId: project, JobId: jobID, Location: parts[3]}, Configuration: &bq.JobConfiguration{Query: config}}
	return s.s.runTransferJob(ctx, project, job)
}

// Keep the job ID stable for retries after a restart. The emulator executes
// jobs synchronously and stores the result and destination write together.
func (s *Service) runTransferJob(ctx context.Context, project string, job *bq.Job) error {
	if err := bqauth.Authorize(ctx, "bigquery.jobs.create", "projects/"+project); err != nil {
		return err
	}
	q := job.Configuration.Query
	if dest := q.DestinationTable; dest != nil {
		if err := bqauth.Authorize(ctx, "bigquery.tables.updateData", tableResource(dest.ProjectId, dest.DatasetId, dest.TableId)); err != nil {
			return err
		}
	}
	raw, err := json.Marshal(job)
	if err != nil {
		return err
	}
	raw, err = s.rewriteQueryReads(ctx, project, raw, true)
	if err != nil {
		return err
	}
	em, err := s.emulatorFor(ctx, project)
	if err != nil {
		return err
	}
	em.writes.Lock()
	defer em.writes.Unlock()
	path := "/bigquery/v2/projects/" + project + "/jobs"
	res, err := s.forward(ctx, em, "GET", path+"/"+job.JobReference.JobId, "", "", nil)
	if err != nil {
		return err
	}

	if res.status == http.StatusNotFound {
		if q.WriteDisposition == "WRITE_TRUNCATE" && q.DestinationTable != nil {
			raw, err = s.truncateTransferJob(ctx, em, path, raw, q.DestinationTable)
			if err != nil {
				return err
			}
		}
		res, err = s.forward(ctx, em, http.MethodPost, path, "", "", raw)
		if err != nil {
			return err
		}
	}
	_, err = transferJobResult(res)
	return err
}

func (s *Service) truncateTransferJob(ctx context.Context, em *emulator, path string, raw []byte, dest *bq.TableReference) ([]byte, error) {
	resource := tableResource(dest.ProjectId, dest.DatasetId, dest.TableId)
	check, err := s.forward(ctx, em, http.MethodGet, "/bigquery/v2/"+resource, "", "", nil)
	if err != nil {
		return nil, err
	}
	if check.status == http.StatusNotFound {
		return raw, nil
	}
	if check.status != http.StatusOK {
		return nil, fmt.Errorf("reading scheduled query destination: HTTP %d: %s", check.status, check.body)
	}

	// The pinned backend appends explicit query destinations and its MERGE
	// accepts only tables as sources. Materialize the query in its normal
	// anonymous result table, then replace the destination in one statement.
	var stage bq.Job
	if err := json.Unmarshal(raw, &stage); err != nil {
		return nil, err
	}
	jobID := stage.JobReference.JobId
	stage.JobReference.JobId += "_stage"
	config := stage.Configuration.Query
	config.DestinationTable, config.WriteDisposition = nil, ""
	result, err := s.forward(ctx, em, http.MethodGet, path+"/"+stage.JobReference.JobId, "", "", nil)
	if err != nil {
		return nil, err
	}
	if result.status == http.StatusNotFound {
		data, err := json.Marshal(&stage)
		if err != nil {
			return nil, err
		}
		result, err = s.forward(ctx, em, http.MethodPost, path, "", "", data)
		if err != nil {
			return nil, err
		}
	}
	staged, err := transferJobResult(result)
	if err != nil {
		return nil, err
	}
	if staged.Configuration == nil || staged.Configuration.Query == nil || staged.Configuration.Query.DestinationTable == nil {
		return nil, fmt.Errorf("scheduled query returned no table")
	}
	source := staged.Configuration.Query.DestinationTable
	table := (bqsql.Table{Project: dest.ProjectId, Dataset: dest.DatasetId, Name: dest.TableId}).SQL()
	from := (bqsql.Table{Project: source.ProjectId, Dataset: source.DatasetId, Name: source.TableId}).SQL()
	stage.JobReference.JobId = jobID
	stage.Configuration.Query = &bq.JobConfigurationQuery{UseLegacySql: proto.Bool(false), Query: "MERGE INTO " + table + " T USING " + from + " S ON FALSE WHEN NOT MATCHED BY SOURCE THEN DELETE WHEN NOT MATCHED THEN INSERT ROW"}
	return json.Marshal(&stage)
}

func transferJobResult(res *reply) (*bq.Job, error) {
	if res.status >= 300 {
		return nil, fmt.Errorf("scheduled query returned HTTP %s: %s", strconv.Itoa(res.status), res.body)
	}
	var result bq.Job
	if err := json.Unmarshal(res.body, &result); err != nil {
		return nil, err
	}
	if result.Status == nil {
		return nil, fmt.Errorf("scheduled query returned no job status")
	}
	if failure := result.Status.ErrorResult; failure != nil {
		return nil, status.Error(codes.InvalidArgument, failure.Message)
	}
	return &result, nil
}
