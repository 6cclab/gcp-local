package events

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"sort"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

// maxTargetsPerRule is EventBridge's limit.
const maxTargetsPerRule = 5

type ruleRec struct {
	Description string            `json:"description,omitempty"`
	Pattern     string            `json:"pattern,omitempty"`
	Schedule    string            `json:"schedule,omitempty"`
	State       string            `json:"state"`
	RoleArn     string            `json:"roleArn,omitempty"`
	ManagedBy   string            `json:"managedBy,omitempty"`
	Created     int64             `json:"created"`
	Tags        map[string]string `json:"tags,omitempty"`
	// Anchor is when a rate schedule counts from: the rule's creation, or
	// the last time it was enabled. Next is the next fire time in ms, 0
	// until the scheduler has worked it out.
	Anchor int64 `json:"anchor,omitempty"`
	Next   int64 `json:"next,omitempty"`
}

type putRuleIn struct {
	Name               string  `json:"Name"`
	ScheduleExpression string  `json:"ScheduleExpression"`
	EventPattern       string  `json:"EventPattern"`
	State              string  `json:"State"`
	Description        string  `json:"Description"`
	RoleArn            string  `json:"RoleArn"`
	Tags               []tag   `json:"Tags"`
	EventBusName       *string `json:"EventBusName"`
}

type putRuleOut struct {
	RuleArn string `json:"RuleArn"`
}

type ruleRefIn struct {
	Name         string  `json:"Name"`
	EventBusName *string `json:"EventBusName"`
	Force        bool    `json:"Force"`
}

type ruleOut struct {
	Name               string `json:"Name"`
	Arn                string `json:"Arn"`
	EventPattern       string `json:"EventPattern,omitempty"`
	ScheduleExpression string `json:"ScheduleExpression,omitempty"`
	State              string `json:"State"`
	Description        string `json:"Description,omitempty"`
	RoleArn            string `json:"RoleArn,omitempty"`
	ManagedBy          string `json:"ManagedBy,omitempty"`
	EventBusName       string `json:"EventBusName"`
}

type listRulesIn struct {
	NamePrefix   *string `json:"NamePrefix"`
	EventBusName *string `json:"EventBusName"`
	NextToken    *string `json:"NextToken"`
	Limit        *int32  `json:"Limit"`
}

type listRulesOut struct {
	Rules     []ruleOut `json:"Rules"`
	NextToken *string   `json:"NextToken,omitempty"`
}

type putTargetsIn struct {
	Rule         string            `json:"Rule"`
	EventBusName *string           `json:"EventBusName"`
	Targets      []json.RawMessage `json:"Targets"`
}

type failedEntry struct {
	TargetID     string `json:"TargetId,omitempty"`
	ErrorCode    string `json:"ErrorCode"`
	ErrorMessage string `json:"ErrorMessage"`
}

type putTargetsOut struct {
	FailedEntryCount int32         `json:"FailedEntryCount"`
	FailedEntries    []failedEntry `json:"FailedEntries"`
}

type removeTargetsIn struct {
	Rule         string   `json:"Rule"`
	EventBusName *string  `json:"EventBusName"`
	Ids          []string `json:"Ids"`
	Force        bool     `json:"Force"`
}

type listTargetsIn struct {
	Rule         string  `json:"Rule"`
	EventBusName *string `json:"EventBusName"`
	NextToken    *string `json:"NextToken"`
	Limit        *int32  `json:"Limit"`
}

type listTargetsOut struct {
	Targets   []json.RawMessage `json:"Targets"`
	NextToken *string           `json:"NextToken,omitempty"`
}

type listRuleNamesIn struct {
	TargetArn    string  `json:"TargetArn"`
	EventBusName *string `json:"EventBusName"`
	NextToken    *string `json:"NextToken"`
	Limit        *int32  `json:"Limit"`
}

type listRuleNamesOut struct {
	RuleNames []string `json:"RuleNames"`
	NextToken *string  `json:"NextToken,omitempty"`
}

// targetSpec is the part of a target the service acts on. The rest is kept
// as sent and returned by ListTargetsByRule.
type targetSpec struct {
	ID               string `json:"Id"`
	Arn              string `json:"Arn"`
	RoleArn          string `json:"RoleArn"`
	Input            string `json:"Input"`
	InputPath        string `json:"InputPath"`
	InputTransformer *struct {
		InputPathsMap map[string]string `json:"InputPathsMap"`
		InputTemplate string            `json:"InputTemplate"`
	} `json:"InputTransformer"`
	SqsParameters *struct {
		MessageGroupID string `json:"MessageGroupId"`
	} `json:"SqsParameters"`
	DeadLetterConfig *struct {
		Arn string `json:"Arn"`
	} `json:"DeadLetterConfig"`
}

func (s *Service) registerRules() {
	t := s.table
	protocol.Register(t, "PutRule", s.putRule)
	protocol.Register(t, "DescribeRule", s.describeRule)
	protocol.Register(t, "ListRules", s.listRules)
	protocol.Register(t, "DeleteRule", s.deleteRule)
	protocol.Register(t, "EnableRule", func(ctx context.Context, in *ruleRefIn) (*empty, error) { return s.setState(ctx, in, "ENABLED") })
	protocol.Register(t, "DisableRule", func(ctx context.Context, in *ruleRefIn) (*empty, error) { return s.setState(ctx, in, "DISABLED") })
	protocol.Register(t, "PutTargets", s.putTargets)
	protocol.Register(t, "RemoveTargets", s.removeTargets)
	protocol.Register(t, "ListTargetsByRule", s.listTargetsByRule)
	protocol.Register(t, "ListRuleNamesByTarget", s.listRuleNamesByTarget)
}

func ruleNotFound(rule, bus string) *protocol.Error {
	return notFound("Rule %s does not exist on EventBus %s.", rule, bus)
}

func (s *Service) putRule(ctx context.Context, in *putRuleIn) (*putRuleOut, error) {
	if !ruleNamePattern.MatchString(in.Name) {
		return nil, validation("1 validation error detected: Value '%s' at 'name' failed to satisfy constraint: Member must satisfy regular expression pattern: [\\.\\-_A-Za-z0-9]+", in.Name)
	}
	if in.EventPattern == "" && in.ScheduleExpression == "" {
		return nil, validation("Parameter(s) EventPattern or ScheduleExpression must be specified.")
	}
	state := in.State
	if state == "" {
		state = "ENABLED"
	}
	if !slices.Contains([]string{"ENABLED", "DISABLED", "ENABLED_WITH_ALL_CLOUDTRAIL_MANAGEMENT_EVENTS"}, state) {
		return nil, validation("1 validation error detected: Value '%s' at 'state' failed to satisfy constraint: Member must satisfy enum value set: [ENABLED, DISABLED, ENABLED_WITH_ALL_CLOUDTRAIL_MANAGEMENT_EVENTS]", state)
	}
	if in.EventPattern != "" {
		if _, err := ParsePattern(in.EventPattern); err != nil {
			return nil, protocol.Errorf(http.StatusBadRequest, "InvalidEventPatternException", "%v", err)
		}
	}
	if in.ScheduleExpression != "" {
		if _, err := ParseSchedule(in.ScheduleExpression); err != nil {
			return nil, validation("Parameter ScheduleExpression is not valid. %v", err)
		}
	}
	bus := busName(in.EventBusName)
	if in.ScheduleExpression != "" && bus != DefaultBus {
		return nil, validation("ScheduleExpression is supported only on the default event bus.")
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
	if _, err := requireBus(ctx, tx, c.Region, bus); err != nil {
		return nil, err
	}
	now := ms(s.now())
	rec := ruleRec{
		Description: in.Description, Pattern: in.EventPattern, Schedule: in.ScheduleExpression, State: state, RoleArn: in.RoleArn,
		Created: now, Tags: tagMap(in.Tags), Anchor: now,
	}
	var old ruleRec
	if ok, err := getRec(ctx, tx, kindRule, c.Region, bus, in.Name, &old); err != nil {
		return nil, err
	} else if ok {
		// Tags aren't changed by updating a rule, and a schedule that
		// hasn't changed keeps its rhythm.
		rec.Created, rec.Tags, rec.ManagedBy = old.Created, old.Tags, old.ManagedBy
		if old.Schedule == rec.Schedule && old.State == rec.State {
			rec.Anchor, rec.Next = old.Anchor, old.Next
		}
	}
	if rec.Schedule == "" || rec.State == "DISABLED" {
		rec.Next = 0
	}
	if err := putRec(ctx, tx, kindRule, c.Region, bus, in.Name, rec); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &putRuleOut{RuleArn: ruleARN(c.Region, c.Account, bus, in.Name)}, nil
}

func toRule(c protocol.Caller, bus, name string, r ruleRec) ruleOut {
	return ruleOut{
		Name: name, Arn: ruleARN(c.Region, c.Account, bus, name), EventPattern: r.Pattern, ScheduleExpression: r.Schedule,
		State: r.State, Description: r.Description, RoleArn: r.RoleArn, ManagedBy: r.ManagedBy, EventBusName: bus,
	}
}

func (s *Service) describeRule(ctx context.Context, in *ruleRefIn) (*ruleOut, error) {
	bus := busName(in.EventBusName)
	c := protocol.CallerFrom(ctx)
	db, err := s.db(c.Account)
	if err != nil {
		return nil, err
	}
	if _, err := requireBus(ctx, db, c.Region, bus); err != nil {
		return nil, err
	}
	var r ruleRec
	if ok, err := getRec(ctx, db, kindRule, c.Region, bus, in.Name, &r); err != nil {
		return nil, err
	} else if !ok {
		return nil, ruleNotFound(in.Name, bus)
	}
	out := toRule(c, bus, in.Name, r)
	return &out, nil
}

func (s *Service) listRules(ctx context.Context, in *listRulesIn) (*listRulesOut, error) {
	start, n, err := page(in.NextToken, in.Limit, 100, 100)
	if err != nil {
		return nil, err
	}
	bus := busName(in.EventBusName)
	c := protocol.CallerFrom(ctx)
	db, err := s.db(c.Account)
	if err != nil {
		return nil, err
	}
	if _, err := requireBus(ctx, db, c.Region, bus); err != nil {
		return nil, err
	}
	recs, err := listRecs[ruleRec](ctx, db, kindRule, c.Region, bus)
	if err != nil {
		return nil, err
	}
	all := []ruleOut{}
	for _, r := range recs {
		if in.NamePrefix == nil || strings.HasPrefix(r.Name, *in.NamePrefix) {
			all = append(all, toRule(c, bus, r.Name, r.V))
		}
	}
	pageOut, next := slice(all, start, n)
	return &listRulesOut{Rules: pageOut, NextToken: next}, nil
}

func (s *Service) deleteRule(ctx context.Context, in *ruleRefIn) (*empty, error) {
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
	if _, err := requireBus(ctx, tx, c.Region, bus); err != nil {
		return nil, err
	}
	var r ruleRec
	if ok, err := getRec(ctx, tx, kindRule, c.Region, bus, in.Name, &r); err != nil {
		return nil, err
	} else if !ok {
		return nil, ruleNotFound(in.Name, bus)
	}
	targets, err := listRecs[json.RawMessage](ctx, tx, kindTarget, c.Region, ruleParent(bus, in.Name))
	if err != nil {
		return nil, err
	}
	if len(targets) > 0 && !in.Force {
		return nil, validation("Rule can't be deleted since it has targets.")
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM events_records WHERE kind = ? AND region = ? AND parent = ?`, kindTarget, c.Region, ruleParent(bus, in.Name)); err != nil {
		return nil, err
	}
	if _, err := delRec(ctx, tx, kindRule, c.Region, bus, in.Name); err != nil {
		return nil, err
	}
	return nil, tx.Commit()
}

func (s *Service) setState(ctx context.Context, in *ruleRefIn, state string) (*empty, error) {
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
	var r ruleRec
	if ok, err := getRec(ctx, tx, kindRule, c.Region, bus, in.Name, &r); err != nil {
		return nil, err
	} else if !ok {
		return nil, ruleNotFound(in.Name, bus)
	}
	if r.State != state {
		r.State = state
		r.Next = 0
		if state == "ENABLED" {
			r.Anchor = ms(s.now())
		}
	}
	if err := putRec(ctx, tx, kindRule, c.Region, bus, in.Name, r); err != nil {
		return nil, err
	}
	return nil, tx.Commit()
}

// --- targets ---

func (s *Service) putTargets(ctx context.Context, in *putTargetsIn) (*putTargetsOut, error) {
	bus := busName(in.EventBusName)
	if len(in.Targets) == 0 {
		return nil, validation("1 validation error detected: Value at 'targets' failed to satisfy constraint: Member must have length greater than or equal to 1")
	}
	specs := make([]targetSpec, len(in.Targets))
	for i, raw := range in.Targets {
		if err := json.Unmarshal(raw, &specs[i]); err != nil {
			return nil, validation("A target isn't valid: %v", err)
		}
		if err := checkTarget(specs[i]); err != nil {
			return nil, err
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
	if _, err := requireBus(ctx, tx, c.Region, bus); err != nil {
		return nil, err
	}
	var r ruleRec
	if ok, err := getRec(ctx, tx, kindRule, c.Region, bus, in.Rule, &r); err != nil {
		return nil, err
	} else if !ok {
		return nil, ruleNotFound(in.Rule, bus)
	}
	parent := ruleParent(bus, in.Rule)
	existing, err := listRecs[json.RawMessage](ctx, tx, kindTarget, c.Region, parent)
	if err != nil {
		return nil, err
	}
	ids := map[string]bool{}
	for _, e := range existing {
		ids[e.Name] = true
	}
	for _, sp := range specs {
		ids[sp.ID] = true
	}
	if len(ids) > maxTargetsPerRule {
		return nil, protocol.Errorf(http.StatusBadRequest, "LimitExceededException", "The requested resource exceeds the maximum number allowed.")
	}
	for i, raw := range in.Targets {
		var compact bytes.Buffer
		if err := json.Compact(&compact, raw); err != nil {
			return nil, validation("A target isn't valid: %v", err)
		}
		if err := putRec(ctx, tx, kindTarget, c.Region, parent, specs[i].ID, json.RawMessage(compact.Bytes())); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &putTargetsOut{FailedEntries: []failedEntry{}}, nil
}

func checkTarget(t targetSpec) error {
	if t.ID == "" || len(t.ID) > 64 {
		return validation("1 validation error detected: Value '%s' at 'targets.Id' failed to satisfy constraint: Member must have length less than or equal to 64 and greater than or equal to 1", t.ID)
	}
	if t.Arn == "" {
		return validation("Parameter Arn is required for target %s.", t.ID)
	}
	n := 0
	for _, set := range []bool{t.Input != "", t.InputPath != "", t.InputTransformer != nil} {
		if set {
			n++
		}
	}
	if n > 1 {
		return validation("Only one of Input, InputPath, or InputTransformer must be provided for target %s.", t.ID)
	}
	if t.Input != "" && !json.Valid([]byte(t.Input)) {
		return validation("Parameter Input is not valid for target %s. Reason: Input must be valid JSON.", t.ID)
	}
	if t.InputPath != "" && !ValidPath(t.InputPath) {
		return validation("Parameter InputPath is not valid for target %s.", t.ID)
	}
	if it := t.InputTransformer; it != nil {
		if it.InputTemplate == "" {
			return validation("Parameter InputTemplate is required for the InputTransformer of target %s.", t.ID)
		}
		for name, path := range it.InputPathsMap {
			if !ValidPath(path) {
				return validation("Parameter InputPathsMap is not valid for target %s. Reason: %q (for <%s>) isn't a JSON path.", t.ID, path, name)
			}
		}
	}
	return nil
}

func (s *Service) removeTargets(ctx context.Context, in *removeTargetsIn) (*putTargetsOut, error) {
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
	if _, err := requireBus(ctx, tx, c.Region, bus); err != nil {
		return nil, err
	}
	var r ruleRec
	if ok, err := getRec(ctx, tx, kindRule, c.Region, bus, in.Rule, &r); err != nil {
		return nil, err
	} else if !ok {
		return nil, ruleNotFound(in.Rule, bus)
	}
	for _, id := range in.Ids {
		if _, err := delRec(ctx, tx, kindTarget, c.Region, ruleParent(bus, in.Rule), id); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &putTargetsOut{FailedEntries: []failedEntry{}}, nil
}

func (s *Service) listTargetsByRule(ctx context.Context, in *listTargetsIn) (*listTargetsOut, error) {
	start, n, err := page(in.NextToken, in.Limit, 100, 100)
	if err != nil {
		return nil, err
	}
	bus := busName(in.EventBusName)
	c := protocol.CallerFrom(ctx)
	db, err := s.db(c.Account)
	if err != nil {
		return nil, err
	}
	if _, err := requireBus(ctx, db, c.Region, bus); err != nil {
		return nil, err
	}
	var r ruleRec
	if ok, err := getRec(ctx, db, kindRule, c.Region, bus, in.Rule, &r); err != nil {
		return nil, err
	} else if !ok {
		return nil, ruleNotFound(in.Rule, bus)
	}
	recs, err := listRecs[json.RawMessage](ctx, db, kindTarget, c.Region, ruleParent(bus, in.Rule))
	if err != nil {
		return nil, err
	}
	all := make([]json.RawMessage, len(recs))
	for i, r := range recs {
		all[i] = r.V
	}
	pageOut, next := slice(all, start, n)
	return &listTargetsOut{Targets: pageOut, NextToken: next}, nil
}

func (s *Service) listRuleNamesByTarget(ctx context.Context, in *listRuleNamesIn) (*listRuleNamesOut, error) {
	start, n, err := page(in.NextToken, in.Limit, 100, 100)
	if err != nil {
		return nil, err
	}
	bus := busName(in.EventBusName)
	c := protocol.CallerFrom(ctx)
	db, err := s.db(c.Account)
	if err != nil {
		return nil, err
	}
	if _, err := requireBus(ctx, db, c.Region, bus); err != nil {
		return nil, err
	}
	targets, err := listRecs[targetSpec](ctx, db, kindTarget, c.Region, "*")
	if err != nil {
		return nil, err
	}
	names := []string{}
	for _, t := range targets {
		b, rule, _ := strings.Cut(t.Parent, parentSep)
		if b == bus && t.V.Arn == in.TargetArn && !slices.Contains(names, rule) {
			names = append(names, rule)
		}
	}
	sort.Strings(names)
	pageOut, next := slice(names, start, n)
	return &listRuleNamesOut{RuleNames: pageOut, NextToken: next}, nil
}
