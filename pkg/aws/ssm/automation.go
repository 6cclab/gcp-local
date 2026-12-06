package ssm

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/google/uuid"
	"sigs.k8s.io/yaml"

	"gcp-local/pkg/aws/awslocal"
	"gcp-local/pkg/aws/protocol"
)

const automationSchema = `
CREATE TABLE ssm_documents (
 region TEXT NOT NULL, name TEXT NOT NULL, data TEXT NOT NULL, PRIMARY KEY(region,name)
);
CREATE TABLE ssm_automations (
 region TEXT NOT NULL, id TEXT NOT NULL, data TEXT NOT NULL, PRIMARY KEY(region,id)
);`

type createDocumentInput struct {
	Name, Content, DocumentType, DocumentFormat string
}

type documentDescription struct {
	Name, DocumentType, DocumentFormat, DocumentVersion, DefaultVersion, LatestVersion, Status string
	CreatedDate                                                                                *protocol.Time
}

type automationRunbook struct {
	AssumeRole string
	Parameters map[string]struct{ Default any }
	MainSteps  []struct {
		Name, Action string
		Inputs       map[string]any
		IsEnd        bool
	}
}

type automationInput struct {
	DocumentName, DocumentVersion string
	Parameters                    map[string][]string
}

type automationID struct{ AutomationExecutionId string }

type automationExecution struct {
	automationID
	automationInput
	AutomationExecutionStatus, ExecutedBy, FailureMessage string
	ExecutionStartTime, ExecutionEndTime                  *protocol.Time
}

type AutomationInvoker func(ctx context.Context, role, source, service, operation string, input []byte) error

func (s *Service) SetAutomationInvoker(invoke AutomationInvoker) { s.invokeAutomation = invoke }

func (s *Service) registerAutomation() {
	protocol.Register(s.table, "CreateDocument", s.createDocument)
	protocol.Register(s.table, "DeleteDocument", s.deleteDocument)
	protocol.Register(s.table, "StartAutomationExecution", s.startAutomation)
	protocol.Register(s.table, "GetAutomationExecution", s.getAutomation)
}

var documentName = regexp.MustCompile(`^[a-zA-Z0-9_.-]{3,128}$`)
var automationParameter = regexp.MustCompile(`\{\{\s*([\w:.-]+)\s*\}\}`)

func (s *Service) createDocument(ctx context.Context, in *createDocumentInput) (*struct{ DocumentDescription documentDescription }, error) {
	if !documentName.MatchString(in.Name) || in.DocumentType != "Automation" {
		return nil, ssmerr("InvalidDocument", "Specify the name of an Automation document.")
	}
	var book automationRunbook
	if err := yaml.Unmarshal([]byte(in.Content), &book); err != nil || len(book.MainSteps) == 0 {
		return nil, ssmerr("InvalidDocumentContent", "Specify a valid Automation runbook with at least one step.")
	}
	db, c, err := s.db(ctx)
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(book)
	if err != nil {
		return nil, ssmerr("InvalidDocumentContent", "Invalid Automation runbook.")
	}
	res, err := db.ExecContext(ctx, `INSERT OR IGNORE INTO ssm_documents(region,name,data) VALUES(?,?,?)`, c.Region, in.Name, raw)
	if err != nil {
		return nil, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, ssmerr("DocumentAlreadyExists", "Document %s already exists.", in.Name)
	}
	format := in.DocumentFormat
	if format == "" {
		format = "JSON"
	}
	out := documentDescription{Name: in.Name, DocumentType: "Automation", DocumentFormat: format, DocumentVersion: "1", DefaultVersion: "1", LatestVersion: "1", Status: "Active", CreatedDate: protocol.TimePtr(s.now())}
	return &struct{ DocumentDescription documentDescription }{out}, nil
}

func (s *Service) deleteDocument(ctx context.Context, in *struct{ Name string }) (*struct{}, error) {
	db, c, err := s.db(ctx)
	if err != nil {
		return nil, err
	}
	_, err = db.ExecContext(ctx, `DELETE FROM ssm_documents WHERE region=? AND name=?`, c.Region, in.Name)
	return nil, err
}

func (s *Service) startAutomation(ctx context.Context, in *automationInput) (*automationID, error) {
	db, c, err := s.db(ctx)
	if err != nil {
		return nil, err
	}
	if in.DocumentVersion != "" && in.DocumentVersion != "1" && in.DocumentVersion != "$DEFAULT" && in.DocumentVersion != "$LATEST" {
		return nil, ssmerr("AutomationDefinitionVersionNotFoundException", "Automation document version %s does not exist.", in.DocumentVersion)
	}
	var raw []byte
	err = db.QueryRowContext(ctx, `SELECT data FROM ssm_documents WHERE region=? AND name=?`, c.Region, in.DocumentName).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ssmerr("AutomationDefinitionNotFoundException", "Automation document %s does not exist.", in.DocumentName)
	}
	if err != nil {
		return nil, err
	}
	var book automationRunbook
	if err = json.Unmarshal(raw, &book); err != nil {
		return nil, err
	}
	id := automationID{uuid.NewString()}
	execution := automationExecution{automationID: id, automationInput: *in, AutomationExecutionStatus: "InProgress", ExecutedBy: c.Arn, ExecutionStartTime: protocol.TimePtr(s.now())}
	execution.DocumentVersion = "1"
	if err := saveAutomation(ctx, db, c.Region, execution); err != nil {
		return nil, err
	}
	source := awslocal.MakeARN("ssm", c.Region, c.Account, "automation-execution/"+id.AutomationExecutionId)
	execution.AutomationExecutionStatus = "Success"
	if err := s.runAutomation(ctx, source, book, in.Parameters); err != nil {
		execution.AutomationExecutionStatus = "Failed"
		execution.FailureMessage = err.Error()
	}
	execution.ExecutionEndTime = protocol.TimePtr(s.now())
	return &id, saveAutomation(context.WithoutCancel(ctx), db, c.Region, execution)
}

func saveAutomation(ctx context.Context, db *sql.DB, region string, execution automationExecution) error {
	raw, err := json.Marshal(execution)
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, `INSERT OR REPLACE INTO ssm_automations(region,id,data) VALUES(?,?,?)`, region, execution.AutomationExecutionId, raw)
	return err
}

func (s *Service) getAutomation(ctx context.Context, in *automationID) (*struct{ AutomationExecution automationExecution }, error) {
	db, c, err := s.db(ctx)
	if err != nil {
		return nil, err
	}
	var raw []byte
	err = db.QueryRowContext(ctx, `SELECT data FROM ssm_automations WHERE region=? AND id=?`, c.Region, in.AutomationExecutionId).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ssmerr("AutomationExecutionNotFoundException", "Automation execution %s does not exist.", in.AutomationExecutionId)
	}
	if err != nil {
		return nil, err
	}
	var out struct{ AutomationExecution automationExecution }
	err = json.Unmarshal(raw, &out.AutomationExecution)
	return &out, err
}

func (s *Service) runAutomation(ctx context.Context, source string, book automationRunbook, params map[string][]string) error {
	c := protocol.CallerFrom(ctx)
	vars := map[string]any{"global:ACCOUNT_ID": c.Account, "global:REGION": c.Region}
	for key, param := range book.Parameters {
		if param.Default != nil {
			vars[key] = param.Default
		}
	}
	for key, values := range params {
		if len(values) == 1 {
			vars[key] = values[0]
		} else {
			vars[key] = values
		}
	}
	role, _ := automationValue(book.AssumeRole, vars).(string)
	for _, step := range book.MainSteps {
		if step.Action != "aws:executeAwsApi" || s.invokeAutomation == nil {
			return fmt.Errorf("unsupported Automation action %s in step %s", step.Action, step.Name)
		}
		input := automationValue(step.Inputs, vars).(map[string]any)
		service, _ := input["Service"].(string)
		operation, _ := input["Api"].(string)
		delete(input, "Service")
		delete(input, "Api")
		raw, err := json.Marshal(input)
		if err != nil {
			return err
		}
		if err := s.invokeAutomation(ctx, role, source, service, operation, raw); err != nil {
			return fmt.Errorf("Automation step %s: %w", step.Name, err)
		}
		if step.IsEnd {
			break
		}
	}
	return nil
}

func automationValue(v any, vars map[string]any) any {
	switch v := v.(type) {
	case string:
		if m := automationParameter.FindStringSubmatch(v); len(m) > 0 && m[0] == v {
			if replacement, ok := vars[m[1]]; ok {
				return replacement
			}
		}
		return automationParameter.ReplaceAllStringFunc(v, func(token string) string {
			key := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(token, "{{"), "}}"))
			if replacement, ok := vars[key]; ok {
				return fmt.Sprint(replacement)
			}
			return token
		})
	case map[string]any:
		out := make(map[string]any, len(v))
		for key, value := range v {
			out[key] = automationValue(value, vars)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, value := range v {
			out[i] = automationValue(value, vars)
		}
		return out
	default:
		return v
	}
}
