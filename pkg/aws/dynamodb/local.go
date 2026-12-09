package dynamodb

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

// migrations is the schema for what aws-local keeps beside DynamoDB Local's
// tables. Append new steps; never edit old ones.
var migrations = []string{`
CREATE TABLE ddb_settings (
	region     TEXT NOT NULL,
	table_name TEXT NOT NULL,
	kind       TEXT NOT NULL,
	data       TEXT NOT NULL,
	PRIMARY KEY (region, table_name, kind)
);
`}

// The kinds of setting kept per table.
const (
	kindTags   = "tags"
	kindPITR   = "pitr"
	kindPolicy = "policy"
)

type tag struct {
	Key   string `json:"Key"`
	Value string `json:"Value"`
}

type pitr struct {
	Enabled bool  `json:"enabled"`
	Days    int32 `json:"days"`
	Since   int64 `json:"since"` // when it was turned on, unix seconds
}

type policy struct {
	Document string `json:"document"`
	Revision string `json:"revision"`
}

func (s *Service) settingsDB(ctx context.Context) (*sql.DB, protocol.Caller, error) {
	c := protocol.CallerFrom(ctx)
	db, err := s.dbs.For(c.Account)
	return db, c, err
}

func (s *Service) getSetting(ctx context.Context, table, kind string, v any) (bool, error) {
	db, c, err := s.settingsDB(ctx)
	if err != nil {
		return false, err
	}
	var data string
	err = db.QueryRowContext(ctx, `SELECT data FROM ddb_settings WHERE region = ? AND table_name = ? AND kind = ?`, c.Region, table, kind).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, json.Unmarshal([]byte(data), v)
}

func (s *Service) setSetting(ctx context.Context, table, kind string, v any) error {
	db, c, err := s.settingsDB(ctx)
	if err != nil {
		return err
	}
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, `INSERT INTO ddb_settings (region, table_name, kind, data) VALUES (?, ?, ?, ?)
		ON CONFLICT (region, table_name, kind) DO UPDATE SET data = excluded.data`, c.Region, table, kind, string(data))
	return err
}

func (s *Service) deleteSetting(ctx context.Context, table, kind string) error {
	db, c, err := s.settingsDB(ctx)
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, `DELETE FROM ddb_settings WHERE region = ? AND table_name = ? AND kind = ?`, c.Region, table, kind)
	return err
}

// forget drops a deleted table's settings, so a new table with its name
// starts clean.
func (s *Service) forget(ctx context.Context, table string) error {
	db, c, err := s.settingsDB(ctx)
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, `DELETE FROM ddb_settings WHERE region = ? AND table_name = ?`, c.Region, table)
	return err
}

// tableExists asks DynamoDB Local, so its ResourceNotFoundException comes
// back as is.
func (s *Service) tableExists(ctx context.Context, table string) error {
	body, _ := json.Marshal(map[string]string{"TableName": table})
	_, err := s.call(ctx, TargetPrefix+".DescribeTable", body)
	return err
}

// resolveARN checks that an ARN names an existing table of the caller's.
func (s *Service) resolveARN(ctx context.Context, arn string) (string, error) {
	c := protocol.CallerFrom(ctx)
	table, ok := tableFromARN(arn, c.Account, c.Region)
	if !ok {
		return "", protocol.NotFound("ResourceNotFoundException", "Requested resource not found: ResourceArn: %s not found", arn)
	}
	return table, s.tableExists(ctx, table)
}

func (s *Service) tags(ctx context.Context, table string) (map[string]string, error) {
	m := map[string]string{}
	_, err := s.getSetting(ctx, table, kindTags, &m)
	return m, err
}

func (s *Service) addTags(ctx context.Context, table string, add []tag) error {
	m, err := s.tags(ctx, table)
	if err != nil {
		return err
	}
	for _, t := range add {
		m[t.Key] = t.Value
	}
	if len(m) > 50 {
		return protocol.Invalid("One or more parameter values were invalid: A table can have at most 50 tags.")
	}
	return s.setSetting(ctx, table, kindTags, m)
}

func sortedTags(m map[string]string) []tag {
	out := make([]tag, 0, len(m))
	for k, v := range m {
		out = append(out, tag{k, v})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out
}

type arnIn struct {
	ResourceArn string `json:"ResourceArn"`
}

type tableIn struct {
	TableName string `json:"TableName"`
}

type backupsOut struct {
	ContinuousBackupsDescription continuousBackups `json:"ContinuousBackupsDescription"`
}

type continuousBackups struct {
	ContinuousBackupsStatus        string   `json:"ContinuousBackupsStatus"`
	PointInTimeRecoveryDescription pitrDesc `json:"PointInTimeRecoveryDescription"`
}

type pitrDesc struct {
	PointInTimeRecoveryStatus  string         `json:"PointInTimeRecoveryStatus"`
	RecoveryPeriodInDays       *int32         `json:"RecoveryPeriodInDays,omitempty"`
	EarliestRestorableDateTime *protocol.Time `json:"EarliestRestorableDateTime,omitempty"`
	LatestRestorableDateTime   *protocol.Time `json:"LatestRestorableDateTime,omitempty"`
}

func (s *Service) describeBackups(ctx context.Context, table string) (*backupsOut, error) {
	var p pitr
	if _, err := s.getSetting(ctx, table, kindPITR, &p); err != nil {
		return nil, err
	}
	d := pitrDesc{PointInTimeRecoveryStatus: "DISABLED"}
	if p.Enabled {
		now := s.opts.Now()
		// Restorable from the recovery period ago, or from when recovery
		// was turned on, whichever is later.
		earliest := now.AddDate(0, 0, -int(p.Days))
		if since := time.Unix(p.Since, 0); since.After(earliest) {
			earliest = since
		}
		d = pitrDesc{PointInTimeRecoveryStatus: "ENABLED", RecoveryPeriodInDays: &p.Days,
			EarliestRestorableDateTime: protocol.TimePtr(earliest), LatestRestorableDateTime: protocol.TimePtr(now)}
	}
	return &backupsOut{continuousBackups{ContinuousBackupsStatus: "ENABLED", PointInTimeRecoveryDescription: d}}, nil
}

// registerLocal adds the operations aws-local serves itself to t.
func (s *Service) registerLocal(t *protocol.Table) {
	protocol.Register(t, "TagResource", func(ctx context.Context, in *struct {
		ResourceArn string `json:"ResourceArn"`
		Tags        []tag  `json:"Tags"`
	}) (*struct{}, error) {
		table, err := s.resolveARN(ctx, in.ResourceArn)
		if err != nil {
			return nil, err
		}
		return &struct{}{}, s.addTags(ctx, table, in.Tags)
	})
	protocol.Register(t, "UntagResource", func(ctx context.Context, in *struct {
		ResourceArn string   `json:"ResourceArn"`
		TagKeys     []string `json:"TagKeys"`
	}) (*struct{}, error) {
		table, err := s.resolveARN(ctx, in.ResourceArn)
		if err != nil {
			return nil, err
		}
		m, err := s.tags(ctx, table)
		if err != nil {
			return nil, err
		}
		for _, k := range in.TagKeys {
			delete(m, k)
		}
		return &struct{}{}, s.setSetting(ctx, table, kindTags, m)
	})
	protocol.Register(t, "ListTagsOfResource", func(ctx context.Context, in *arnIn) (*struct {
		Tags []tag `json:"Tags"`
	}, error) {
		table, err := s.resolveARN(ctx, in.ResourceArn)
		if err != nil {
			return nil, err
		}
		m, err := s.tags(ctx, table)
		if err != nil {
			return nil, err
		}
		return &struct {
			Tags []tag `json:"Tags"`
		}{sortedTags(m)}, nil
	})
	protocol.Register(t, "DescribeContinuousBackups", func(ctx context.Context, in *tableIn) (*backupsOut, error) {
		if err := s.tableExists(ctx, in.TableName); err != nil {
			return nil, asTableNotFound(err, in.TableName)
		}
		return s.describeBackups(ctx, in.TableName)
	})
	protocol.Register(t, "UpdateContinuousBackups", func(ctx context.Context, in *struct {
		TableName                        string `json:"TableName"`
		PointInTimeRecoverySpecification struct {
			PointInTimeRecoveryEnabled bool   `json:"PointInTimeRecoveryEnabled"`
			RecoveryPeriodInDays       *int32 `json:"RecoveryPeriodInDays"`
		} `json:"PointInTimeRecoverySpecification"`
	}) (*backupsOut, error) {
		if err := s.tableExists(ctx, in.TableName); err != nil {
			return nil, asTableNotFound(err, in.TableName)
		}
		spec := in.PointInTimeRecoverySpecification
		var p pitr
		if _, err := s.getSetting(ctx, in.TableName, kindPITR, &p); err != nil {
			return nil, err
		}
		days := int32(35)
		if spec.RecoveryPeriodInDays != nil {
			days = *spec.RecoveryPeriodInDays
			if days < 1 || days > 35 {
				return nil, protocol.Invalid("RecoveryPeriodInDays must be between 1 and 35.")
			}
		}
		if spec.PointInTimeRecoveryEnabled && !p.Enabled {
			p.Since = s.opts.Now().Unix()
		}
		p.Enabled, p.Days = spec.PointInTimeRecoveryEnabled, days
		if err := s.setSetting(ctx, in.TableName, kindPITR, p); err != nil {
			return nil, err
		}
		return s.describeBackups(ctx, in.TableName)
	})
	protocol.Register(t, "GetResourcePolicy", func(ctx context.Context, in *arnIn) (*struct {
		Policy     string `json:"Policy"`
		RevisionId string `json:"RevisionId"`
	}, error) {
		table, err := s.resolveARN(ctx, in.ResourceArn)
		if err != nil {
			return nil, err
		}
		var p policy
		ok, err := s.getSetting(ctx, table, kindPolicy, &p)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, protocol.NotFound("PolicyNotFoundException", "Resource-based policy not found for the provided ResourceArn: %s", in.ResourceArn)
		}
		return &struct {
			Policy     string `json:"Policy"`
			RevisionId string `json:"RevisionId"`
		}{p.Document, p.Revision}, nil
	})
	protocol.Register(t, "PutResourcePolicy", func(ctx context.Context, in *struct {
		ResourceArn        string `json:"ResourceArn"`
		Policy             string `json:"Policy"`
		ExpectedRevisionId string `json:"ExpectedRevisionId"`
	}) (*revisionOut, error) {
		table, err := s.resolveARN(ctx, in.ResourceArn)
		if err != nil {
			return nil, err
		}
		if !json.Valid([]byte(in.Policy)) {
			return nil, protocol.Invalid("Invalid policy document: it isn't valid JSON.")
		}
		var p policy
		ok, err := s.getSetting(ctx, table, kindPolicy, &p)
		if err != nil {
			return nil, err
		}
		if in.ExpectedRevisionId != "" && (!ok || in.ExpectedRevisionId != p.Revision) {
			return nil, protocol.NotFound("PolicyNotFoundException", "The revision ID you gave doesn't match the policy's: %s", in.ExpectedRevisionId)
		}
		p = policy{Document: in.Policy, Revision: awslocal.NewID("")}
		return &revisionOut{p.Revision}, s.setSetting(ctx, table, kindPolicy, p)
	})
	protocol.Register(t, "DeleteResourcePolicy", func(ctx context.Context, in *struct {
		ResourceArn        string `json:"ResourceArn"`
		ExpectedRevisionId string `json:"ExpectedRevisionId"`
	}) (*revisionOut, error) {
		table, err := s.resolveARN(ctx, in.ResourceArn)
		if err != nil {
			return nil, err
		}
		var p policy
		ok, err := s.getSetting(ctx, table, kindPolicy, &p)
		if err != nil {
			return nil, err
		}
		if !ok || (in.ExpectedRevisionId != "" && in.ExpectedRevisionId != p.Revision) {
			return nil, protocol.NotFound("PolicyNotFoundException", "Resource-based policy not found for the provided ResourceArn: %s", in.ResourceArn)
		}
		return &revisionOut{p.Revision}, s.deleteSetting(ctx, table, kindPolicy)
	})
	protocol.Register(t, "DescribeKinesisStreamingDestination", func(ctx context.Context, in *tableIn) (*struct {
		TableName                     string `json:"TableName"`
		KinesisDataStreamDestinations []any  `json:"KinesisDataStreamDestinations"`
	}, error) {
		if err := s.tableExists(ctx, in.TableName); err != nil {
			return nil, asTableNotFound(err, in.TableName)
		}
		return &struct {
			TableName                     string `json:"TableName"`
			KinesisDataStreamDestinations []any  `json:"KinesisDataStreamDestinations"`
		}{in.TableName, []any{}}, nil
	})
}

type revisionOut struct {
	RevisionId string `json:"RevisionId"`
}

// asTableNotFound gives DescribeContinuousBackups and friends the error
// DynamoDB uses for a missing table in them.
func asTableNotFound(err error, table string) error {
	if e := protocol.AsError(err); e.Code == "ResourceNotFoundException" {
		return protocol.NotFound("TableNotFoundException", "Table not found: %s", table)
	}
	return err
}

// consoleOps are the DynamoDB Local operations the console calls.
var consoleOps = []string{
	"ListTables", "DescribeTable", "CreateTable", "UpdateTable", "DeleteTable",
	"DescribeTimeToLive", "UpdateTimeToLive",
	"Scan", "Query", "GetItem", "PutItem", "UpdateItem", "DeleteItem", "BatchWriteItem",
}

// newConsoleTable is the console's table: the operations served here, and
// the console's DynamoDB Local operations, forwarded as raw JSON through the
// same path SDK calls take.
func (s *Service) newConsoleTable() *protocol.Table {
	t := protocol.NewTable("dynamodb")
	s.registerLocal(t)
	for _, name := range consoleOps {
		protocol.Register(t, name, func(ctx context.Context, in *json.RawMessage) (*json.RawMessage, error) {
			body := []byte(*in)
			if len(body) == 0 {
				body = []byte("{}")
			}
			out, err := s.Call(ctx, name, body)
			if err != nil {
				return nil, err
			}
			raw := json.RawMessage(out)
			return &raw, nil
		})
	}
	return t
}

// CallStreams runs a DynamoDB Streams operation (DescribeStream,
// GetShardIterator, GetRecords) for the caller in ctx: for Lambda's stream
// event sources.
func (s *Service) CallStreams(ctx context.Context, op string, body []byte) ([]byte, error) {
	return s.call(ctx, StreamsPrefix+"."+op, body)
}

// Call runs a DynamoDB operation for the caller in ctx, as an SDK call
// would: for the console, and for Lambda's stream event sources.
func (s *Service) Call(ctx context.Context, op string, body []byte) ([]byte, error) {
	if lop, ok := s.local.Op(op); ok {
		in := lop.NewInput()
		if err := json.Unmarshal(body, in); err != nil {
			return nil, protocol.Errorf(http.StatusBadRequest, "SerializationException", "The request body isn't valid for %s: %v", op, err)
		}
		out, err := lop.Call(ctx, in)
		if err != nil {
			return nil, err
		}
		return json.Marshal(out)
	}
	data, status, err := s.serveForwarded(ctx, TargetPrefix, op, TargetPrefix+"."+op, body)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		code, msg := localError(data)
		return nil, protocol.Errorf(status, code, "%s", msg)
	}
	return data, nil
}
