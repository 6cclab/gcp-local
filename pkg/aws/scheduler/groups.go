package scheduler

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

type groupRecord struct {
	Created, Modified time.Time
	Token             string
	Tags              map[string]string
}

type groupQuerier interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func loadGroup(ctx context.Context, q groupQuerier, region, name string) (groupRecord, error) {
	var r groupRecord
	var data []byte
	err := q.QueryRowContext(ctx, `SELECT data FROM schedule_groups WHERE region=? AND name=?`, region, name).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return r, missing("Schedule group", name)
	}
	if err != nil {
		return r, err
	}
	return r, json.Unmarshal(data, &r)
}

func saveGroup(ctx context.Context, tx *sql.Tx, region, name string, r groupRecord) error {
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO schedule_groups(region,name,data) VALUES (?,?,?)
		ON CONFLICT(region,name) DO UPDATE SET data=excluded.data`, region, name, data)
	return err
}

func addTags(r *groupRecord, tags []tag) error {
	if r.Tags == nil {
		r.Tags = map[string]string{}
	}
	for _, t := range tags {
		if len(t.Key) == 0 || len(t.Key) > 128 || len(t.Value) > 256 || strings.HasPrefix(strings.ToLower(t.Key), "aws:") {
			return invalid("Invalid tag key or value.")
		}
		r.Tags[t.Key] = t.Value
	}
	if len(r.Tags) > 50 {
		return invalid("A schedule group can have at most 50 tags.")
	}
	return nil
}

func (s *Service) createGroup(ctx context.Context, in *groupInput) (*groupOutput, error) {
	if !validName.MatchString(in.Name) {
		return nil, invalid("Invalid schedule group name.")
	}
	if in.Name == defaultGroup {
		return nil, conflict("Schedule group", in.Name)
	}
	c := protocol.CallerFrom(ctx)
	db, err := s.dbs.For(c.Account)
	if err != nil {
		return nil, err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	out := &groupOutput{ScheduleGroupArn: groupARN(c, in.Name)}
	old, err := loadGroup(ctx, tx, c.Region, in.Name)
	if err == nil {
		if in.ClientToken != "" && in.ClientToken == old.Token {
			return out, nil
		}
		return nil, conflict("Schedule group", in.Name)
	}
	if protocol.AsError(err).Status != 404 {
		return nil, err
	}
	now := s.now()
	r := groupRecord{Created: now, Modified: now, Token: in.ClientToken}
	if err := addTags(&r, in.Tags); err != nil {
		return nil, err
	}
	if err := saveGroup(ctx, tx, c.Region, in.Name, r); err != nil {
		return nil, err
	}
	return out, tx.Commit()
}

func (s *Service) ensureDefault(ctx context.Context, db *sql.DB, region string) error {
	now := s.now()
	data, err := json.Marshal(groupRecord{Created: now, Modified: now})
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, `INSERT OR IGNORE INTO schedule_groups(region,name,data) VALUES (?,?,?)`, region, defaultGroup, data)
	return err
}

func groupResult(c protocol.Caller, name string, r groupRecord) groupView {
	return groupView{Arn: groupARN(c, name), Name: name, State: "ACTIVE", CreationDate: protocol.At(r.Created), LastModificationDate: protocol.At(r.Modified)}
}

func (s *Service) getGroup(ctx context.Context, in *groupInput) (*groupView, error) {
	name := in.name()
	c := protocol.CallerFrom(ctx)
	db, err := s.dbs.For(c.Account)
	if err != nil {
		return nil, err
	}
	if name == defaultGroup {
		if err := s.ensureDefault(ctx, db, c.Region); err != nil {
			return nil, err
		}
	}
	r, err := loadGroup(ctx, db, c.Region, name)
	if err != nil {
		return nil, err
	}
	out := groupResult(c, name, r)
	return &out, nil
}

func (s *Service) deleteGroup(ctx context.Context, in *groupInput) (*empty, error) {
	name := in.name()
	if name == defaultGroup {
		return nil, invalid("The default schedule group cannot be deleted.")
	}
	c := protocol.CallerFrom(ctx)
	db, err := s.dbs.For(c.Account)
	if err != nil {
		return nil, err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM schedules WHERE region=? AND group_name=?`, c.Region, name); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM schedule_groups WHERE region=? AND name=?`, c.Region, name); err != nil {
		return nil, err
	}
	return &empty{}, tx.Commit()
}

func (s *Service) listGroups(ctx context.Context, in *listInput) (*listGroupsOutput, error) {
	max, token, err := listPage(in)
	if err != nil {
		return nil, err
	}
	c := protocol.CallerFrom(ctx)
	db, err := s.dbs.For(c.Account)
	if err != nil {
		return nil, err
	}
	if err := s.ensureDefault(ctx, db, c.Region); err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, `SELECT name,data FROM schedule_groups WHERE region=? AND name>?
		AND substr(name,1,length(?))=? ORDER BY name LIMIT ?`, c.Region, token, in.NamePrefix, in.NamePrefix, max+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := &listGroupsOutput{ScheduleGroups: []groupView{}}
	for rows.Next() {
		if len(out.ScheduleGroups) == max {
			out.NextToken = base64.RawURLEncoding.EncodeToString([]byte(out.ScheduleGroups[max-1].Name))
			break
		}
		var name string
		var data []byte
		var r groupRecord
		if err := rows.Scan(&name, &data); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(data, &r); err != nil {
			return nil, err
		}
		out.ScheduleGroups = append(out.ScheduleGroups, groupResult(c, name, r))
	}
	return out, rows.Err()
}

func (s *Service) groupForTags(ctx context.Context, raw string) (*sql.DB, protocol.Caller, string, error) {
	c := protocol.CallerFrom(ctx)
	a, err := awslocal.ParseARN(raw)
	name, ok := strings.CutPrefix(a.Resource, "schedule-group/")
	if err != nil || !ok || a.Service != "scheduler" || !validName.MatchString(name) {
		return nil, c, "", invalid("Invalid schedule group ARN.")
	}
	if a.Account != c.Account || a.Region != c.Region {
		return nil, c, "", missing("Schedule group", name)
	}
	db, err := s.dbs.For(c.Account)
	if err == nil && name == defaultGroup {
		err = s.ensureDefault(ctx, db, c.Region)
	}
	return db, c, name, err
}

func (s *Service) tagResource(ctx context.Context, in *tagInput) (*empty, error) {
	return s.changeTags(ctx, in, func(r *groupRecord) error { return addTags(r, in.Tags) })
}

func (s *Service) untagResource(ctx context.Context, in *tagInput) (*empty, error) {
	return s.changeTags(ctx, in, func(r *groupRecord) error {
		for _, key := range in.TagKeys {
			delete(r.Tags, key)
		}
		return nil
	})
}

func (s *Service) changeTags(ctx context.Context, in *tagInput, change func(*groupRecord) error) (*empty, error) {
	db, c, name, err := s.groupForTags(ctx, in.ResourceArn)
	if err != nil {
		return nil, err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	r, err := loadGroup(ctx, tx, c.Region, name)
	if err != nil {
		return nil, err
	}
	if err := change(&r); err != nil {
		return nil, err
	}
	r.Modified = s.now()
	if err := saveGroup(ctx, tx, c.Region, name, r); err != nil {
		return nil, err
	}
	return &empty{}, tx.Commit()
}

func (s *Service) listTags(ctx context.Context, in *tagInput) (*tagOutput, error) {
	db, c, name, err := s.groupForTags(ctx, in.ResourceArn)
	if err != nil {
		return nil, err
	}
	r, err := loadGroup(ctx, db, c.Region, name)
	if err != nil {
		return nil, err
	}
	out := &tagOutput{Tags: []tag{}}
	for _, key := range slices.Sorted(maps.Keys(r.Tags)) {
		out.Tags = append(out.Tags, tag{Key: key, Value: r.Tags[key]})
	}
	return out, nil
}

// The console uses GroupName as its parent route parameter for schedules.
func (in *groupInput) name() string {
	if in.Name != "" {
		return in.Name
	}
	return in.GroupName
}

func (s *Service) ResourcePolicy(ctx context.Context, raw string) (awslocal.ResourcePolicy, error) {
	arn, err := awslocal.ParseARN(raw)
	if err != nil {
		return awslocal.ResourcePolicy{}, err
	}
	output := awslocal.ResourcePolicy{Account: arn.Account}
	group, ok := strings.CutPrefix(arn.Resource, "schedule-group/")
	if !ok {
		path, _ := strings.CutPrefix(arn.Resource, "schedule/")
		group, _, _ = strings.Cut(path, "/")
	}
	db, err := s.dbs.For(arn.Account)
	if err != nil {
		return output, err
	}
	r, err := loadGroup(ctx, db, arn.Region, group)
	if err != nil {
		return output, err
	}
	output.Tags = r.Tags
	return output, nil
}
