package events

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

type tagResourceIn struct {
	ResourceARN string `json:"ResourceARN"`
	Tags        []tag  `json:"Tags"`
}

type untagResourceIn struct {
	ResourceARN string   `json:"ResourceARN"`
	TagKeys     []string `json:"TagKeys"`
}

type listTagsIn struct {
	ResourceARN string `json:"ResourceARN"`
}

type listTagsOut struct {
	Tags []tag `json:"Tags"`
}

type putPermissionIn struct {
	EventBusName *string `json:"EventBusName"`
	Action       string  `json:"Action"`
	Principal    string  `json:"Principal"`
	StatementID  string  `json:"StatementId"`
	Condition    *struct {
		Type  string `json:"Type"`
		Key   string `json:"Key"`
		Value string `json:"Value"`
	} `json:"Condition"`
	Policy string `json:"Policy"`
}

type removePermissionIn struct {
	EventBusName         *string `json:"EventBusName"`
	StatementID          string  `json:"StatementId"`
	RemoveAllPermissions bool    `json:"RemoveAllPermissions"`
}

type archiveRec struct {
	Description string `json:"description,omitempty"`
	SourceArn   string `json:"sourceArn"`
	Pattern     string `json:"pattern,omitempty"`
	Retention   int32  `json:"retention,omitempty"`
	State       string `json:"state"`
	Created     int64  `json:"created"`
}

type createArchiveIn struct {
	ArchiveName    string `json:"ArchiveName"`
	EventSourceArn string `json:"EventSourceArn"`
	Description    string `json:"Description"`
	EventPattern   string `json:"EventPattern"`
	RetentionDays  int32  `json:"RetentionDays"`
}

type createArchiveOut struct {
	ArchiveArn   string         `json:"ArchiveArn"`
	State        string         `json:"State"`
	CreationTime *protocol.Time `json:"CreationTime,omitempty"`
}

type archiveNameIn struct {
	ArchiveName string `json:"ArchiveName"`
}

type archiveOut struct {
	ArchiveArn     string         `json:"ArchiveArn,omitempty"`
	ArchiveName    string         `json:"ArchiveName"`
	EventSourceArn string         `json:"EventSourceArn"`
	Description    string         `json:"Description,omitempty"`
	EventPattern   string         `json:"EventPattern,omitempty"`
	State          string         `json:"State"`
	RetentionDays  int32          `json:"RetentionDays"`
	SizeBytes      int64          `json:"SizeBytes"`
	EventCount     int64          `json:"EventCount"`
	CreationTime   *protocol.Time `json:"CreationTime,omitempty"`
}

type listArchivesIn struct {
	NamePrefix     *string `json:"NamePrefix"`
	EventSourceArn *string `json:"EventSourceArn"`
	State          *string `json:"State"`
	NextToken      *string `json:"NextToken"`
	Limit          *int32  `json:"Limit"`
}

type listArchivesOut struct {
	Archives  []archiveOut `json:"Archives"`
	NextToken *string      `json:"NextToken,omitempty"`
}

func (s *Service) registerMisc() {
	t := s.table
	protocol.Register(t, "TagResource", s.tagResource)
	protocol.Register(t, "UntagResource", s.untagResource)
	protocol.Register(t, "ListTagsForResource", s.listTagsForResource)
	protocol.Register(t, "PutPermission", s.putPermission)
	protocol.Register(t, "RemovePermission", s.removePermission)
	protocol.Register(t, "CreateArchive", s.createArchive)
	protocol.Register(t, "DescribeArchive", s.describeArchive)
	protocol.Register(t, "ListArchives", s.listArchives)
	protocol.Register(t, "DeleteArchive", s.deleteArchive)
}

// --- tags ---

// taggable finds the record an events ARN names: an event bus or a rule.
type taggable struct {
	kind, parent, name string
}

func parseTaggable(arn string) (taggable, error) {
	a, err := awslocal.ParseARN(arn)
	if err != nil || a.Service != "events" {
		return taggable{}, notFound("The ARN %q doesn't name an EventBridge resource.", arn)
	}
	if name, ok := strings.CutPrefix(a.Resource, "event-bus/"); ok {
		return taggable{kindBus, "", name}, nil
	}
	if rest, ok := strings.CutPrefix(a.Resource, "rule/"); ok {
		if i := strings.LastIndex(rest, "/"); i >= 0 {
			return taggable{kindRule, rest[:i], rest[i+1:]}, nil
		}
		return taggable{kindRule, DefaultBus, rest}, nil
	}
	return taggable{}, notFound("The ARN %q doesn't name an event bus or a rule.", arn)
}

// editTags reads the record behind an ARN, lets f change its tags and saves it.
func (s *Service) editTags(ctx context.Context, arn string, f func(tags map[string]string) map[string]string) error {
	r, err := parseTaggable(arn)
	if err != nil {
		return err
	}
	c := protocol.CallerFrom(ctx)
	db, err := s.db(c.Account)
	if err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	switch r.kind {
	case kindBus:
		b, err := requireBus(ctx, tx, c.Region, r.name)
		if err != nil {
			return err
		}
		b.Tags = f(b.Tags)
		if err := putRec(ctx, tx, kindBus, c.Region, "", r.name, b); err != nil {
			return err
		}
	default:
		var rule ruleRec
		if ok, err := getRec(ctx, tx, kindRule, c.Region, r.parent, r.name, &rule); err != nil {
			return err
		} else if !ok {
			return ruleNotFound(r.name, r.parent)
		}
		rule.Tags = f(rule.Tags)
		if err := putRec(ctx, tx, kindRule, c.Region, r.parent, r.name, rule); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Service) tagResource(ctx context.Context, in *tagResourceIn) (*empty, error) {
	return nil, s.editTags(ctx, in.ResourceARN, func(m map[string]string) map[string]string {
		if m == nil {
			m = map[string]string{}
		}
		for _, t := range in.Tags {
			m[t.Key] = t.Value
		}
		return m
	})
}

func (s *Service) untagResource(ctx context.Context, in *untagResourceIn) (*empty, error) {
	return nil, s.editTags(ctx, in.ResourceARN, func(m map[string]string) map[string]string {
		for _, k := range in.TagKeys {
			delete(m, k)
		}
		return m
	})
}

func (s *Service) listTagsForResource(ctx context.Context, in *listTagsIn) (*listTagsOut, error) {
	var tags map[string]string
	err := s.editTags(ctx, in.ResourceARN, func(m map[string]string) map[string]string {
		tags = m
		return m
	})
	if err != nil {
		return nil, err
	}
	return &listTagsOut{Tags: tagList(tags)}, nil
}

// --- bus policy ---

type policyDoc struct {
	Version   string            `json:"Version"`
	ID        string            `json:"Id,omitempty"`
	Statement []json.RawMessage `json:"Statement"`
}

func (s *Service) putPermission(ctx context.Context, in *putPermissionIn) (*empty, error) {
	bus := busName(in.EventBusName)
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
	b, err := requireBus(ctx, tx, c.Region, bus)
	if err != nil {
		return nil, err
	}
	if in.Policy != "" {
		if !json.Valid([]byte(in.Policy)) {
			return nil, validation("Parameter Policy is not valid. Reason: it must be a JSON document.")
		}
		b.Policy = in.Policy
	} else {
		if in.StatementID == "" || in.Principal == "" {
			return nil, validation("StatementId and Principal are required when no Policy is given.")
		}
		var doc policyDoc
		if b.Policy != "" {
			json.Unmarshal([]byte(b.Policy), &doc)
		}
		doc.Version = "2012-10-17"
		for _, raw := range doc.Statement {
			var st struct{ Sid string }
			if json.Unmarshal(raw, &st) == nil && st.Sid == in.StatementID {
				return nil, alreadyExists("Statement already exists with StatementId %s.", in.StatementID)
			}
		}
		var principal any = in.Principal
		if in.Principal != "*" {
			principal = map[string]string{"AWS": accountPrincipal(in.Principal)}
		}
		st := map[string]any{
			"Sid": in.StatementID, "Effect": "Allow", "Principal": principal,
			"Action": in.Action, "Resource": busARN(c.Region, c.Account, bus),
		}
		if cond := in.Condition; cond != nil {
			st["Condition"] = map[string]any{cond.Type: map[string]string{cond.Key: cond.Value}}
		}
		raw, _ := json.Marshal(st)
		doc.Statement = append(doc.Statement, raw)
		out, _ := json.Marshal(doc)
		b.Policy = string(out)
	}
	b.Modified = ms(s.now())
	if err := putRec(ctx, tx, kindBus, c.Region, "", bus, b); err != nil {
		return nil, err
	}
	return nil, tx.Commit()
}

func accountPrincipal(p string) string {
	if awslocal.ValidAccount(p) {
		return "arn:aws:iam::" + p + ":root"
	}
	return p
}

func (s *Service) removePermission(ctx context.Context, in *removePermissionIn) (*empty, error) {
	bus := busName(in.EventBusName)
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
	b, err := requireBus(ctx, tx, c.Region, bus)
	if err != nil {
		return nil, err
	}
	if in.RemoveAllPermissions {
		b.Policy = ""
	} else {
		var doc policyDoc
		if b.Policy != "" {
			json.Unmarshal([]byte(b.Policy), &doc)
		}
		kept := doc.Statement[:0:0]
		found := false
		for _, raw := range doc.Statement {
			var st struct{ Sid string }
			if json.Unmarshal(raw, &st) == nil && st.Sid == in.StatementID {
				found = true
				continue
			}
			kept = append(kept, raw)
		}
		if !found {
			return nil, notFound("Statement with the provided id does not exist.")
		}
		doc.Statement = kept
		if len(kept) == 0 {
			b.Policy = ""
		} else {
			out, _ := json.Marshal(doc)
			b.Policy = string(out)
		}
	}
	b.Modified = ms(s.now())
	if err := putRec(ctx, tx, kindBus, c.Region, "", bus, b); err != nil {
		return nil, err
	}
	return nil, tx.Commit()
}

// --- archives (stored; aws-local doesn't archive or replay events) ---

func archiveARN(region, account, name string) string {
	return awslocal.MakeARN("events", region, account, "archive/"+name)
}

func (s *Service) createArchive(ctx context.Context, in *createArchiveIn) (*createArchiveOut, error) {
	if !ruleNamePattern.MatchString(in.ArchiveName) {
		return nil, validation("1 validation error detected: Value '%s' at 'archiveName' failed to satisfy constraint: Member must satisfy regular expression pattern: [\\.\\-_A-Za-z0-9]+", in.ArchiveName)
	}
	if in.EventPattern != "" {
		if _, err := ParsePattern(in.EventPattern); err != nil {
			return nil, protocol.Errorf(400, "InvalidEventPatternException", "%v", err)
		}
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
	if bus := busName(&in.EventSourceArn); in.EventSourceArn == "" {
		return nil, validation("EventSourceArn is required.")
	} else if _, err := requireBus(ctx, tx, c.Region, bus); err != nil {
		return nil, err
	}
	var old archiveRec
	if ok, err := getRec(ctx, tx, kindArchive, c.Region, "", in.ArchiveName, &old); err != nil {
		return nil, err
	} else if ok {
		return nil, alreadyExists("Archive %s already exists.", in.ArchiveName)
	}
	now := ms(s.now())
	rec := archiveRec{Description: in.Description, SourceArn: in.EventSourceArn, Pattern: in.EventPattern, Retention: in.RetentionDays, State: "ENABLED", Created: now}
	if err := putRec(ctx, tx, kindArchive, c.Region, "", in.ArchiveName, rec); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &createArchiveOut{ArchiveArn: archiveARN(c.Region, c.Account, in.ArchiveName), State: "ENABLED", CreationTime: tm(now)}, nil
}

func toArchive(c protocol.Caller, name string, r archiveRec, withARN bool) archiveOut {
	out := archiveOut{
		ArchiveName: name, EventSourceArn: r.SourceArn, Description: r.Description, EventPattern: r.Pattern,
		State: r.State, RetentionDays: r.Retention, CreationTime: tm(r.Created),
	}
	if withARN {
		out.ArchiveArn = archiveARN(c.Region, c.Account, name)
	}
	return out
}

func (s *Service) describeArchive(ctx context.Context, in *archiveNameIn) (*archiveOut, error) {
	c := protocol.CallerFrom(ctx)
	db, err := s.db(c.Account)
	if err != nil {
		return nil, err
	}
	var r archiveRec
	if ok, err := getRec(ctx, db, kindArchive, c.Region, "", in.ArchiveName, &r); err != nil {
		return nil, err
	} else if !ok {
		return nil, notFound("Archive %s does not exist.", in.ArchiveName)
	}
	out := toArchive(c, in.ArchiveName, r, true)
	return &out, nil
}

func (s *Service) listArchives(ctx context.Context, in *listArchivesIn) (*listArchivesOut, error) {
	start, n, err := page(in.NextToken, in.Limit, 100, 100)
	if err != nil {
		return nil, err
	}
	c := protocol.CallerFrom(ctx)
	db, err := s.db(c.Account)
	if err != nil {
		return nil, err
	}
	recs, err := listRecs[archiveRec](ctx, db, kindArchive, c.Region, "")
	if err != nil {
		return nil, err
	}
	all := []archiveOut{}
	for _, r := range recs {
		switch {
		case in.NamePrefix != nil && !strings.HasPrefix(r.Name, *in.NamePrefix):
		case in.EventSourceArn != nil && r.V.SourceArn != *in.EventSourceArn:
		case in.State != nil && r.V.State != *in.State:
		default:
			all = append(all, toArchive(c, r.Name, r.V, false))
		}
	}
	pageOut, next := slice(all, start, n)
	return &listArchivesOut{Archives: pageOut, NextToken: next}, nil
}

func (s *Service) deleteArchive(ctx context.Context, in *archiveNameIn) (*empty, error) {
	c := protocol.CallerFrom(ctx)
	db, err := s.db(c.Account)
	if err != nil {
		return nil, err
	}
	ok, err := delRec(ctx, db, kindArchive, c.Region, "", in.ArchiveName)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, notFound("Archive %s does not exist.", in.ArchiveName)
	}
	return nil, nil
}
