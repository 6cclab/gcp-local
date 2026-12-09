package s3

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/md5"
	"database/sql"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

// S3 Batch Operations. CreateJob takes a CSV or S3 Inventory manifest and one
// operation. A job moves New, Preparing, Suspended (when it needs
// confirmation) or Ready, Active, and Complete, one step for each Tick at
// least batchStep after the last, on the service clock. Preparing reads the
// manifest; Active runs every task through S3's own handlers, as the job's
// role under IAM enforcement, and writes the completion report CSV to the
// report bucket. S3ReplicateObject, S3ComputeObjectChecksum,
// S3PutObjectRetention, S3PutObjectLegalHold, S3UpdateObjectEncryption and
// generated manifests are refused when the job is created.

const batchStep = time.Second

const (
	manifestCSV       = "S3BatchOperations_CSV_20180820"
	manifestInventory = "S3InventoryReport_CSV_20161130"
)

type batchTask struct {
	Bucket, Key, VersionID string
}

type taskResult struct {
	batchTask
	Succeeded bool
	HTTP      int
	Code      string
	Message   string
}

// parseManifestCSV reads a manifest of bucket, key and optional version
// columns. Keys in a manifest are URL-encoded.
func parseManifestCSV(r io.Reader, fields []string) ([]batchTask, error) {
	if len(fields) == 0 {
		fields = []string{"Bucket", "Key"}
	}
	column := map[string]int{}
	for i, f := range fields {
		column[strings.TrimSpace(f)] = i
	}
	bucketAt, hasBucket := column["Bucket"]
	keyAt, hasKey := column["Key"]
	versionAt, hasVersion := column["VersionId"]
	if !hasBucket || !hasKey {
		return nil, errors.New("The manifest must have Bucket and Key columns.")
	}
	reader := csv.NewReader(r)
	reader.FieldsPerRecord = -1
	var tasks []batchTask
	for line := 1; ; line++ {
		record, err := reader.Read()
		if err == io.EOF {
			return tasks, nil
		}
		if err != nil {
			return nil, fmt.Errorf("The manifest isn't valid CSV on line %d: %v", line, err)
		}
		if len(record) == 1 && strings.TrimSpace(record[0]) == "" {
			continue
		}
		if len(record) <= bucketAt || len(record) <= keyAt || hasVersion && len(record) <= versionAt {
			return nil, fmt.Errorf("Line %d of the manifest has %d columns, and the manifest's fields name %d.", line, len(record), len(fields))
		}
		key, err := url.PathUnescape(record[keyAt])
		if err != nil {
			return nil, fmt.Errorf("The key on line %d of the manifest isn't URL-encoded correctly.", line)
		}
		task := batchTask{Bucket: record[bucketAt], Key: key}
		if hasVersion {
			task.VersionID = record[versionAt]
		}
		if task.Bucket == "" || task.Key == "" {
			return nil, fmt.Errorf("Line %d of the manifest has an empty bucket or key.", line)
		}
		tasks = append(tasks, task)
	}
}

// inventoryManifest is the manifest.json of an S3 Inventory report.
type inventoryManifest struct {
	FileFormat string `json:"fileFormat"`
	FileSchema string `json:"fileSchema"`
	Files      []struct {
		Key string `json:"key"`
	} `json:"files"`
	DestinationBucket string `json:"destinationBucket"`
}

func parseInventoryManifest(data []byte) (inventoryManifest, error) {
	var m inventoryManifest
	if err := json.Unmarshal(data, &m); err != nil {
		return m, errors.New("The inventory manifest isn't valid JSON.")
	}
	if m.FileFormat != "CSV" {
		return m, fmt.Errorf("The inventory file format %q isn't supported; Batch Operations reads CSV inventory reports.", m.FileFormat)
	}
	return m, nil
}

// readInventoryFile parses one CSV inventory file, gzipped or not.
func readInventoryFile(data []byte, schema string) ([]batchTask, error) {
	var r io.Reader = bytes.NewReader(data)
	if len(data) > 2 && data[0] == 0x1f && data[1] == 0x8b {
		zr, err := gzip.NewReader(r)
		if err != nil {
			return nil, err
		}
		defer zr.Close()
		r = zr
	}
	return parseManifestCSV(r, strings.Split(schema, ","))
}

// nextJobStatus is the status a job moves to on its next step.
func nextJobStatus(status string, confirmationRequired bool) string {
	switch status {
	case "New":
		return "Preparing"
	case "Preparing":
		if confirmationRequired {
			return "Suspended"
		}
		return "Ready"
	case "Ready":
		return "Active"
	}
	return status
}

func terminalJobStatus(status string) bool {
	return status == "Complete" || status == "Failed" || status == "Cancelled"
}

// jobExceedsFailureRate is S3's rule for failing a job: more than half the
// tasks failed, once at least 1,000 have run.
func jobExceedsFailureRate(run, failed int) bool {
	return run >= 1000 && failed*2 > run
}

// reportCSV is the completion report: bucket, key, version, status, error
// code, HTTP status and message for each task, keys URL-encoded.
func reportCSV(results []taskResult, scope string) []byte {
	var b bytes.Buffer
	w := csv.NewWriter(&b)
	for _, r := range results {
		if scope == "FailedTasksOnly" && r.Succeeded {
			continue
		}
		status := "failed"
		if r.Succeeded {
			status = "succeeded"
		}
		w.Write([]string{r.Bucket, encodeManifestKey(r.Key), r.VersionID, status, r.Code, strconv.Itoa(r.HTTP), r.Message})
	}
	w.Flush()
	return b.Bytes()
}

func encodeManifestKey(key string) string {
	return strings.ReplaceAll(url.PathEscape(key), "%2F", "/")
}

type batchOperation struct {
	Lambda *struct {
		FunctionArn             string `xml:"FunctionArn"`
		InvocationSchemaVersion string `xml:"InvocationSchemaVersion"`
		UserArguments           []struct {
			Key   string `xml:"key"`
			Value string `xml:"value"`
		} `xml:"UserArguments>entry"`
	} `xml:"LambdaInvoke"`
	Copy *struct {
		TargetResource  string `xml:"TargetResource"`
		TargetKeyPrefix string `xml:"TargetKeyPrefix"`
		StorageClass    string `xml:"StorageClass"`
		CannedACL       string `xml:"CannedAccessControlList"`
		Grants          []any  `xml:"AccessControlGrants>member"`
		Tagging         []tag  `xml:"NewObjectTagging>member"`
	} `xml:"S3PutObjectCopy"`
	PutTagging *struct {
		Tags []tag `xml:"TagSet>member"`
	} `xml:"S3PutObjectTagging"`
	DeleteTagging *struct{} `xml:"S3DeleteObjectTagging"`
	ACL           *struct {
		Canned string `xml:"AccessControlPolicy>CannedAccessControlList"`
		Grants []any  `xml:"AccessControlPolicy>AccessControlList"`
	} `xml:"S3PutObjectAcl"`
	Restore *struct {
		Days int    `xml:"ExpirationInDays"`
		Tier string `xml:"GlacierJobTier"`
	} `xml:"S3InitiateRestoreObject"`
	Unsupported []struct {
		XMLName xml.Name
	} `xml:",any"`
}

// kind names the one operation of the job.
func (o batchOperation) kind() (string, error) {
	var kinds []string
	for name, set := range map[string]bool{
		"LambdaInvoke": o.Lambda != nil, "S3PutObjectCopy": o.Copy != nil, "S3PutObjectTagging": o.PutTagging != nil,
		"S3DeleteObjectTagging": o.DeleteTagging != nil, "S3PutObjectAcl": o.ACL != nil, "S3InitiateRestoreObject": o.Restore != nil,
	} {
		if set {
			kinds = append(kinds, name)
		}
	}
	for _, u := range o.Unsupported {
		switch u.XMLName.Local {
		case "S3ReplicateObject", "S3ComputeObjectChecksum", "S3PutObjectRetention", "S3PutObjectLegalHold", "S3UpdateObjectEncryption":
			return "", invalidJobRequest("aws-local doesn't emulate the %s batch operation.", u.XMLName.Local)
		}
	}
	if len(kinds) != 1 {
		return "", invalidJobRequest("A job needs exactly one operation.")
	}
	return kinds[0], nil
}

func invalidJobRequest(format string, args ...any) *s3Error {
	return s3Errorf(400, "InvalidRequestException", format, args...)
}

func notFoundJob(id string) *s3Error {
	return s3Errorf(404, "NotFoundException", "Job %s was not found.", id)
}

type batchJob struct {
	ID, Account, Region, Status, Reason, Description, RoleARN string
	Kind, OperationXML, ManifestXML, ReportXML, Token         string
	FailureCode, FailureReason                                string
	Created, StateSince, ActiveSince, Terminated              time.Time
	Priority                                                  int
	Confirmation                                              bool
	Tasks                                                     []batchTask
	Results                                                   []taskResult
}

func (j batchJob) arn() string { return awslocal.MakeARN("s3", j.Region, j.Account, "job/"+j.ID) }

const jobColumns = `id, account, region, created, state_since, active_since, terminated, status, reason, priority, confirmation, description,
	role_arn, operation_xml, manifest_xml, report_xml, kind, tasks, results, failure_code, failure_reason, token`

func scanJob(scan func(...any) error) (batchJob, error) {
	var j batchJob
	var created, since, active, terminated int64
	var tasks, results string
	err := scan(&j.ID, &j.Account, &j.Region, &created, &since, &active, &terminated, &j.Status, &j.Reason, &j.Priority, &j.Confirmation, &j.Description,
		&j.RoleARN, &j.OperationXML, &j.ManifestXML, &j.ReportXML, &j.Kind, &tasks, &results, &j.FailureCode, &j.FailureReason, &j.Token)
	if err != nil {
		return j, err
	}
	at := func(ms int64) time.Time {
		if ms == 0 {
			return time.Time{}
		}
		return time.UnixMilli(ms).UTC()
	}
	j.Created, j.StateSince, j.ActiveSince, j.Terminated = at(created), at(since), at(active), at(terminated)
	if err := json.Unmarshal([]byte(tasks), &j.Tasks); err != nil {
		return j, err
	}
	return j, json.Unmarshal([]byte(results), &j.Results)
}

func millis(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixMilli()
}

func (s *Service) saveJob(ctx context.Context, q querier, j batchJob) error {
	_, err := q.ExecContext(ctx, `UPDATE s3_jobs SET state_since=?, active_since=?, terminated=?, status=?, reason=?, priority=?, tasks=?, results=?, failure_code=?, failure_reason=? WHERE id=?`,
		millis(j.StateSince), millis(j.ActiveSince), millis(j.Terminated), j.Status, j.Reason, j.Priority, mustJSON(j.Tasks), mustJSON(j.Results), j.FailureCode, j.FailureReason, j.ID)
	return err
}

func (s *Service) job(ctx context.Context, account, region, id string) (batchJob, error) {
	j, err := scanJob(s.st.db.QueryRowContext(ctx, `SELECT `+jobColumns+` FROM s3_jobs WHERE id = ? AND account = ? AND region = ?`, id, account, region).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return j, notFoundJob(id)
	}
	return j, err
}

func (s *Service) controlJobs(w http.ResponseWriter, r *http.Request, rest, account string) error {
	ctx := r.Context()
	region := protocol.CallerFrom(ctx).Region
	path := strings.TrimPrefix(strings.TrimPrefix(rest, "jobs"), "/")
	id, sub, _ := strings.Cut(path, "/")
	op := map[string]string{
		"POST ": "CreateJob", "GET ": "ListJobs", // with no id
		"GET job": "DescribeJob", "POST status": "UpdateJobStatus", "POST priority": "UpdateJobPriority",
	}
	var name string
	switch {
	case id == "":
		name = op[r.Method+" "]
	case sub == "":
		name = op["GET job"]
		if r.Method != http.MethodGet {
			name = ""
		}
	case sub == "tagging":
		return s3Errorf(501, "NotImplemented", "aws-local doesn't emulate S3 Batch Operations job tags.")
	default:
		name = op[r.Method+" "+sub]
	}
	if name == "" {
		return s3Errorf(405, "MethodNotAllowed", "The specified method is not allowed against this resource.")
	}
	fields := map[string]any{"Account": account}
	if id != "" {
		fields["ResourceArn"] = awslocal.MakeARN("s3", region, account, "job/"+id)
	}
	if err := protocol.Authorize(ctx, name, fields); err != nil {
		return err
	}
	switch name {
	case "CreateJob":
		return s.createJob(w, r, account, region)
	case "ListJobs":
		return s.listJobs(w, r, account, region)
	}
	j, err := s.job(ctx, account, region, id)
	if err != nil {
		return err
	}
	switch name {
	case "DescribeJob":
		writeRawXML(w, `<DescribeJobResult xmlns="`+controlNS+`"><Job>`+s.jobXML(j, true)+`</Job></DescribeJobResult>`)
	case "UpdateJobPriority":
		n, err := strconv.Atoi(r.URL.Query().Get("priority"))
		if err != nil || n < 0 {
			return invalidJobRequest("priority must be a non-negative number.")
		}
		j.Priority = n
		if err := s.saveJob(ctx, s.st.db, j); err != nil {
			return err
		}
		writeRawXML(w, fmt.Sprintf(`<UpdateJobPriorityResult xmlns="%s"><JobId>%s</JobId><Priority>%d</Priority></UpdateJobPriorityResult>`, controlNS, j.ID, j.Priority))
	case "UpdateJobStatus":
		return s.updateJobStatus(w, r, j)
	}
	return nil
}

func (s *Service) updateJobStatus(w http.ResponseWriter, r *http.Request, j batchJob) error {
	q := r.URL.Query()
	requested := q.Get("requestedJobStatus")
	switch {
	case requested == "Ready" && j.Status == "Suspended":
		j.Status = "Ready"
	case requested == "Cancelled" && !terminalJobStatus(j.Status):
		j.Status, j.Terminated = "Cancelled", s.now()
	case requested == "Ready" || requested == "Cancelled":
		return s3Errorf(409, "JobStatusException", "Job %s is %s, and can't change to %s.", j.ID, j.Status, requested)
	default:
		return invalidJobRequest("requestedJobStatus must be Ready or Cancelled.")
	}
	j.Reason, j.StateSince = q.Get("statusUpdateReason"), s.now()
	if err := s.saveJob(r.Context(), s.st.db, j); err != nil {
		return err
	}
	var b strings.Builder
	xml.EscapeText(&b, []byte(j.Reason))
	writeRawXML(w, fmt.Sprintf(`<UpdateJobStatusResult xmlns="%s"><JobId>%s</JobId><Status>%s</Status><StatusUpdateReason>%s</StatusUpdateReason></UpdateJobStatusResult>`,
		controlNS, j.ID, j.Status, b.String()))
	return nil
}

func escapeXML(s string) string {
	var b strings.Builder
	xml.EscapeText(&b, []byte(s))
	return b.String()
}

// jobXML is a job as DescribeJob (full) or ListJobs (summary) shows it.
func (s *Service) jobXML(j batchJob, full bool) string {
	failed := 0
	for _, r := range j.Results {
		if !r.Succeeded {
			failed++
		}
	}
	elapsed := 0
	if !j.ActiveSince.IsZero() {
		end := j.Terminated
		if end.IsZero() {
			end = s.now()
		}
		elapsed = int(end.Sub(j.ActiveSince) / time.Second)
	}
	var b strings.Builder
	if full {
		fmt.Fprintf(&b, `<ConfirmationRequired>%t</ConfirmationRequired>`, j.Confirmation)
	}
	fmt.Fprintf(&b, `<CreationTime>%s</CreationTime>`, iso(j.Created))
	if j.Description != "" {
		fmt.Fprintf(&b, `<Description>%s</Description>`, escapeXML(j.Description))
	}
	if full && j.FailureCode != "" {
		fmt.Fprintf(&b, `<FailureReasons><member><FailureCode>%s</FailureCode><FailureReason>%s</FailureReason></member></FailureReasons>`, escapeXML(j.FailureCode), escapeXML(j.FailureReason))
	}
	if full {
		fmt.Fprintf(&b, `<JobArn>%s</JobArn>`, j.arn())
	}
	fmt.Fprintf(&b, `<JobId>%s</JobId>`, j.ID)
	if full {
		fmt.Fprintf(&b, `<Manifest>%s</Manifest><Operation>%s</Operation>`, j.ManifestXML, j.OperationXML)
	} else {
		fmt.Fprintf(&b, `<Operation>%s</Operation>`, j.Kind)
	}
	fmt.Fprintf(&b, `<Priority>%d</Priority><ProgressSummary><NumberOfTasksFailed>%d</NumberOfTasksFailed><NumberOfTasksSucceeded>%d</NumberOfTasksSucceeded><Timers><ElapsedTimeInActiveSeconds>%d</ElapsedTimeInActiveSeconds></Timers><TotalNumberOfTasks>%d</TotalNumberOfTasks></ProgressSummary>`,
		j.Priority, failed, len(j.Results)-failed, elapsed, len(j.Tasks))
	if full {
		fmt.Fprintf(&b, `<Report>%s</Report><RoleArn>%s</RoleArn>`, j.ReportXML, escapeXML(j.RoleARN))
	}
	fmt.Fprintf(&b, `<Status>%s</Status>`, j.Status)
	if full && j.Reason != "" {
		fmt.Fprintf(&b, `<StatusUpdateReason>%s</StatusUpdateReason>`, escapeXML(j.Reason))
	}
	if !j.Terminated.IsZero() {
		fmt.Fprintf(&b, `<TerminationDate>%s</TerminationDate>`, iso(j.Terminated))
	}
	return b.String()
}

func (s *Service) createJob(w http.ResponseWriter, r *http.Request, account, region string) error {
	ctx := r.Context()
	var in struct {
		Token        string `xml:"ClientRequestToken"`
		Confirmation bool   `xml:"ConfirmationRequired"`
		Description  string
		Generator    *struct{} `xml:"ManifestGenerator"`
		Operation    rawConfiguration
		Manifest     rawConfiguration
		Report       rawConfiguration
		Priority     *int
		RoleArn      string
	}
	if err := readXML(bodyReader(r), &in); err != nil {
		return err
	}
	if in.Generator != nil {
		return invalidJobRequest("aws-local doesn't emulate generated manifests. Give the job a CSV or S3 Inventory manifest.")
	}
	if in.Priority == nil || *in.Priority < 0 || in.RoleArn == "" || in.Token == "" {
		return invalidJobRequest("A job needs a ClientRequestToken, Priority, RoleArn, Operation and Manifest.")
	}
	if a, err := awslocal.ParseARN(in.RoleArn); err != nil || a.Service != "iam" {
		return invalidJobRequest("RoleArn must be an IAM role ARN.")
	}
	var op batchOperation
	if err := xml.Unmarshal([]byte("<Operation>"+in.Operation.Inner+"</Operation>"), &op); err != nil {
		return malformedXML()
	}
	kind, err := op.kind()
	if err != nil {
		return err
	}
	if op.Copy != nil && (op.Copy.TargetResource == "" || len(op.Copy.Grants) > 0) {
		return invalidJobRequest("S3PutObjectCopy needs a TargetResource, and aws-local doesn't emulate access control grants. Use CannedAccessControlList.")
	}
	if op.ACL != nil && (op.ACL.Canned == "" || len(op.ACL.Grants) > 0) {
		return invalidJobRequest("S3PutObjectAcl needs a CannedAccessControlList; aws-local doesn't emulate grant lists.")
	}
	if _, err := manifestSpec(in.Manifest.Inner); err != nil {
		return err
	}
	var report struct {
		Enabled bool   `xml:"Enabled"`
		Bucket  string `xml:"Bucket"`
		Format  string `xml:"Format"`
	}
	if err := xml.Unmarshal([]byte("<Report>"+in.Report.Inner+"</Report>"), &report); err != nil {
		return malformedXML()
	}
	if report.Enabled && (report.Bucket == "" || report.Format != "Report_CSV_20180820") {
		return invalidJobRequest("An enabled report needs a Bucket and the Format Report_CSV_20180820.")
	}
	tx, err := s.st.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var existing string
	err = tx.QueryRowContext(ctx, `SELECT id FROM s3_jobs WHERE account = ? AND token = ?`, account, in.Token).Scan(&existing)
	if err == nil {
		writeRawXML(w, `<CreateJobResult xmlns="`+controlNS+`"><JobId>`+existing+`</JobId></CreateJobResult>`)
		return nil
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	id := uuid.NewString()
	now := s.now().UnixMilli()
	if _, err := tx.ExecContext(ctx, `INSERT INTO s3_jobs (id, account, region, created, state_since, status, priority, confirmation, description, role_arn, operation_xml, manifest_xml, report_xml, kind, token)
		VALUES (?,?,?,?,?,'New',?,?,?,?,?,?,?,?,?)`, id, account, region, now, now, *in.Priority, in.Confirmation, in.Description, in.RoleArn,
		in.Operation.Inner, in.Manifest.Inner, in.Report.Inner, kind, in.Token); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	writeRawXML(w, `<CreateJobResult xmlns="`+controlNS+`"><JobId>`+id+`</JobId></CreateJobResult>`)
	return nil
}

type manifestLocation struct {
	Format, Bucket, Key, VersionID, ETag string
	Fields                               []string
}

func manifestSpec(inner string) (manifestLocation, error) {
	var m struct {
		Location struct {
			ObjectArn       string `xml:"ObjectArn"`
			ObjectVersionID string `xml:"ObjectVersionId"`
			ETag            string `xml:"ETag"`
		} `xml:"Location"`
		Spec struct {
			Format string   `xml:"Format"`
			Fields []string `xml:"Fields>member"`
		} `xml:"Spec"`
	}
	if err := xml.Unmarshal([]byte("<Manifest>"+inner+"</Manifest>"), &m); err != nil {
		return manifestLocation{}, malformedXML()
	}
	out := manifestLocation{Format: m.Spec.Format, VersionID: m.Location.ObjectVersionID, ETag: m.Location.ETag, Fields: m.Spec.Fields}
	switch m.Spec.Format {
	case manifestCSV:
		if len(m.Spec.Fields) == 0 {
			return out, invalidJobRequest("A CSV manifest needs Fields naming its columns.")
		}
	case manifestInventory:
	default:
		return out, invalidJobRequest("The manifest format must be %s or %s.", manifestCSV, manifestInventory)
	}
	resource, ok := strings.CutPrefix(m.Location.ObjectArn, "arn:aws:s3:::")
	out.Bucket, out.Key, _ = strings.Cut(resource, "/")
	if !ok || out.Bucket == "" || out.Key == "" || m.Location.ETag == "" {
		return out, invalidJobRequest("The manifest needs an ObjectArn naming an object and its ETag.")
	}
	return out, nil
}

func (s *Service) listJobs(w http.ResponseWriter, r *http.Request, account, region string) error {
	q := r.URL.Query()
	limit := 1000
	if raw := q.Get("maxResults"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 1000 {
			return invalidJobRequest("maxResults must be between 1 and 1000.")
		}
		limit = n
	}
	offset := 0
	if raw := q.Get("nextToken"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 {
			return s3Errorf(400, "InvalidNextTokenException", "The next token isn't valid.")
		}
		offset = n
	}
	jobs, err := queryRows(r.Context(), s.st.db, `SELECT `+jobColumns+` FROM s3_jobs WHERE account = ? AND region = ? ORDER BY created DESC, id`,
		func(rows *sql.Rows) (batchJob, error) { return scanJob(rows.Scan) }, account, region)
	if err != nil {
		return err
	}
	statuses := q["jobStatuses"]
	var b strings.Builder
	shown, next := 0, ""
	for i, j := range jobs {
		if i < offset || len(statuses) > 0 && !containsString(statuses, j.Status) {
			continue
		}
		if shown == limit {
			next = strconv.Itoa(i)
			break
		}
		shown++
		b.WriteString("<member>" + s.jobXML(j, false) + "</member>")
	}
	out := `<ListJobsResult xmlns="` + controlNS + `"><Jobs>` + b.String() + `</Jobs>`
	if next != "" {
		out += `<NextToken>` + next + `</NextToken>`
	}
	writeRawXML(w, out+`</ListJobsResult>`)
	return nil
}

func containsString(list []string, v string) bool {
	for _, s := range list {
		if s == v {
			return true
		}
	}
	return false
}

// tickJobs moves jobs one step each, highest priority first.
func (s *Service) tickJobs(ctx context.Context) {
	ids, err := queryRows(ctx, s.st.db, `SELECT id FROM s3_jobs WHERE status IN ('New','Preparing','Ready','Active') ORDER BY priority DESC, created, id`,
		func(rows *sql.Rows) (string, error) {
			var id string
			return id, rows.Scan(&id)
		})
	if err != nil {
		log.Printf("s3: listing batch jobs: %v", err)
		return
	}
	for _, id := range ids {
		if err := s.advanceJob(ctx, id); err != nil {
			log.Printf("s3: advancing batch job %s: %v", id, err)
		}
	}
}

func (s *Service) advanceJob(ctx context.Context, id string) error {
	j, err := scanJob(s.st.db.QueryRowContext(ctx, `SELECT `+jobColumns+` FROM s3_jobs WHERE id = ?`, id).Scan)
	if err != nil {
		return err
	}
	now := s.now()
	if now.Sub(j.StateSince) < batchStep {
		return nil
	}
	switch j.Status {
	case "Preparing":
		tasks, err := s.readManifest(ctx, j)
		if err != nil {
			j.Status, j.Terminated = "Failed", now
			j.FailureCode, j.FailureReason = "InvalidManifest", err.Error()
		} else {
			j.Tasks = tasks
			j.Status = nextJobStatus("Preparing", j.Confirmation)
		}
	case "Active":
		return s.runJob(ctx, j)
	default:
		j.Status = nextJobStatus(j.Status, j.Confirmation)
		if j.Status == "Active" {
			j.ActiveSince = now
		}
	}
	j.StateSince = now
	return s.saveJob(ctx, s.st.db, j)
}

func (s *Service) jobContext(ctx context.Context, j batchJob) context.Context {
	return protocol.WithCaller(ctx, protocol.Caller{Account: j.Account, Region: j.Region, Arn: "arn:aws:iam::" + j.Account + ":root"})
}

// authorizeJob checks that the job's role may do an action on a resource.
func (s *Service) authorizeJob(ctx context.Context, j batchJob, action, resource string) error {
	if s.targets == nil {
		return nil
	}
	return s.targets.Authorize(ctx, resource, awslocal.Message{Source: j.arn(), SourceAccount: j.Account, RoleARN: j.RoleARN, Action: action})
}

func (s *Service) readManifest(ctx context.Context, j batchJob) ([]batchTask, error) {
	spec, err := manifestSpec(j.ManifestXML)
	if err != nil {
		return nil, err
	}
	ctx = s.jobContext(ctx, j)
	if err := s.authorizeJob(ctx, j, "s3:GetObject", "arn:aws:s3:::"+spec.Bucket+"/"+spec.Key); err != nil {
		return nil, fmt.Errorf("The job's role can't read the manifest: %v", err)
	}
	read := func(bucket, key, version string) ([]byte, string, error) {
		q := url.Values{}
		if version != "" {
			q.Set("versionId", version)
		}
		w := s.call(ctx, http.MethodGet, bucket, key, q, nil, nil)
		if err := asError(w); err != nil {
			return nil, "", fmt.Errorf("The manifest %s/%s can't be read: %v", bucket, key, err)
		}
		return w.Body.Bytes(), w.Header().Get("ETag"), nil
	}
	data, etag, err := read(spec.Bucket, spec.Key, spec.VersionID)
	if err != nil {
		return nil, err
	}
	if strings.Trim(etag, `"`) != strings.Trim(spec.ETag, `"`) {
		return nil, fmt.Errorf("The manifest's ETag is %s, and the job names %s.", strings.Trim(etag, `"`), strings.Trim(spec.ETag, `"`))
	}
	if spec.Format == manifestCSV {
		return parseManifestCSV(bytes.NewReader(data), spec.Fields)
	}
	inv, err := parseInventoryManifest(data)
	if err != nil {
		return nil, err
	}
	bucket := strings.TrimPrefix(inv.DestinationBucket, "arn:aws:s3:::")
	if bucket == "" {
		bucket = spec.Bucket
	}
	var tasks []batchTask
	for _, f := range inv.Files {
		file, _, err := read(bucket, f.Key, "")
		if err != nil {
			return nil, err
		}
		part, err := readInventoryFile(file, inv.FileSchema)
		if err != nil {
			return nil, fmt.Errorf("The inventory file %s can't be read: %v", f.Key, err)
		}
		tasks = append(tasks, part...)
	}
	return tasks, nil
}

// runJob runs every task, then writes the report and completes the job.
func (s *Service) runJob(ctx context.Context, j batchJob) error {
	var op batchOperation
	if err := xml.Unmarshal([]byte("<Operation>"+j.OperationXML+"</Operation>"), &op); err != nil {
		return err
	}
	ctx = s.jobContext(ctx, j)
	j.Results = j.Results[:0]
	failed := 0
	for i, task := range j.Tasks {
		res := taskResult{batchTask: task}
		res.HTTP, res.Code, res.Message = s.runTask(ctx, j, op, i, task)
		res.Succeeded = res.HTTP < 300
		if !res.Succeeded {
			failed++
		}
		j.Results = append(j.Results, res)
		if jobExceedsFailureRate(len(j.Results), failed) {
			j.Status, j.FailureCode, j.FailureReason = "Failed", "ProgressThresholdExceeded", "More than 50 percent of the tasks failed."
			break
		}
	}
	if j.Status == "Active" {
		j.Status = "Complete"
	}
	j.Terminated = s.now()
	j.StateSince = j.Terminated
	if err := s.writeReport(ctx, j); err != nil {
		log.Printf("s3: writing the report of batch job %s: %v", j.ID, err)
		j.Reason = "The completion report couldn't be written: " + err.Error()
	}
	return s.saveJob(ctx, s.st.db, j)
}

func (s *Service) writeReport(ctx context.Context, j batchJob) error {
	var report struct {
		Enabled bool   `xml:"Enabled"`
		Bucket  string `xml:"Bucket"`
		Prefix  string `xml:"Prefix"`
		Scope   string `xml:"ReportScope"`
	}
	if err := xml.Unmarshal([]byte("<Report>"+j.ReportXML+"</Report>"), &report); err != nil || !report.Enabled {
		return err
	}
	bucket := strings.TrimPrefix(report.Bucket, "arn:aws:s3:::")
	prefix := strings.Trim(report.Prefix, "/")
	if prefix != "" {
		prefix += "/"
	}
	body := reportCSV(j.Results, report.Scope)
	sum := md5.Sum(body)
	results := fmt.Sprintf("%sjob-%s/results/%s.csv", prefix, j.ID, hex.EncodeToString(sum[:]))
	if err := s.authorizeJob(ctx, j, "s3:PutObject", "arn:aws:s3:::"+bucket+"/"+results); err != nil {
		return err
	}
	if err := s.PutObject(ctx, j.Account, j.Region, bucket, results, body); err != nil {
		return err
	}
	manifest, _ := json.Marshal(map[string]any{
		"Format": "Report_CSV_20180820", "ReportCreationDate": iso(s.now()), "Results": []map[string]string{{
			"TaskExecutionStatus": "succeeded", "Bucket": bucket, "MD5Checksum": hex.EncodeToString(sum[:]), "Key": results}},
	})
	return s.PutObject(ctx, j.Account, j.Region, bucket, fmt.Sprintf("%sjob-%s/manifest.json", prefix, j.ID), manifest)
}

// runTask runs one task and returns the HTTP status, error code and message
// that go in the report.
func (s *Service) runTask(ctx context.Context, j batchJob, op batchOperation, index int, task batchTask) (status int, code, message string) {
	fail := func(err error) (int, string, string) {
		pe := protocol.AsError(err)
		return pe.Status, pe.Code, pe.Message
	}
	object := "arn:aws:s3:::" + task.Bucket + "/" + task.Key
	with := func(key string) url.Values {
		q := url.Values{key: {""}}
		if task.VersionID != "" {
			q.Set("versionId", task.VersionID)
		}
		return q
	}
	do := func(action, resource, method, bucket, key string, query url.Values, header http.Header, body []byte) *protocolResult {
		if err := s.authorizeJob(ctx, j, action, resource); err != nil {
			pe := protocol.AsError(err)
			return &protocolResult{status: 403, code: "AccessDenied", message: pe.Message}
		}
		w := s.call(ctx, method, bucket, key, query, header, body)
		if err := asError(w); err != nil {
			pe := protocol.AsError(err)
			return &protocolResult{status: pe.Status, code: pe.Code, message: pe.Message}
		}
		return &protocolResult{status: 200}
	}
	finish := func(r *protocolResult, ok string) (int, string, string) {
		if r.code != "" {
			return r.status, r.code, r.message
		}
		return 200, "", ok
	}
	switch {
	case op.PutTagging != nil:
		var b bytes.Buffer
		b.WriteString("<Tagging><TagSet>")
		for _, t := range op.PutTagging.Tags {
			b.WriteString("<Tag><Key>" + escapeXML(t.Key) + "</Key><Value>" + escapeXML(t.Value) + "</Value></Tag>")
		}
		b.WriteString("</TagSet></Tagging>")
		return finish(do("s3:PutObjectTagging", object, http.MethodPut, task.Bucket, task.Key, with("tagging"), nil, b.Bytes()), "Successfully set tags")
	case op.DeleteTagging != nil:
		return finish(do("s3:DeleteObjectTagging", object, http.MethodDelete, task.Bucket, task.Key, with("tagging"), nil, nil), "Successfully deleted tags")
	case op.ACL != nil:
		return finish(do("s3:PutObjectAcl", object, http.MethodPut, task.Bucket, task.Key, with("acl"), http.Header{"X-Amz-Acl": {cannedACLName(op.ACL.Canned)}}, nil), "Successfully set ACL")
	case op.Restore != nil:
		tier := op.Restore.Tier
		if tier == "" {
			tier = "STANDARD"
		}
		body := fmt.Sprintf(`<RestoreRequest><Days>%d</Days><GlacierJobParameters><Tier>%s</Tier></GlacierJobParameters></RestoreRequest>`,
			op.Restore.Days, strings.ToUpper(tier[:1])+strings.ToLower(tier[1:]))
		return finish(do("s3:RestoreObject", object, http.MethodPost, task.Bucket, task.Key, with("restore"), nil, []byte(body)), "Successfully initiated restore")
	case op.Copy != nil:
		target, ok := strings.CutPrefix(op.Copy.TargetResource, "arn:aws:s3:::")
		if !ok || target == "" {
			return 400, "InvalidRequest", "The copy's TargetResource must be a bucket ARN."
		}
		if err := s.authorizeJob(ctx, j, "s3:GetObject", object); err != nil {
			return fail(err)
		}
		source := "/" + task.Bucket + "/" + encodeManifestKey(task.Key)
		if task.VersionID != "" {
			source += "?versionId=" + url.QueryEscape(task.VersionID)
		}
		header := http.Header{"X-Amz-Copy-Source": {source}}
		if op.Copy.StorageClass != "" {
			header.Set("X-Amz-Storage-Class", op.Copy.StorageClass)
		}
		if op.Copy.CannedACL != "" {
			header.Set("X-Amz-Acl", cannedACLName(op.Copy.CannedACL))
		}
		if len(op.Copy.Tagging) > 0 {
			values := url.Values{}
			for _, t := range op.Copy.Tagging {
				values.Set(t.Key, t.Value)
			}
			header.Set("X-Amz-Tagging-Directive", "REPLACE")
			header.Set("X-Amz-Tagging", values.Encode())
		}
		targetKey := op.Copy.TargetKeyPrefix + task.Key
		return finish(do("s3:PutObject", "arn:aws:s3:::"+target+"/"+targetKey, http.MethodPut, target, targetKey, nil, header, nil), "Successfully copied object")
	case op.Lambda != nil:
		return s.runLambdaTask(ctx, j, op, index, task)
	}
	return 400, "InvalidRequest", "The job has no operation aws-local runs."
}

type protocolResult struct {
	status        int
	code, message string
}

// cannedACLName turns Batch Operations' enumeration (PUBLIC_READ) into the
// header value S3 takes (public-read).
func cannedACLName(name string) string {
	return strings.ToLower(strings.ReplaceAll(name, "_", "-"))
}

func (s *Service) runLambdaTask(ctx context.Context, j batchJob, op batchOperation, index int, task batchTask) (int, string, string) {
	arn := op.Lambda.FunctionArn
	if err := s.authorizeJob(ctx, j, "lambda:InvokeFunction", arn); err != nil {
		return 403, "AccessDenied", protocol.AsError(err).Message
	}
	if s.targets == nil {
		return 500, "InternalError", "aws-local has no Lambda service to call."
	}
	taskID := strconv.Itoa(index)
	version := op.Lambda.InvocationSchemaVersion
	if version == "" {
		version = "1.0"
	}
	job := map[string]any{"id": j.ID}
	t := map[string]any{"taskId": taskID, "s3Key": task.Key, "s3VersionId": nilIfEmpty(task.VersionID)}
	if version == "2.0" {
		args := map[string]string{}
		for _, a := range op.Lambda.UserArguments {
			args[a.Key] = a.Value
		}
		job["userArguments"] = args
		t["s3BucketArn"] = "arn:aws:s3:::" + task.Bucket
	} else {
		t["s3Bucket"] = task.Bucket
	}
	event, _ := json.Marshal(map[string]any{
		"invocationSchemaVersion": version, "invocationId": uuid.NewString(), "job": job, "tasks": []any{t},
	})
	out, err := s.targets.Invoke(ctx, arn, event)
	if err != nil {
		return 500, "LambdaInvocationFailed", err.Error()
	}
	var response struct {
		Results []struct {
			TaskID       string `json:"taskId"`
			ResultCode   string `json:"resultCode"`
			ResultString string `json:"resultString"`
		} `json:"results"`
	}
	if err := json.Unmarshal(out, &response); err != nil {
		return 500, "InvalidLambdaResponse", "The function's response isn't the JSON document Batch Operations expects."
	}
	for _, r := range response.Results {
		if r.TaskID != taskID {
			continue
		}
		if r.ResultCode == "Succeeded" {
			return 200, "", r.ResultString
		}
		return 500, r.ResultCode, r.ResultString
	}
	return 500, "InvalidLambdaResponse", "The function's response has no result for the task."
}

func nilIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}
