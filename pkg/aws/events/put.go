package events

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

// maxForwardDepth stops a bus that forwards to itself, directly or through
// others, from looping.
const maxForwardDepth = 8

type depthKey struct{}

type envelope struct {
	Version    string          `json:"version"`
	ID         string          `json:"id"`
	DetailType string          `json:"detail-type"`
	Source     string          `json:"source"`
	Account    string          `json:"account"`
	Time       string          `json:"time"`
	Region     string          `json:"region"`
	Resources  []string        `json:"resources"`
	Detail     json.RawMessage `json:"detail"`
}

const eventTimeFormat = "2006-01-02T15:04:05Z"

type putEventsEntry struct {
	Time         *protocol.Time `json:"Time"`
	Source       string         `json:"Source"`
	Resources    []string       `json:"Resources"`
	DetailType   string         `json:"DetailType"`
	Detail       string         `json:"Detail"`
	EventBusName *string        `json:"EventBusName"`
	TraceHeader  string         `json:"TraceHeader"`
}

type putEventsIn struct {
	Entries []putEventsEntry `json:"Entries"`
}

type putEventsResult struct {
	EventID      string `json:"EventId,omitempty"`
	ErrorCode    string `json:"ErrorCode,omitempty"`
	ErrorMessage string `json:"ErrorMessage,omitempty"`
}

type putEventsOut struct {
	FailedEntryCount int32             `json:"FailedEntryCount"`
	Entries          []putEventsResult `json:"Entries"`
}

type testEventPatternIn struct {
	EventPattern string `json:"EventPattern"`
	Event        string `json:"Event"`
}

type testEventPatternOut struct {
	Result bool `json:"Result"`
}

func (s *Service) registerPut() {
	protocol.Register(s.table, "PutEvents", s.putEvents)
	protocol.Register(s.table, "TestEventPattern", s.testEventPattern)
}

func (s *Service) testEventPattern(_ context.Context, in *testEventPatternIn) (*testEventPatternOut, error) {
	p, err := ParsePattern(in.EventPattern)
	if err != nil {
		return nil, protocol.Errorf(400, "InvalidEventPatternException", "%v", err)
	}
	var ev map[string]any
	if err := json.Unmarshal([]byte(in.Event), &ev); err != nil {
		return nil, protocol.Errorf(400, "InvalidEventPatternException", "Event is not valid. Reason: it must be a JSON object.")
	}
	return &testEventPatternOut{Result: p.Match(ev)}, nil
}

func (s *Service) putEvents(ctx context.Context, in *putEventsIn) (*putEventsOut, error) {
	if len(in.Entries) < 1 || len(in.Entries) > 10 {
		return nil, validation("1 validation error detected: Value at 'entries' failed to satisfy constraint: Member must have length less than or equal to 10 and greater than or equal to 1")
	}
	c := protocol.CallerFrom(ctx)
	db, err := s.db(c.Account)
	if err != nil {
		return nil, err
	}
	out := &putEventsOut{Entries: make([]putEventsResult, len(in.Entries))}
	type pending struct {
		bus  string
		body []byte
	}
	var deliver []pending
	for i, e := range in.Entries {
		if msg := entryProblem(e); msg != "" {
			code := "InvalidArgument"
			if strings.Contains(msg, "malformed") {
				code = "MalformedDetail"
			}
			out.Entries[i] = putEventsResult{ErrorCode: code, ErrorMessage: msg}
			out.FailedEntryCount++
			continue
		}
		bus := busName(e.EventBusName)
		if _, err := requireBus(ctx, db, c.Region, bus); err != nil {
			return nil, err
		}
		when := s.now()
		if e.Time != nil && !e.Time.IsZero() {
			when = e.Time.Time
		}
		resources := e.Resources
		if resources == nil {
			resources = []string{}
		}
		id := uuid.NewString()
		body, err := json.Marshal(envelope{
			Version: "0", ID: id, DetailType: e.DetailType, Source: e.Source, Account: c.Account,
			Time: when.UTC().Format(eventTimeFormat), Region: c.Region, Resources: resources, Detail: json.RawMessage(e.Detail),
		})
		if err != nil {
			return nil, err
		}
		out.Entries[i] = putEventsResult{EventID: id}
		deliver = append(deliver, pending{bus, body})
	}
	for _, d := range deliver {
		s.route(ctx, c.Account, c.Region, d.bus, d.body)
	}
	return out, nil
}

func entryProblem(e putEventsEntry) string {
	switch {
	case e.Source == "":
		return "Parameter Source is not valid. Reason: Source is a required argument."
	case e.DetailType == "":
		return "Parameter DetailType is not valid. Reason: DetailType is a required argument."
	case e.Detail == "":
		return "Parameter Detail is not valid. Reason: Detail is a required argument."
	}
	var detail map[string]any
	if json.Unmarshal([]byte(e.Detail), &detail) != nil || detail == nil {
		return "Detail is malformed."
	}
	return ""
}

// route sends an event on a bus to the targets of every enabled rule whose
// pattern matches it.
func (s *Service) route(ctx context.Context, account, region, bus string, event []byte) {
	depth, _ := ctx.Value(depthKey{}).(int)
	if s.targets == nil || depth >= maxForwardDepth {
		return
	}
	ctx = context.WithValue(context.WithoutCancel(ctx), depthKey{}, depth+1)
	db, err := s.db(account)
	if err != nil {
		return
	}
	rules, err := listRecs[ruleRec](ctx, db, kindRule, region, bus)
	if err != nil {
		return
	}
	var decoded any
	if json.Unmarshal(event, &decoded) != nil {
		return
	}
	for _, r := range rules {
		if r.V.Pattern == "" || !strings.HasPrefix(r.V.State, "ENABLED") {
			continue
		}
		p, err := ParsePattern(r.V.Pattern)
		if err != nil || !p.Match(decoded) {
			continue
		}
		targets, err := listRecs[json.RawMessage](ctx, db, kindTarget, region, ruleParent(bus, r.Name))
		if err != nil {
			continue
		}
		for _, t := range targets {
			s.send(ctx, account, region, bus, r.Name, t.V, event, decoded)
		}
	}
}

// send delivers one event to one target. A failed delivery goes to the
// target's dead-letter queue when it has one; AWS's retries aren't emulated.
func (s *Service) send(ctx context.Context, account, region, bus, rule string, raw json.RawMessage, event []byte, decoded any) {
	var t targetSpec
	if json.Unmarshal(raw, &t) != nil {
		return
	}
	arn := ruleARN(region, account, bus, rule)
	body, err := s.targetInput(t, event, decoded, arn, rule)
	if err == nil {
		msg := awslocal.Message{Body: body, Source: arn, RoleARN: t.RoleArn}
		if t.SqsParameters != nil {
			msg.GroupID = t.SqsParameters.MessageGroupID
		}
		err = s.targets.Send(ctx, t.Arn, msg)
	}
	if err != nil && t.DeadLetterConfig != nil && t.DeadLetterConfig.Arn != "" {
		s.targets.Send(ctx, t.DeadLetterConfig.Arn, awslocal.Message{
			Body: event, Source: arn,
			Attributes: map[string]string{"RULE_ARN": arn, "TARGET_ARN": t.Arn, "ERROR_MESSAGE": err.Error()},
		})
	}
}

// targetInput is what a target receives: its constant Input, the part of the
// event InputPath names, the filled InputTemplate, or the whole event.
func (s *Service) targetInput(t targetSpec, event []byte, decoded any, ruleArn, ruleName string) ([]byte, error) {
	switch {
	case t.Input != "":
		return []byte(t.Input), nil
	case t.InputPath != "":
		v, ok := JSONPath(decoded, t.InputPath)
		if !ok {
			return []byte("null"), nil
		}
		return json.Marshal(v)
	case t.InputTransformer != nil:
		reserved := map[string]any{
			"aws.events.rule-arn": ruleArn, "aws.events.rule-name": ruleName,
			"aws.events.event.ingestion-time": s.now().UTC().Format(eventTimeFormat),
			"aws.events.event":                decoded, "aws.events.event.json": decoded,
		}
		out, err := Transform(t.InputTransformer.InputPathsMap, t.InputTransformer.InputTemplate, decoded, reserved)
		return []byte(out), err
	}
	return event, nil
}

// Receive takes an event sent to a bus ARN: another bus's rule targeting it,
// or a service like S3 publishing notifications. The body is the event JSON.
func (s *Service) Receive(ctx context.Context, arn string, m awslocal.Message) error {
	a, err := awslocal.ParseARN(arn)
	if err != nil {
		return err
	}
	name, ok := strings.CutPrefix(a.Resource, "event-bus/")
	if !ok {
		return fmt.Errorf("can't deliver to %s: aws-local only takes events for event buses", arn)
	}
	var ev map[string]any
	if err := json.Unmarshal(m.Body, &ev); err != nil {
		return fmt.Errorf("the event sent to %s isn't a JSON object: %v", arn, err)
	}
	db, err := s.db(a.Account)
	if err != nil {
		return err
	}
	if _, err := requireBus(ctx, db, a.Region, name); err != nil {
		return err
	}
	// Events from services arrive without an envelope's own fields filled in.
	if _, ok := ev["id"]; !ok {
		ev["id"] = uuid.NewString()
	}
	if _, ok := ev["version"]; !ok {
		ev["version"] = "0"
	}
	if _, ok := ev["account"]; !ok {
		ev["account"] = a.Account
	}
	if _, ok := ev["region"]; !ok {
		ev["region"] = a.Region
	}
	if _, ok := ev["time"]; !ok {
		ev["time"] = s.now().UTC().Format(eventTimeFormat)
	}
	body, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	s.route(ctx, a.Account, a.Region, name, body)
	return nil
}

// Tick fires the scheduled rules that are due. A rule that fell behind
// (a paused clock, a stopped server) fires once, not once per missed run.
func (s *Service) Tick(ctx context.Context) {
	now := s.now()
	accounts, _ := awslocal.ListAccounts(s.state)
	for _, account := range accounts {
		db, err := s.db(account)
		if err != nil {
			continue
		}
		rules, err := listRecs[ruleRec](ctx, db, kindRule, "*", "*")
		if err != nil {
			continue
		}
		for _, r := range rules {
			if r.V.Schedule != "" && strings.HasPrefix(r.V.State, "ENABLED") {
				s.tickRule(ctx, account, r.Region, r.Parent, r.Name, now)
			}
		}
	}
}

func (s *Service) tickRule(ctx context.Context, account, region, bus, name string, now time.Time) {
	db, err := s.db(account)
	if err != nil {
		return
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return
	}
	defer tx.Rollback()
	var r ruleRec
	if ok, err := getRec(ctx, tx, kindRule, region, bus, name, &r); err != nil || !ok || r.Schedule == "" || !strings.HasPrefix(r.State, "ENABLED") {
		return
	}
	sched, err := ParseSchedule(r.Schedule)
	if err != nil {
		return
	}
	anchor := time.UnixMilli(r.Anchor)
	if r.Next == 0 {
		next := sched.Next(anchor, now)
		if next.IsZero() {
			return
		}
		r.Next = ms(next)
		if putRec(ctx, tx, kindRule, region, bus, name, r) == nil {
			tx.Commit()
		}
		return
	}
	due := time.UnixMilli(r.Next)
	if due.After(now) {
		return
	}
	if next := sched.Next(anchor, now); next.IsZero() {
		r.Next = ms(now.AddDate(300, 0, 0))
	} else {
		r.Next = ms(next)
	}
	if err := putRec(ctx, tx, kindRule, region, bus, name, r); err != nil {
		return
	}
	targets, err := listRecs[json.RawMessage](ctx, tx, kindTarget, region, ruleParent(bus, name))
	if err != nil || tx.Commit() != nil {
		return
	}

	arn := ruleARN(region, account, bus, name)
	body, err := json.Marshal(envelope{
		Version: "0", ID: uuid.NewString(), DetailType: "Scheduled Event", Source: "aws.events", Account: account,
		Time: due.UTC().Format(eventTimeFormat), Region: region, Resources: []string{arn}, Detail: json.RawMessage(`{}`),
	})
	if err != nil || s.targets == nil {
		return
	}
	var decoded any
	json.Unmarshal(body, &decoded)
	ctx = context.WithValue(ctx, depthKey{}, 1)
	for _, t := range targets {
		s.send(ctx, account, region, bus, name, t.V, body, decoded)
	}
}
