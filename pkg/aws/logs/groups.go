package logs

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

// retentionDays are the values PutRetentionPolicy accepts.
var retentionDays = []int32{1, 3, 5, 7, 14, 30, 60, 90, 120, 150, 180, 365, 400, 545, 731, 1096, 1827, 2192, 2557, 2922, 3288, 3653}

type empty struct{}

type createLogGroupIn struct {
	LogGroupName              string            `json:"logGroupName"`
	KmsKeyID                  string            `json:"kmsKeyId"`
	Tags                      map[string]string `json:"tags"`
	LogGroupClass             string            `json:"logGroupClass"`
	DeletionProtectionEnabled bool              `json:"deletionProtectionEnabled"`
}

type logGroup struct {
	LogGroupName              string `json:"logGroupName"`
	CreationTime              int64  `json:"creationTime"`
	RetentionInDays           *int32 `json:"retentionInDays,omitempty"`
	MetricFilterCount         int32  `json:"metricFilterCount"`
	Arn                       string `json:"arn"`
	StoredBytes               int64  `json:"storedBytes"`
	KmsKeyID                  string `json:"kmsKeyId,omitempty"`
	LogGroupClass             string `json:"logGroupClass"`
	LogGroupArn               string `json:"logGroupArn"`
	DeletionProtectionEnabled bool   `json:"deletionProtectionEnabled"`
}

type describeLogGroupsIn struct {
	LogGroupNamePrefix  *string  `json:"logGroupNamePrefix"`
	LogGroupNamePattern *string  `json:"logGroupNamePattern"`
	LogGroupIdentifiers []string `json:"logGroupIdentifiers"`
	LogGroupClass       string   `json:"logGroupClass"`
	NextToken           *string  `json:"nextToken"`
	Limit               *int32   `json:"limit"`
}

type describeLogGroupsOut struct {
	LogGroups []logGroup `json:"logGroups"`
	NextToken *string    `json:"nextToken,omitempty"`
}

type groupNameIn struct {
	LogGroupName string `json:"logGroupName"`
}

type putRetentionIn struct {
	LogGroupName    string `json:"logGroupName"`
	RetentionInDays int32  `json:"retentionInDays"`
}

type deletionProtectionIn struct {
	LogGroupIdentifier        string `json:"logGroupIdentifier"`
	DeletionProtectionEnabled bool   `json:"deletionProtectionEnabled"`
}

type tagResourceIn struct {
	ResourceArn string            `json:"resourceArn"`
	Tags        map[string]string `json:"tags"`
}

type untagResourceIn struct {
	ResourceArn string   `json:"resourceArn"`
	TagKeys     []string `json:"tagKeys"`
}

type resourceArnIn struct {
	ResourceArn string `json:"resourceArn"`
}

type tagsOut struct {
	Tags map[string]string `json:"tags"`
}

type tagLogGroupIn struct {
	LogGroupName string            `json:"logGroupName"`
	Tags         map[string]string `json:"tags"`
}

type untagLogGroupIn struct {
	LogGroupName string   `json:"logGroupName"`
	Tags         []string `json:"tags"`
}

func (s *Service) registerGroups() {
	t := s.table
	protocol.Register(t, "CreateLogGroup", s.createLogGroup)
	protocol.Register(t, "DeleteLogGroup", s.deleteLogGroup)
	protocol.Register(t, "DescribeLogGroups", s.describeLogGroups)
	protocol.Register(t, "PutRetentionPolicy", s.putRetention)
	protocol.Register(t, "DeleteRetentionPolicy", s.deleteRetention)
	protocol.Register(t, "PutLogGroupDeletionProtection", s.putDeletionProtection)
	protocol.Register(t, "TagResource", s.tagResource)
	protocol.Register(t, "UntagResource", s.untagResource)
	protocol.Register(t, "ListTagsForResource", s.listTagsForResource)
	protocol.Register(t, "TagLogGroup", s.tagLogGroup)
	protocol.Register(t, "UntagLogGroup", s.untagLogGroup)
	protocol.Register(t, "ListTagsLogGroup", s.listTagsLogGroup)
}

func (s *Service) createLogGroup(ctx context.Context, in *createLogGroupIn) (*empty, error) {
	if err := checkGroupName(in.LogGroupName); err != nil {
		return nil, err
	}
	class := in.LogGroupClass
	if class == "" {
		class = "STANDARD"
	}
	c := protocol.CallerFrom(ctx)
	db, err := s.db(c.Account)
	if err != nil {
		return nil, err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var existing groupRec
	if ok, err := getRec(ctx, tx, kindGroup, c.Region, "", in.LogGroupName, &existing); err != nil {
		return nil, err
	} else if ok {
		return nil, exists("log group")
	}
	rec := groupRec{Created: s.nowMillis(), KmsKeyID: in.KmsKeyID, Class: class, Protection: in.DeletionProtectionEnabled, Tags: in.Tags}
	if err := putRec(ctx, tx, kindGroup, c.Region, "", in.LogGroupName, rec); err != nil {
		return nil, err
	}
	return nil, tx.Commit()
}

func (s *Service) deleteLogGroup(ctx context.Context, in *groupNameIn) (*empty, error) {
	c := protocol.CallerFrom(ctx)
	db, err := s.db(c.Account)
	if err != nil {
		return nil, err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	g, err := s.requireGroup(ctx, tx, c.Region, in.LogGroupName)
	if err != nil {
		return nil, err
	}
	if g.Protection {
		return nil, invalid("The log group %s has deletion protection enabled. Turn it off before deleting the group.", in.LogGroupName)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM logs_records WHERE region = ? AND parent = ? AND kind IN (?, ?, ?)`,
		c.Region, in.LogGroupName, kindStream, kindMetric, kindSub); err != nil {
		return nil, err
	}
	if _, err := delRec(ctx, tx, kindGroup, c.Region, "", in.LogGroupName); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM logs_events WHERE region = ? AND grp = ?`, c.Region, in.LogGroupName); err != nil {
		return nil, err
	}
	return nil, tx.Commit()
}

func (s *Service) describeLogGroups(ctx context.Context, in *describeLogGroupsIn) (*describeLogGroupsOut, error) {
	if in.LogGroupNamePrefix != nil && in.LogGroupNamePattern != nil {
		return nil, invalid("LogGroup name prefix and LogGroup name pattern are mutually exclusive parameters.")
	}
	start, n, err := page(in.NextToken, in.Limit, 50, 50)
	if err != nil {
		return nil, err
	}
	c := protocol.CallerFrom(ctx)
	db, err := s.db(c.Account)
	if err != nil {
		return nil, err
	}
	groups, err := listRecs[groupRec](ctx, db, kindGroup, c.Region, "")
	if err != nil {
		return nil, err
	}
	counts := map[string]int32{}
	rows, err := db.QueryContext(ctx, `SELECT parent, COUNT(*) FROM logs_records WHERE kind = ? AND region = ? GROUP BY parent`, kindMetric, c.Region)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var g string
		var count int32
		if err := rows.Scan(&g, &count); err != nil {
			return nil, err
		}
		counts[g] = count
	}

	var out []logGroup
	for _, g := range groups {
		if in.LogGroupNamePrefix != nil && !strings.HasPrefix(g.Name, *in.LogGroupNamePrefix) {
			continue
		}
		if in.LogGroupNamePattern != nil && !strings.Contains(strings.ToLower(g.Name), strings.ToLower(*in.LogGroupNamePattern)) {
			continue
		}
		if len(in.LogGroupIdentifiers) > 0 && !slices.ContainsFunc(in.LogGroupIdentifiers, func(id string) bool {
			name, err := groupFrom(&id, nil)
			return err == nil && name == g.Name
		}) {
			continue
		}
		if in.LogGroupClass != "" && in.LogGroupClass != g.V.Class {
			continue
		}
		out = append(out, s.describeGroup(c, g.Name, g.V, counts[g.Name]))
	}
	pageOut, next := slice(out, start, n)
	return &describeLogGroupsOut{LogGroups: pageOut, NextToken: next}, nil
}

func (s *Service) describeGroup(c protocol.Caller, name string, g groupRec, filters int32) logGroup {
	arn := groupARN(c.Region, c.Account, name)
	return logGroup{
		LogGroupName: name, CreationTime: g.Created, RetentionInDays: g.Retention, MetricFilterCount: filters,
		Arn: arn + ":*", LogGroupArn: arn, KmsKeyID: g.KmsKeyID, LogGroupClass: g.Class, DeletionProtectionEnabled: g.Protection,
	}
}

func (s *Service) updateGroup(ctx context.Context, account, region, name string, f func(g *groupRec) error) error {
	db, err := s.db(account)
	if err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	g, err := s.requireGroup(ctx, tx, region, name)
	if err != nil {
		return err
	}
	if err := f(&g); err != nil {
		return err
	}
	if err := putRec(ctx, tx, kindGroup, region, "", name, g); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Service) putRetention(ctx context.Context, in *putRetentionIn) (*empty, error) {
	if !slices.Contains(retentionDays, in.RetentionInDays) {
		return nil, invalid("Invalid retention value %d. Use one of %v.", in.RetentionInDays, retentionDays)
	}
	c := protocol.CallerFrom(ctx)
	days := in.RetentionInDays
	return nil, s.updateGroup(ctx, c.Account, c.Region, in.LogGroupName, func(g *groupRec) error {
		g.Retention = &days
		return nil
	})
}

func (s *Service) deleteRetention(ctx context.Context, in *groupNameIn) (*empty, error) {
	c := protocol.CallerFrom(ctx)
	return nil, s.updateGroup(ctx, c.Account, c.Region, in.LogGroupName, func(g *groupRec) error {
		g.Retention = nil
		return nil
	})
}

func (s *Service) putDeletionProtection(ctx context.Context, in *deletionProtectionIn) (*empty, error) {
	name, err := groupFrom(nil, &in.LogGroupIdentifier)
	if err != nil {
		return nil, err
	}
	c := protocol.CallerFrom(ctx)
	return nil, s.updateGroup(ctx, c.Account, c.Region, name, func(g *groupRec) error {
		g.Protection = in.DeletionProtectionEnabled
		return nil
	})
}

// --- tags ---

func (s *Service) tagResource(ctx context.Context, in *tagResourceIn) (*empty, error) {
	name, err := groupNameFromARN(in.ResourceArn)
	if err != nil {
		return nil, notFound("resource")
	}
	c := protocol.CallerFrom(ctx)
	return nil, s.updateGroup(ctx, c.Account, c.Region, name, func(g *groupRec) error {
		if g.Tags == nil {
			g.Tags = map[string]string{}
		}
		for k, v := range in.Tags {
			g.Tags[k] = v
		}
		return nil
	})
}

func (s *Service) untagResource(ctx context.Context, in *untagResourceIn) (*empty, error) {
	name, err := groupNameFromARN(in.ResourceArn)
	if err != nil {
		return nil, notFound("resource")
	}
	c := protocol.CallerFrom(ctx)
	return nil, s.updateGroup(ctx, c.Account, c.Region, name, func(g *groupRec) error {
		for _, k := range in.TagKeys {
			delete(g.Tags, k)
		}
		return nil
	})
}

func (s *Service) groupTags(ctx context.Context, name string) (*tagsOut, error) {
	c := protocol.CallerFrom(ctx)
	db, err := s.db(c.Account)
	if err != nil {
		return nil, err
	}
	g, err := s.requireGroup(ctx, db, c.Region, name)
	if err != nil {
		return nil, err
	}
	tags := g.Tags
	if tags == nil {
		tags = map[string]string{}
	}
	return &tagsOut{Tags: tags}, nil
}

func (s *Service) listTagsForResource(ctx context.Context, in *resourceArnIn) (*tagsOut, error) {
	name, err := groupNameFromARN(in.ResourceArn)
	if err != nil {
		return nil, notFound("resource")
	}
	return s.groupTags(ctx, name)
}

func (s *Service) tagLogGroup(ctx context.Context, in *tagLogGroupIn) (*empty, error) {
	return s.tagResource(ctx, &tagResourceIn{ResourceArn: groupARN(protocol.CallerFrom(ctx).Region, protocol.CallerFrom(ctx).Account, in.LogGroupName), Tags: in.Tags})
}

func (s *Service) untagLogGroup(ctx context.Context, in *untagLogGroupIn) (*empty, error) {
	return s.untagResource(ctx, &untagResourceIn{ResourceArn: groupARN(protocol.CallerFrom(ctx).Region, protocol.CallerFrom(ctx).Account, in.LogGroupName), TagKeys: in.Tags})
}

func (s *Service) listTagsLogGroup(ctx context.Context, in *groupNameIn) (*tagsOut, error) {
	return s.groupTags(ctx, in.LogGroupName)
}

// --- retention ---

// Tick deletes events older than their group's retention, at most once a
// minute on the service's clock.
func (s *Service) Tick(ctx context.Context) {
	now := s.now()
	s.mu.Lock()
	if now.Truncate(time.Minute).Equal(s.lastSweep.Truncate(time.Minute)) {
		s.mu.Unlock()
		return
	}
	s.lastSweep = now
	s.mu.Unlock()

	accounts, _ := awslocal.ListAccounts(s.state)
	for _, account := range accounts {
		db, err := s.db(account)
		if err != nil {
			continue
		}
		s.sweep(ctx, db, now)
		if s.metricSink != nil {
			_ = s.flushMetricDefaults(ctx, db, account, now)
		}
	}
}

func (s *Service) sweep(ctx context.Context, db *sql.DB, now time.Time) {
	rows, err := db.QueryContext(ctx, `SELECT region, name, data FROM logs_records WHERE kind = ?`, kindGroup)
	if err != nil {
		return
	}
	type target struct {
		region, name string
		cutoff       int64
	}
	var targets []target
	for rows.Next() {
		var region, name, data string
		if rows.Scan(&region, &name, &data) != nil {
			continue
		}
		var g groupRec
		if json.Unmarshal([]byte(data), &g) == nil && g.Retention != nil {
			targets = append(targets, target{region, name, now.Add(-time.Duration(*g.Retention) * 24 * time.Hour).UnixMilli()})
		}
	}
	rows.Close()
	for _, t := range targets {
		db.ExecContext(ctx, `DELETE FROM logs_events WHERE region = ? AND grp = ? AND ts < ?`, t.region, t.name, t.cutoff)
	}
}
