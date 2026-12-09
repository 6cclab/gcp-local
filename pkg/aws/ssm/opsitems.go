package ssm

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

const opsSchema = `CREATE TABLE ssm_opsitems (
 region TEXT NOT NULL, id TEXT NOT NULL, data TEXT NOT NULL, PRIMARY KEY(region,id)
);`

type operationalValue struct {
	Type  string
	Value string
}

type opsInput struct {
	Title           string
	Description     string
	Source          string
	Severity        string
	Category        string
	OpsItemType     string
	Priority        *int32
	OperationalData map[string]operationalValue
}

type opsID struct {
	OpsItemId string
}

type opsItem struct {
	opsID
	opsInput
	Status           string
	CreatedTime      *protocol.Time
	LastModifiedTime *protocol.Time
	CreatedBy        string
	LastModifiedBy   string
}

type opsGet struct{ OpsItem *opsItem }
type opsDescribe struct {
	MaxResults     int
	NextToken      string
	OpsItemFilters []struct {
		Key      string
		Operator string
		Values   []string
	}
}
type opsList struct {
	OpsItemSummaries []opsItem
	NextToken        string
}

func (s *Service) registerOpsItems() {
	protocol.Register(s.table, "CreateOpsItem", s.createOpsItem)
	protocol.Register(s.table, "GetOpsItem", s.getOpsItem)
	protocol.Register(s.table, "DescribeOpsItems", s.describeOpsItems)
}

func (s *Service) createOpsItem(ctx context.Context, in *opsInput) (*opsID, error) {
	if in.Title == "" || in.Description == "" || in.Source == "" {
		return nil, invalid("Title, Description, and Source are required.")
	}
	db, c, err := s.db(ctx)
	if err != nil {
		return nil, err
	}
	id := opsID{"oi-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]}
	now := protocol.TimePtr(s.now())
	item := opsItem{opsID: id, opsInput: *in, Status: "Open", CreatedTime: now, LastModifiedTime: now, CreatedBy: c.Arn, LastModifiedBy: c.Arn}
	raw, err := json.Marshal(item)
	if err != nil {
		return nil, err
	}
	_, err = db.ExecContext(ctx, `INSERT INTO ssm_opsitems(region,id,data) VALUES(?,?,?)`, c.Region, id.OpsItemId, raw)
	return &id, err
}

func (s *Service) getOpsItem(ctx context.Context, in *opsID) (*opsGet, error) {
	db, c, err := s.db(ctx)
	if err != nil {
		return nil, err
	}
	var raw []byte
	err = db.QueryRowContext(ctx, `SELECT data FROM ssm_opsitems WHERE region=? AND id=?`, c.Region, in.OpsItemId).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ssmerr("OpsItemNotFoundException", "OpsItem %s does not exist.", in.OpsItemId)
	}
	if err != nil {
		return nil, err
	}
	var item opsItem
	err = json.Unmarshal(raw, &item)
	return &opsGet{&item}, err
}

func (s *Service) describeOpsItems(ctx context.Context, in *opsDescribe) (*opsList, error) {
	db, c, err := s.db(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, `SELECT data FROM ssm_opsitems WHERE region=? ORDER BY id`, c.Region)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []opsItem{}
	for rows.Next() {
		var raw []byte
		var item opsItem
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(raw, &item); err != nil {
			return nil, err
		}
		if matchesOpsItem(item, in) {
			items = append(items, item)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	page, next, err := pageOf(items, in.MaxResults, in.NextToken, 50, 50)
	return &opsList{page, next}, err
}

func matchesOpsItem(item opsItem, in *opsDescribe) bool {
	fields := map[string]string{"Status": item.Status, "Source": item.Source, "Title": item.Title, "OpsItemId": item.OpsItemId, "Severity": item.Severity, "Category": item.Category, "OpsItemType": item.OpsItemType}
	if item.Priority != nil {
		fields["Priority"] = fmt.Sprint(*item.Priority)
	}
	for _, filter := range in.OpsItemFilters {
		field, ok := fields[filter.Key]
		if !ok {
			return false
		}
		match := false
		for _, v := range filter.Values {
			match = match || field == v || filter.Operator == "Contains" && strings.Contains(field, v)
		}
		if !match {
			return false
		}
	}
	return true
}

func (s *Service) Receive(ctx context.Context, target string, message awslocal.Message) error {
	arn, err := awslocal.ParseARN(target)
	if err != nil {
		return err
	}
	source, _ := awslocal.ParseARN(message.Source)
	account, region := arn.Account, arn.Region
	if account == "" {
		account = source.Account
	}
	if region == "" {
		region = source.Region
	}
	ctx = protocol.WithCaller(ctx, protocol.Caller{Account: account, Region: region, Arn: "cloudwatch.amazonaws.com"})
	if severity, ok := strings.CutPrefix(arn.Resource, "opsitem:"); arn.Service == "ssm" && ok {
		var event struct{ AlarmName, NewStateValue, NewStateReason string }
		if err := json.Unmarshal(message.Body, &event); err != nil {
			return err
		}
		related, _ := json.Marshal([]map[string]string{{"arn": message.Source}})
		_, err := s.createOpsItem(ctx, &opsInput{Title: fmt.Sprintf("CloudWatch alarm - '%s' is in %s state", event.AlarmName, event.NewStateValue), Description: event.NewStateReason, Source: "CloudWatch", Severity: strings.Split(severity, "#")[0], Category: opsItemCategory(severity),
			OperationalData: map[string]operationalValue{"/aws/resources": {Type: "SearchableString", Value: string(related)}}})
		return err
	}
	if definition, ok := strings.CutPrefix(arn.Resource, "automation-definition/"); arn.Service == "ssm" && ok {
		name, version, _ := strings.Cut(definition, ":")
		_, err := serial(s, s.startAutomation)(ctx, &StartAutomationExecutionInput{DocumentName: name, DocumentVersion: version})
		return err
	}
	if arn.Service == "ssm-incidents" && strings.HasPrefix(arn.Resource, "responseplan/") {
		db, _, err := s.db(ctx)
		if err != nil {
			return err
		}
		return s.outbox.Record(ctx, db, region, awslocal.OutboxMessage{Destination: target, Source: message.Source, Body: string(message.Body), Time: s.now(), Kind: "Incident", ID: uuid.NewString()})
	}
	return fmt.Errorf("unsupported Systems Manager target %s", target)
}

func (s *Service) Messages(ctx context.Context, account, region string, filter awslocal.MessageFilter) ([]awslocal.OutboxMessage, error) {
	return s.outbox.Messages(ctx, account, region, filter)
}

func (s *Service) ClearMessages(ctx context.Context, account, region string) error {
	return s.outbox.ClearMessages(ctx, account, region)
}

func opsItemCategory(resource string) string {
	_, category, _ := strings.Cut(resource, "#CATEGORY=")
	return category
}
