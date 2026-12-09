package cognito

import (
	"bytes"
	"context"
	"encoding/csv"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

type importInput struct {
	UserPoolId, JobId, JobName, CloudWatchLogsRoleArn, NextToken, PasswordHashingAlgorithm string
	MaxResults                                                                             int
}
type importJob struct {
	UserPoolId, JobId, JobName, CloudWatchLogsRoleArn, Status string
	PreSignedUrl                                              string `json:",omitempty"`
	CompletionMessage                                         string `json:",omitempty"`
	CreationDate                                              protocol.Time
	StartDate, CompletionDate                                 *protocol.Time `json:",omitempty"`
	ImportedUsers, FailedUsers, SkippedUsers                  int
}
type importOutput struct{ UserImportJob *importJob }
type importList struct {
	UserImportJobs []importJob
	NextToken      string `json:",omitempty"`
}
type csvHeaderOutput struct {
	UserPoolId string
	CSVHeader  []string
}

func (s *Service) csvHeader(ctx context.Context, in *importInput) (*csvHeaderOutput, error) {
	_, p, err := s.pool(ctx, in.UserPoolId)
	if err != nil {
		return nil, err
	}
	header := []string{"cognito:username"}
	for _, attr := range p.Pool.SchemaAttributes {
		if attr.Name != "sub" && !strings.HasPrefix(attr.Name, "dev:") {
			header = append(header, attr.Name)
		}
	}
	return &csvHeaderOutput{UserPoolId: in.UserPoolId, CSVHeader: append(header, "cognito:mfa_enabled")}, nil
}

func (s *Service) createImport(ctx context.Context, in *importInput) (*importOutput, error) {
	sc, _, err := s.pool(ctx, in.UserPoolId)
	if err != nil {
		return nil, err
	}
	if in.JobName == "" || in.CloudWatchLogsRoleArn == "" {
		return nil, invalidParam("JobName and CloudWatchLogsRoleArn are required.")
	}
	if in.PasswordHashingAlgorithm != "" {
		return nil, invalidParam("Password hashes are not supported in import jobs.")
	}
	job := &importJob{UserPoolId: in.UserPoolId, JobId: "import-" + s.token(12), JobName: in.JobName, CloudWatchLogsRoleArn: in.CloudWatchLogsRoleArn,
		Status: "Created", CreationDate: protocol.At(s.now())}
	q := url.Values{"job": {job.JobId}, "token": {s.token(32)}}
	job.PreSignedUrl = s.issuer(in.UserPoolId) + "/import?" + q.Encode()
	return &importOutput{job}, putObj(ctx, sc.db, in.UserPoolId, "import", job.JobId, job)
}

func (s *Service) uploadImport(w http.ResponseWriter, r *http.Request, poolID string) {
	if r.Method != http.MethodPut {
		w.Header().Set("Allow", "PUT")
		w.WriteHeader(405)
		return
	}
	ctx := r.Context()
	sc, _, err := s.findPool(ctx, poolID)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	key := r.URL.Query().Get("job")
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 10<<20))
	if err != nil {
		http.Error(w, "Could not read CSV upload.", 400)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	job, err := getObj[importJob](ctx, sc.db, poolID, "import", key)
	if err != nil || job == nil || job.Status != "Created" || !s.now().Before(job.CreationDate.Add(24*time.Hour)) {
		http.Error(w, "Upload URL is invalid or expired.", 403)
		return
	}
	target, _ := url.Parse(job.PreSignedUrl)
	if target.Query().Get("token") != r.URL.Query().Get("token") {
		http.Error(w, "Upload URL is invalid or expired.", 403)
		return
	}
	if err := putObj(ctx, sc.db, poolID, "import-csv", key, data); err != nil {
		http.Error(w, "Could not save CSV upload.", 500)
		return
	}
	w.WriteHeader(200)
}

func (s *Service) importOperation(ctx context.Context, in *importInput, op string) (*importOutput, error) {
	sc, _, err := s.pool(ctx, in.UserPoolId)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	job, err := getObj[importJob](ctx, sc.db, in.UserPoolId, "import", in.JobId)
	if err != nil {
		return nil, err
	}
	if job == nil {
		return nil, notFound("User import job %s does not exist.", in.JobId)
	}
	if job.Status == "Created" && !s.now().Before(job.CreationDate.Add(24*time.Hour)) {
		job.Status = "Expired"
	}
	if op == "describe" {
		return &importOutput{job}, nil
	}
	switch op {
	case "start":
		if job.Status != "Created" {
			return nil, fail("PreconditionNotMetException", "User import job cannot be started in its current state.")
		}
		data, err := getObj[[]byte](ctx, sc.db, in.UserPoolId, "import-csv", in.JobId)
		if err != nil {
			return nil, err
		}
		if data == nil {
			return nil, fail("PreconditionNotMetException", "Upload a CSV file before starting the import job.")
		}
		job.Status = "Pending"
		job.StartDate = protocol.TimePtr(s.now())
		return &importOutput{job}, putObj(ctx, sc.db, in.UserPoolId, "import", in.JobId, job)
	case "stop":
		if job.Status != "Pending" && job.Status != "InProgress" {
			return nil, fail("PreconditionNotMetException", "User import job is not running.")
		}
		job.Status = "Stopped"
		job.CompletionMessage = "User import stopped."
		return &importOutput{job}, s.finishImport(ctx, sc, job, nil)
	}
	return nil, invalidParam("Invalid user import operation.")
}

func (s *Service) finishImport(ctx context.Context, sc scope, job *importJob, run func(queryer) error) error {
	tx, err := sc.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if run != nil {
		if err := run(tx); err != nil {
			return err
		}
	}
	job.CompletionDate = protocol.TimePtr(s.now())
	if err := putObj(ctx, tx, job.UserPoolId, "import", job.JobId, job); err != nil {
		return err
	}
	if err := delObj(ctx, tx, job.UserPoolId, "import-csv", job.JobId); err != nil {
		return err
	}
	return tx.Commit()
}

// Tick processes pending CSV uploads using the service clock. The job and all
// imported users commit together, so a failed database operation can be retried.
func (s *Service) Tick(ctx context.Context) {
	for _, account := range s.accounts(ctx) {
		if ctx.Err() != nil {
			return
		}
		sc, err := s.scopeFor(account)
		if err != nil {
			continue
		}
		jobs, err := listObjs[importJob](ctx, sc.db, "", "import")
		if err != nil {
			continue
		}
		for _, job := range jobs {
			if job.Status == "Pending" {
				s.runImport(ctx, sc, job)
			}
		}
	}
}

func (s *Service) runImport(ctx context.Context, sc scope, pending importJob) {
	s.mu.Lock()
	defer s.mu.Unlock()
	job, err := getObj[importJob](ctx, sc.db, pending.UserPoolId, "import", pending.JobId)
	if err != nil || job == nil || job.Status != "Pending" {
		return
	}
	p, err := s.loadPool(ctx, sc, job.UserPoolId)
	if err != nil {
		return
	}
	s.finishImport(ctx, sc, job, func(db queryer) error {
		data, err := getObj[[]byte](ctx, db, job.UserPoolId, "import-csv", job.JobId)
		if err != nil {
			return err
		}
		if data == nil {
			job.Status, job.CompletionMessage = "Failed", "CSV upload is missing."
			return nil
		}
		return s.importRows(ctx, db, p, job, *data)
	})
}

func (s *Service) importRows(ctx context.Context, db queryer, p *poolRecord, job *importJob, data []byte) error {
	csvReader := csv.NewReader(bytes.NewReader(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))))
	header, err := csvReader.Read()
	if err != nil || !slices.Contains(header, "cognito:username") {
		job.Status, job.CompletionMessage = "Failed", "CSV header must include cognito:username."
		return nil
	}
	for {
		row, err := csvReader.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			job.FailedUsers++
			continue
		}
		attrs := map[string]string{}
		var name string
		for i, col := range header {
			if col == "cognito:username" {
				name = row[i]
				continue
			}
			if col != "cognito:mfa_enabled" && row[i] != "" {
				attrs[col] = row[i]
			}
		}
		if p.resolveNewUsername(name, attrs) != nil || p.checkAttrs(attrs, nil, true) != nil || checkContact(attrs) != nil {
			job.FailedUsers++
			continue
		}
		var exists bool
		if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM cognito_users WHERE pool_id = ? AND username = ?)`, p.Pool.Id, p.ukey(name)).Scan(&exists); err != nil {
			return err
		}
		if exists {
			job.SkippedUsers++
			continue
		}
		u := s.newUser(p, name, attrs, statusReset)
		if err := insertUser(ctx, db, p, u); err != nil {
			return err
		}
		job.ImportedUsers++
	}
	job.Status, job.CompletionMessage = "Succeeded", "User import completed."
	return nil
}

func (s *Service) listImports(ctx context.Context, in *importInput) (*importList, error) {
	sc, _, err := s.pool(ctx, in.UserPoolId)
	if err != nil {
		return nil, err
	}
	all, err := listObjs[importJob](ctx, sc.db, in.UserPoolId, "import")
	if err != nil {
		return nil, err
	}
	for i := range all {
		if all[i].Status == "Created" && !s.now().Before(all[i].CreationDate.Add(24*time.Hour)) {
			all[i].Status = "Expired"
		}
		all[i].PreSignedUrl = ""
	}
	page, next, err := paginate(all, in.MaxResults, in.NextToken)
	return &importList{UserImportJobs: append([]importJob{}, page...), NextToken: next}, err
}

func (s *Service) registerImports() {
	protocol.Register(s.table, "GetCSVHeader", s.csvHeader)
	protocol.Register(s.table, "CreateUserImportJob", s.createImport)
	protocol.Register(s.table, "ListUserImportJobs", s.listImports)
	for name, op := range map[string]string{"DescribeUserImportJob": "describe", "StartUserImportJob": "start", "StopUserImportJob": "stop"} {
		protocol.Register(s.table, name, func(ctx context.Context, in *importInput) (*importOutput, error) {
			return s.importOperation(ctx, in, op)
		})
	}
}
