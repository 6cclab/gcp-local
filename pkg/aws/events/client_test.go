package events_test

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	eb "github.com/aws/aws-sdk-go-v2/service/eventbridge"
	"github.com/aws/aws-sdk-go-v2/service/eventbridge/types"
	"github.com/aws/smithy-go"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/awstest"
	"github.com/6cclab/stackyard/pkg/aws/events"
)

type delivery struct {
	arn string
	msg awslocal.Message
}

type recorder struct {
	mu   sync.Mutex
	got  []delivery
	fail bool
}

func (r *recorder) Receive(_ context.Context, arn string, m awslocal.Message) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.fail {
		return errors.New("the target is down")
	}
	r.got = append(r.got, delivery{arn, m})
	return nil
}

func (r *recorder) take() []delivery {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := r.got
	r.got = nil
	return out
}

type env struct {
	*events.Service
	c     *eb.Client
	clock *awstest.Clock
	sqs   *recorder
	fn    *recorder
}

func start(t *testing.T) env {
	t.Helper()
	st := awstest.New(t)
	clock := awstest.NewClock()
	targets := awslocal.NewTargets()
	e := env{c: nil, clock: clock, sqs: &recorder{}, fn: &recorder{}}
	targets.Register("sqs", e.sqs)
	targets.Register("lambda", e.fn)
	svc := events.Open(st.StateDir, targets, clock.Now)
	t.Cleanup(func() { svc.Close() })
	targets.Register("events", svc)
	st.Edge.Handle("events", svc.Handler(), events.TargetPrefix)
	e.Service = svc
	e.c = eb.NewFromConfig(st.Config())
	return e
}

func code(err error) string {
	var ae smithy.APIError
	if errors.As(err, &ae) {
		return ae.ErrorCode()
	}
	return ""
}

const (
	queueARN = "arn:aws:sqs:us-east-1:000000000000:orders"
	fnARN    = "arn:aws:lambda:us-east-1:000000000000:function:handler"
)

func (e env) rule(t *testing.T, bus, name, pattern string, targets ...types.Target) {
	t.Helper()
	ctx := context.Background()
	in := &eb.PutRuleInput{Name: aws.String(name), EventPattern: aws.String(pattern)}
	if bus != "" {
		in.EventBusName = aws.String(bus)
	}
	if _, err := e.c.PutRule(ctx, in); err != nil {
		t.Fatal(err)
	}
	if len(targets) > 0 {
		out, err := e.c.PutTargets(ctx, &eb.PutTargetsInput{Rule: aws.String(name), EventBusName: in.EventBusName, Targets: targets})
		if err != nil || out.FailedEntryCount != 0 {
			t.Fatalf("PutTargets: %v %+v", err, out)
		}
	}
}

func entry(source, detailType, detail string) types.PutEventsRequestEntry {
	return types.PutEventsRequestEntry{Source: aws.String(source), DetailType: aws.String(detailType), Detail: aws.String(detail)}
}

func (e env) put(t *testing.T, entries ...types.PutEventsRequestEntry) *eb.PutEventsOutput {
	t.Helper()
	out, err := e.c.PutEvents(context.Background(), &eb.PutEventsInput{Entries: entries})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func decode(t *testing.T, b []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("%s: %v", b, err)
	}
	return m
}

func TestBuses(t *testing.T) {
	e := start(t)
	ctx := context.Background()
	def, err := e.c.DescribeEventBus(ctx, &eb.DescribeEventBusInput{})
	if err != nil || aws.ToString(def.Name) != "default" || aws.ToString(def.Arn) != "arn:aws:events:us-east-1:000000000000:event-bus/default" {
		t.Fatalf("default bus: %v %+v", err, def)
	}
	created, err := e.c.CreateEventBus(ctx, &eb.CreateEventBusInput{Name: aws.String("orders"), Description: aws.String("order events"), Tags: []types.Tag{{Key: aws.String("env"), Value: aws.String("dev")}}})
	if err != nil || aws.ToString(created.EventBusArn) != "arn:aws:events:us-east-1:000000000000:event-bus/orders" {
		t.Fatalf("create: %v %+v", err, created)
	}
	if _, err := e.c.CreateEventBus(ctx, &eb.CreateEventBusInput{Name: aws.String("orders")}); code(err) != "ResourceAlreadyExistsException" {
		t.Errorf("duplicate: %v", err)
	}
	if _, err := e.c.CreateEventBus(ctx, &eb.CreateEventBusInput{Name: aws.String("default")}); code(err) != "ResourceAlreadyExistsException" {
		t.Errorf("create default: %v", err)
	}
	desc, err := e.c.DescribeEventBus(ctx, &eb.DescribeEventBusInput{Name: aws.String("orders")})
	if err != nil || aws.ToString(desc.Description) != "order events" || desc.CreationTime == nil {
		t.Errorf("describe: %v %+v", err, desc)
	}
	list, err := e.c.ListEventBuses(ctx, &eb.ListEventBusesInput{})
	if err != nil || len(list.EventBuses) != 2 || aws.ToString(list.EventBuses[0].Name) != "default" {
		t.Errorf("list: %v %+v", err, list)
	}
	prefixed, _ := e.c.ListEventBuses(ctx, &eb.ListEventBusesInput{NamePrefix: aws.String("ord")})
	if len(prefixed.EventBuses) != 1 {
		t.Errorf("prefix list = %d", len(prefixed.EventBuses))
	}

	arn := aws.ToString(created.EventBusArn)
	if _, err := e.c.TagResource(ctx, &eb.TagResourceInput{ResourceARN: aws.String(arn), Tags: []types.Tag{{Key: aws.String("team"), Value: aws.String("core")}}}); err != nil {
		t.Fatal(err)
	}
	e.c.UntagResource(ctx, &eb.UntagResourceInput{ResourceARN: aws.String(arn), TagKeys: []string{"env"}})
	tags, err := e.c.ListTagsForResource(ctx, &eb.ListTagsForResourceInput{ResourceARN: aws.String(arn)})
	if err != nil || len(tags.Tags) != 1 || aws.ToString(tags.Tags[0].Key) != "team" {
		t.Errorf("tags: %v %+v", err, tags)
	}

	if _, err := e.c.UpdateEventBus(ctx, &eb.UpdateEventBusInput{Name: aws.String("orders"), Description: aws.String("changed")}); err != nil {
		t.Fatal(err)
	}
	desc, _ = e.c.DescribeEventBus(ctx, &eb.DescribeEventBusInput{Name: aws.String("orders")})
	if aws.ToString(desc.Description) != "changed" {
		t.Errorf("description after update = %q", aws.ToString(desc.Description))
	}

	if _, err := e.c.DeleteEventBus(ctx, &eb.DeleteEventBusInput{Name: aws.String("default")}); code(err) != "ValidationException" {
		t.Errorf("delete default: %v", err)
	}
	e.rule(t, "orders", "r", `{"source":["x"]}`)
	if _, err := e.c.DeleteEventBus(ctx, &eb.DeleteEventBusInput{Name: aws.String("orders")}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.c.DescribeEventBus(ctx, &eb.DescribeEventBusInput{Name: aws.String("orders")}); code(err) != "ResourceNotFoundException" {
		t.Errorf("describe deleted: %v", err)
	}
	if _, err := e.c.DescribeRule(ctx, &eb.DescribeRuleInput{Name: aws.String("r"), EventBusName: aws.String("orders")}); code(err) != "ResourceNotFoundException" {
		t.Errorf("rule of a deleted bus: %v", err)
	}
}

func TestRulesAndTargets(t *testing.T) {
	e := start(t)
	ctx := context.Background()
	pattern := `{"source":["shop"],"detail-type":["order placed"]}`
	out, err := e.c.PutRule(ctx, &eb.PutRuleInput{Name: aws.String("orders"), EventPattern: aws.String(pattern), Description: aws.String("all orders"),
		Tags: []types.Tag{{Key: aws.String("env"), Value: aws.String("dev")}}})
	if err != nil || aws.ToString(out.RuleArn) != "arn:aws:events:us-east-1:000000000000:rule/orders" {
		t.Fatalf("PutRule: %v %+v", err, out)
	}
	d, err := e.c.DescribeRule(ctx, &eb.DescribeRuleInput{Name: aws.String("orders")})
	if err != nil || aws.ToString(d.EventPattern) != pattern || d.State != types.RuleStateEnabled || aws.ToString(d.EventBusName) != "default" || d.ScheduleExpression != nil {
		t.Fatalf("describe: %v %+v", err, d)
	}
	tags, _ := e.c.ListTagsForResource(ctx, &eb.ListTagsForResourceInput{ResourceARN: out.RuleArn})
	if len(tags.Tags) != 1 {
		t.Errorf("rule tags = %+v", tags.Tags)
	}

	for _, bad := range []struct {
		in   eb.PutRuleInput
		want string
	}{
		{eb.PutRuleInput{Name: aws.String("x")}, "ValidationException"},
		{eb.PutRuleInput{Name: aws.String("x"), EventPattern: aws.String(`{"source":"x"}`)}, "InvalidEventPatternException"},
		{eb.PutRuleInput{Name: aws.String("x"), ScheduleExpression: aws.String("rate(1 minutes)")}, "ValidationException"},
		{eb.PutRuleInput{Name: aws.String("bad name"), EventPattern: aws.String(`{}`)}, "ValidationException"},
		{eb.PutRuleInput{Name: aws.String("x"), EventPattern: aws.String(`{}`), EventBusName: aws.String("nope")}, "ResourceNotFoundException"},
	} {
		if _, err := e.c.PutRule(ctx, &bad.in); code(err) != bad.want {
			t.Errorf("PutRule(%+v) = %v, want %s", bad.in, err, bad.want)
		}
	}
	e.c.CreateEventBus(ctx, &eb.CreateEventBusInput{Name: aws.String("custom")})
	if _, err := e.c.PutRule(ctx, &eb.PutRuleInput{Name: aws.String("x"), ScheduleExpression: aws.String("rate(5 minutes)"), EventBusName: aws.String("custom")}); code(err) != "ValidationException" {
		t.Errorf("schedule on a custom bus: %v", err)
	}
	custom, err := e.c.PutRule(ctx, &eb.PutRuleInput{Name: aws.String("orders"), EventPattern: aws.String(`{}`), EventBusName: aws.String("custom")})
	if err != nil || aws.ToString(custom.RuleArn) != "arn:aws:events:us-east-1:000000000000:rule/custom/orders" {
		t.Errorf("custom bus rule: %v %+v", err, custom)
	}

	for _, n := range []string{"a-1", "a-2", "b-1"} {
		e.c.PutRule(ctx, &eb.PutRuleInput{Name: aws.String(n), EventPattern: aws.String(`{}`), State: types.RuleStateDisabled})
	}
	got, err := e.c.ListRules(ctx, &eb.ListRulesInput{NamePrefix: aws.String("a-")})
	if err != nil || len(got.Rules) != 2 || got.Rules[0].State != types.RuleStateDisabled {
		t.Errorf("list prefix: %v %+v", err, got)
	}
	total, pages := 0, 0
	var token *string
	for {
		p, err := e.c.ListRules(ctx, &eb.ListRulesInput{Limit: aws.Int32(2), NextToken: token})
		if err != nil {
			t.Fatal(err)
		}
		pages++
		total += len(p.Rules)
		if token = p.NextToken; token == nil {
			break
		}
	}
	if total != 4 || pages != 2 {
		t.Errorf("paged %d rules in %d pages, want 4 in 2", total, pages)
	}

	e.c.EnableRule(ctx, &eb.EnableRuleInput{Name: aws.String("a-1")})
	d, _ = e.c.DescribeRule(ctx, &eb.DescribeRuleInput{Name: aws.String("a-1")})
	if d.State != types.RuleStateEnabled {
		t.Errorf("after EnableRule: %s", d.State)
	}
	e.c.DisableRule(ctx, &eb.DisableRuleInput{Name: aws.String("a-1")})
	d, _ = e.c.DescribeRule(ctx, &eb.DescribeRuleInput{Name: aws.String("a-1")})
	if d.State != types.RuleStateDisabled {
		t.Errorf("after DisableRule: %s", d.State)
	}

	// Targets are stored as sent.
	targets := []types.Target{
		{Id: aws.String("queue"), Arn: aws.String(queueARN), InputTransformer: &types.InputTransformer{
			InputPathsMap: map[string]string{"id": "$.detail.id"}, InputTemplate: aws.String(`{"order":<id>}`)},
			DeadLetterConfig: &types.DeadLetterConfig{Arn: aws.String("arn:aws:sqs:us-east-1:000000000000:dlq")},
			RetryPolicy:      &types.RetryPolicy{MaximumRetryAttempts: aws.Int32(3), MaximumEventAgeInSeconds: aws.Int32(600)},
			SqsParameters:    &types.SqsParameters{MessageGroupId: aws.String("g")}},
		{Id: aws.String("fn"), Arn: aws.String(fnARN), Input: aws.String(`{"fixed":true}`)},
	}
	if _, err := e.c.PutTargets(ctx, &eb.PutTargetsInput{Rule: aws.String("orders"), Targets: targets}); err != nil {
		t.Fatal(err)
	}
	listed, err := e.c.ListTargetsByRule(ctx, &eb.ListTargetsByRuleInput{Rule: aws.String("orders")})
	if err != nil || len(listed.Targets) != 2 {
		t.Fatalf("list targets: %v %+v", err, listed)
	}
	q := listed.Targets[1] // "queue" sorts after "fn"
	if aws.ToString(q.Id) != "queue" || aws.ToString(q.InputTransformer.InputTemplate) != `{"order":<id>}` || q.InputTransformer.InputPathsMap["id"] != "$.detail.id" ||
		aws.ToInt32(q.RetryPolicy.MaximumRetryAttempts) != 3 || aws.ToString(q.DeadLetterConfig.Arn) != "arn:aws:sqs:us-east-1:000000000000:dlq" || aws.ToString(q.SqsParameters.MessageGroupId) != "g" {
		t.Errorf("target came back as %+v", q)
	}
	names, err := e.c.ListRuleNamesByTarget(ctx, &eb.ListRuleNamesByTargetInput{TargetArn: aws.String(fnARN)})
	if err != nil || len(names.RuleNames) != 1 || names.RuleNames[0] != "orders" {
		t.Errorf("rule names by target: %v %+v", err, names)
	}

	if _, err := e.c.DeleteRule(ctx, &eb.DeleteRuleInput{Name: aws.String("orders")}); code(err) != "ValidationException" {
		t.Errorf("delete a rule with targets: %v", err)
	}
	if _, err := e.c.PutTargets(ctx, &eb.PutTargetsInput{Rule: aws.String("orders"), Targets: []types.Target{{Id: aws.String("both"), Arn: aws.String(fnARN), Input: aws.String("{}"), InputPath: aws.String("$.detail")}}}); code(err) != "ValidationException" {
		t.Errorf("Input and InputPath together: %v", err)
	}
	if _, err := e.c.PutTargets(ctx, &eb.PutTargetsInput{Rule: aws.String("orders"), Targets: []types.Target{{Id: aws.String("bad"), Arn: aws.String(fnARN), Input: aws.String("not json")}}}); code(err) != "ValidationException" {
		t.Errorf("Input that isn't JSON: %v", err)
	}
	var more []types.Target
	for _, id := range []string{"t3", "t4", "t5", "t6"} {
		more = append(more, types.Target{Id: aws.String(id), Arn: aws.String(fnARN)})
	}
	if _, err := e.c.PutTargets(ctx, &eb.PutTargetsInput{Rule: aws.String("orders"), Targets: more}); code(err) != "LimitExceededException" {
		t.Errorf("more than 5 targets: %v", err)
	}
	if _, err := e.c.PutTargets(ctx, &eb.PutTargetsInput{Rule: aws.String("missing"), Targets: targets[:1]}); code(err) != "ResourceNotFoundException" {
		t.Errorf("targets on a missing rule: %v", err)
	}
	rm, err := e.c.RemoveTargets(ctx, &eb.RemoveTargetsInput{Rule: aws.String("orders"), Ids: []string{"queue", "fn"}})
	if err != nil || rm.FailedEntryCount != 0 {
		t.Fatalf("remove: %v %+v", err, rm)
	}
	if _, err := e.c.DeleteRule(ctx, &eb.DeleteRuleInput{Name: aws.String("orders")}); err != nil {
		t.Errorf("delete after removing targets: %v", err)
	}
	if _, err := e.c.DescribeRule(ctx, &eb.DescribeRuleInput{Name: aws.String("orders")}); code(err) != "ResourceNotFoundException" {
		t.Errorf("describe a deleted rule: %v", err)
	}
}

func TestPutEventsDeliversToMatchingTargets(t *testing.T) {
	e := start(t)
	pattern := `{"source":["shop"],"detail":{"total":[{"numeric":[">",100]}]}}`
	e.rule(t, "", "big-orders", pattern,
		types.Target{Id: aws.String("whole"), Arn: aws.String(queueARN), SqsParameters: &types.SqsParameters{MessageGroupId: aws.String("grp")}},
		types.Target{Id: aws.String("path"), Arn: aws.String(fnARN + ":path"), InputPath: aws.String("$.detail.total")},
		types.Target{Id: aws.String("fixed"), Arn: aws.String(fnARN + ":fixed"), Input: aws.String(`{"fixed":true}`)},
		types.Target{Id: aws.String("transformed"), Arn: aws.String(fnARN + ":tr"), InputTransformer: &types.InputTransformer{
			InputPathsMap: map[string]string{"id": "$.detail.id", "total": "$.detail.total", "rule": "$.source"},
			InputTemplate: aws.String(`{"order":"<id>","total":<total>,"from":<rule>,"via":"<aws.events.rule-name>"}`)}},
	)
	e.rule(t, "", "off", pattern, types.Target{Id: aws.String("t"), Arn: aws.String(queueARN + "-off")})
	e.c.DisableRule(context.Background(), &eb.DisableRuleInput{Name: aws.String("off")})
	e.rule(t, "", "other-source", `{"source":["warehouse"]}`, types.Target{Id: aws.String("t"), Arn: aws.String(queueARN + "-other")})

	when := time.Date(2026, 12, 4, 9, 30, 0, 0, time.UTC)
	out := e.put(t,
		types.PutEventsRequestEntry{Source: aws.String("shop"), DetailType: aws.String("order placed"), Detail: aws.String(`{"id":"o-1","total":250}`),
			Resources: []string{"arn:aws:x"}, Time: &when},
		entry("shop", "order placed", `{"id":"o-2","total":20}`),
	)
	if out.FailedEntryCount != 0 || len(out.Entries) != 2 || aws.ToString(out.Entries[0].EventId) == "" {
		t.Fatalf("put out = %+v", out)
	}

	got := append(e.sqs.take(), e.fn.take()...)
	byArn := map[string]delivery{}
	for _, d := range got {
		if _, dup := byArn[d.arn]; dup {
			t.Errorf("%s delivered twice", d.arn)
		}
		byArn[d.arn] = d
	}
	if len(byArn) != 4 {
		t.Fatalf("delivered to %d targets, want 4: %v", len(byArn), got)
	}
	whole := decode(t, byArn[queueARN].msg.Body)
	if whole["source"] != "shop" || whole["detail-type"] != "order placed" || whole["account"] != "000000000000" || whole["region"] != "us-east-1" ||
		whole["time"] != "2026-12-04T09:30:00Z" || whole["id"] != aws.ToString(out.Entries[0].EventId) || whole["version"] != "0" ||
		whole["detail"].(map[string]any)["id"] != "o-1" || whole["resources"].([]any)[0] != "arn:aws:x" {
		t.Errorf("event = %v", whole)
	}
	if byArn[queueARN].msg.GroupID != "grp" || byArn[queueARN].msg.Source != "arn:aws:events:us-east-1:000000000000:rule/big-orders" {
		t.Errorf("message = %+v", byArn[queueARN].msg)
	}
	if string(byArn[fnARN+":path"].msg.Body) != "250" {
		t.Errorf("InputPath body = %s", byArn[fnARN+":path"].msg.Body)
	}
	if string(byArn[fnARN+":fixed"].msg.Body) != `{"fixed":true}` {
		t.Errorf("Input body = %s", byArn[fnARN+":fixed"].msg.Body)
	}
	if want := `{"order":"o-1","total":250,"from":"shop","via":"big-orders"}`; string(byArn[fnARN+":tr"].msg.Body) != want {
		t.Errorf("transformed body = %s, want %s", byArn[fnARN+":tr"].msg.Body, want)
	}

	// Entry problems are reported per entry; the rest still go through.
	out = e.put(t,
		types.PutEventsRequestEntry{DetailType: aws.String("x"), Detail: aws.String(`{}`)},
		types.PutEventsRequestEntry{Source: aws.String("s"), Detail: aws.String(`{}`)},
		types.PutEventsRequestEntry{Source: aws.String("s"), DetailType: aws.String("x")},
		types.PutEventsRequestEntry{Source: aws.String("s"), DetailType: aws.String("x"), Detail: aws.String(`not json`)},
		entry("shop", "order placed", `{"id":"o-3","total":500}`),
	)
	if out.FailedEntryCount != 4 || aws.ToString(out.Entries[0].ErrorCode) != "InvalidArgument" || aws.ToString(out.Entries[3].ErrorCode) != "MalformedDetail" || aws.ToString(out.Entries[4].EventId) == "" {
		t.Errorf("put out = %+v", out)
	}
	if n := len(e.sqs.take()) + len(e.fn.take()); n != 4 {
		t.Errorf("deliveries after a partly failed put = %d, want 4", n)
	}
	if _, err := e.c.PutEvents(context.Background(), &eb.PutEventsInput{Entries: []types.PutEventsRequestEntry{{Source: aws.String("s"), DetailType: aws.String("x"), Detail: aws.String(`{}`), EventBusName: aws.String("nope")}}}); code(err) != "ResourceNotFoundException" {
		t.Errorf("put to a missing bus: %v", err)
	}
}

func TestBusesForwardAndReceive(t *testing.T) {
	e := start(t)
	ctx := context.Background()
	if _, err := e.c.CreateEventBus(ctx, &eb.CreateEventBusInput{Name: aws.String("audit")}); err != nil {
		t.Fatal(err)
	}
	auditARN := "arn:aws:events:us-east-1:000000000000:event-bus/audit"
	e.rule(t, "", "forward", `{"source":["shop"]}`, types.Target{Id: aws.String("bus"), Arn: aws.String(auditARN)})
	e.rule(t, "audit", "store", `{"detail":{"id":["o-1"]}}`, types.Target{Id: aws.String("q"), Arn: aws.String(queueARN)})

	e.put(t, entry("shop", "order placed", `{"id":"o-1"}`), entry("shop", "order placed", `{"id":"o-2"}`), entry("other", "x", `{"id":"o-1"}`))
	got := e.sqs.take()
	if len(got) != 1 || decode(t, got[0].msg.Body)["detail"].(map[string]any)["id"] != "o-1" {
		t.Fatalf("forwarded deliveries = %+v", got)
	}

	// A service sends an event to a bus ARN: the S3 notification path.
	body := `{"detail-type":"Object Created","source":"aws.s3","detail":{"id":"o-1","bucket":{"name":"b"}}}`
	if err := e.Receive(ctx, auditARN, awslocal.Message{Body: []byte(body)}); err != nil {
		t.Fatal(err)
	}
	got = e.sqs.take()
	if len(got) != 1 {
		t.Fatalf("deliveries after Receive = %d", len(got))
	}
	ev := decode(t, got[0].msg.Body)
	if ev["id"] == nil || ev["account"] != "000000000000" || ev["region"] != "us-east-1" || ev["time"] == nil {
		t.Errorf("received event wasn't completed: %v", ev)
	}
	if err := e.Receive(ctx, "arn:aws:events:us-east-1:000000000000:event-bus/nope", awslocal.Message{Body: []byte(body)}); err == nil {
		t.Error("Receive for a missing bus succeeded")
	}
	if err := e.Receive(ctx, auditARN, awslocal.Message{Body: []byte("not json")}); err == nil {
		t.Error("Receive of a body that isn't JSON succeeded")
	}
	if err := e.Receive(ctx, "arn:aws:events:us-east-1:000000000000:rule/x", awslocal.Message{Body: []byte(body)}); err == nil {
		t.Error("Receive for a rule ARN succeeded")
	}

	// A bus that forwards to itself doesn't loop.
	e.rule(t, "audit", "loop", `{}`, types.Target{Id: aws.String("self"), Arn: aws.String(auditARN)})
	e.put(t, types.PutEventsRequestEntry{Source: aws.String("s"), DetailType: aws.String("x"), Detail: aws.String(`{"id":"o-1"}`), EventBusName: aws.String("audit")})
	if n := len(e.sqs.take()); n == 0 {
		t.Error("the loop swallowed the delivery")
	}
}

func TestFailedDeliveryGoesToTheDeadLetterQueue(t *testing.T) {
	e := start(t)
	e.fn.fail = true
	e.rule(t, "", "r", `{"source":["shop"]}`, types.Target{Id: aws.String("t"), Arn: aws.String(fnARN), DeadLetterConfig: &types.DeadLetterConfig{Arn: aws.String(queueARN)}})
	e.put(t, entry("shop", "x", `{}`))
	got := e.sqs.take()
	if len(got) != 1 || decode(t, got[0].msg.Body)["source"] != "shop" || got[0].msg.Attributes["ERROR_MESSAGE"] != "the target is down" {
		t.Errorf("DLQ deliveries = %+v", got)
	}
}

func TestScheduledRulesFireOnTheClock(t *testing.T) {
	e := start(t)
	ctx := context.Background()
	target := func(arn string) types.Target { return types.Target{Id: aws.String("t"), Arn: aws.String(arn)} }
	for name, expr := range map[string]string{"every5": "rate(5 minutes)", "noon": "cron(0 13 * * ? *)", "off": "rate(1 minute)"} {
		if _, err := e.c.PutRule(ctx, &eb.PutRuleInput{Name: aws.String(name), ScheduleExpression: aws.String(expr)}); err != nil {
			t.Fatal(err)
		}
	}
	e.c.PutTargets(ctx, &eb.PutTargetsInput{Rule: aws.String("every5"), Targets: []types.Target{target(queueARN)}})
	e.c.PutTargets(ctx, &eb.PutTargetsInput{Rule: aws.String("noon"), Targets: []types.Target{target(fnARN)}})
	e.c.PutTargets(ctx, &eb.PutTargetsInput{Rule: aws.String("off"), Targets: []types.Target{target(queueARN + "-off")}})
	e.c.DisableRule(ctx, &eb.DisableRuleInput{Name: aws.String("off")})
	if d, _ := e.c.DescribeRule(ctx, &eb.DescribeRuleInput{Name: aws.String("every5")}); aws.ToString(d.ScheduleExpression) != "rate(5 minutes)" || d.EventPattern != nil {
		t.Errorf("describe = %+v", d)
	}

	e.Tick(ctx)
	if n := len(e.sqs.take()) + len(e.fn.take()); n != 0 {
		t.Fatalf("fired %d times before any time passed", n)
	}
	e.clock.Advance(4*time.Minute + 59*time.Second)
	e.Tick(ctx)
	if n := len(e.sqs.take()); n != 0 {
		t.Fatalf("fired a rate(5 minutes) rule after 4m59s")
	}
	e.clock.Advance(time.Second)
	e.Tick(ctx)
	got := e.sqs.take()
	if len(got) != 1 {
		t.Fatalf("rate rule fired %d times at 5 minutes, want 1", len(got))
	}
	ev := decode(t, got[0].msg.Body)
	if ev["detail-type"] != "Scheduled Event" || ev["source"] != "aws.events" || ev["time"] != "2026-12-04T12:05:00Z" ||
		ev["resources"].([]any)[0] != "arn:aws:events:us-east-1:000000000000:rule/every5" || len(ev["detail"].(map[string]any)) != 0 {
		t.Errorf("scheduled event = %v", ev)
	}
	e.Tick(ctx)
	if n := len(e.sqs.take()); n != 0 {
		t.Errorf("fired twice for the same minute")
	}

	// A long gap fires once, not once per missed run.
	e.clock.Advance(40 * time.Minute)
	e.Tick(ctx)
	if n := len(e.sqs.take()); n != 1 {
		t.Errorf("fired %d times after a gap", n)
	}
	// The cron rule fired at 13:00 on its way (the clock is now 12:45...), so move on.
	e.clock.Advance(20 * time.Minute)
	e.Tick(ctx)
	if n := len(e.fn.take()); n != 1 {
		t.Errorf("cron(0 13 * * ? *) fired %d times by 13:05, want 1", n)
	}
	e.sqs.take()

	// A disabled rule stays quiet, and enabling it starts its rhythm from then.
	e.clock.Advance(time.Hour)
	e.Tick(ctx)
	e.c.EnableRule(ctx, &eb.EnableRuleInput{Name: aws.String("off")})
	e.Tick(ctx)
	e.clock.Advance(30 * time.Second)
	e.Tick(ctx)
	e.clock.Advance(30 * time.Second)
	e.Tick(ctx)
	var offFired int
	for _, d := range e.sqs.take() {
		if d.arn == queueARN+"-off" {
			offFired++
		}
	}
	if offFired != 1 {
		t.Errorf("re-enabled rate(1 minute) rule fired %d times after a minute, want 1", offFired)
	}
}

func TestTestEventPattern(t *testing.T) {
	e := start(t)
	ctx := context.Background()
	event := `{"id":"1","source":"shop","detail-type":"x","account":"1","time":"2026-12-04T09:30:00Z","region":"us-east-1","resources":[],"detail":{"n":7}}`
	for pattern, want := range map[string]bool{
		`{"source":["shop"]}`:                           true,
		`{"source":["other"]}`:                          false,
		`{"detail":{"n":[{"numeric":[">",5,"<",10]}]}}`: true,
		`{"detail":{"n":[{"anything-but":7}]}}`:         false,
	} {
		out, err := e.c.TestEventPattern(ctx, &eb.TestEventPatternInput{EventPattern: aws.String(pattern), Event: aws.String(event)})
		if err != nil || out.Result != want {
			t.Errorf("TestEventPattern(%s) = %v, %v; want %v", pattern, out, err, want)
		}
	}
	if _, err := e.c.TestEventPattern(ctx, &eb.TestEventPatternInput{EventPattern: aws.String(`{"a":"b"}`), Event: aws.String(event)}); code(err) != "InvalidEventPatternException" {
		t.Errorf("bad pattern: %v", err)
	}
}

func TestPermissionsAndArchives(t *testing.T) {
	e := start(t)
	ctx := context.Background()
	if _, err := e.c.PutPermission(ctx, &eb.PutPermissionInput{StatementId: aws.String("other-account"), Action: aws.String("events:PutEvents"), Principal: aws.String("111122223333")}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.c.PutPermission(ctx, &eb.PutPermissionInput{StatementId: aws.String("other-account"), Action: aws.String("events:PutEvents"), Principal: aws.String("111122223333")}); code(err) != "ResourceAlreadyExistsException" {
		t.Errorf("duplicate statement: %v", err)
	}
	e.c.PutPermission(ctx, &eb.PutPermissionInput{StatementId: aws.String("everyone"), Action: aws.String("events:PutEvents"), Principal: aws.String("*")})
	bus, _ := e.c.DescribeEventBus(ctx, &eb.DescribeEventBusInput{})
	var doc struct{ Statement []map[string]any }
	if err := json.Unmarshal([]byte(aws.ToString(bus.Policy)), &doc); err != nil || len(doc.Statement) != 2 ||
		doc.Statement[0]["Principal"].(map[string]any)["AWS"] != "arn:aws:iam::111122223333:root" || doc.Statement[1]["Principal"] != "*" ||
		doc.Statement[0]["Resource"] != "arn:aws:events:us-east-1:000000000000:event-bus/default" {
		t.Errorf("policy = %s (%v)", aws.ToString(bus.Policy), err)
	}
	if _, err := e.c.RemovePermission(ctx, &eb.RemovePermissionInput{StatementId: aws.String("other-account")}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.c.RemovePermission(ctx, &eb.RemovePermissionInput{StatementId: aws.String("other-account")}); code(err) != "ResourceNotFoundException" {
		t.Errorf("remove twice: %v", err)
	}
	e.c.RemovePermission(ctx, &eb.RemovePermissionInput{RemoveAllPermissions: true})
	bus, _ = e.c.DescribeEventBus(ctx, &eb.DescribeEventBusInput{})
	if bus.Policy != nil {
		t.Errorf("policy after removing all = %s", aws.ToString(bus.Policy))
	}

	arn := "arn:aws:events:us-east-1:000000000000:event-bus/default"
	created, err := e.c.CreateArchive(ctx, &eb.CreateArchiveInput{ArchiveName: aws.String("all"), EventSourceArn: aws.String(arn), RetentionDays: aws.Int32(7), EventPattern: aws.String(`{"source":["shop"]}`)})
	if err != nil || created.State != types.ArchiveStateEnabled || aws.ToString(created.ArchiveArn) != "arn:aws:events:us-east-1:000000000000:archive/all" {
		t.Fatalf("create archive: %v %+v", err, created)
	}
	if _, err := e.c.CreateArchive(ctx, &eb.CreateArchiveInput{ArchiveName: aws.String("all"), EventSourceArn: aws.String(arn)}); code(err) != "ResourceAlreadyExistsException" {
		t.Errorf("duplicate archive: %v", err)
	}
	d, err := e.c.DescribeArchive(ctx, &eb.DescribeArchiveInput{ArchiveName: aws.String("all")})
	if err != nil || aws.ToInt32(d.RetentionDays) != 7 || aws.ToString(d.EventPattern) != `{"source":["shop"]}` {
		t.Errorf("describe archive: %v %+v", err, d)
	}
	l, err := e.c.ListArchives(ctx, &eb.ListArchivesInput{NamePrefix: aws.String("a")})
	if err != nil || len(l.Archives) != 1 {
		t.Errorf("list archives: %v %+v", err, l)
	}
	if _, err := e.c.DeleteArchive(ctx, &eb.DeleteArchiveInput{ArchiveName: aws.String("all")}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.c.DescribeArchive(ctx, &eb.DescribeArchiveInput{ArchiveName: aws.String("all")}); code(err) != "ResourceNotFoundException" {
		t.Errorf("describe deleted archive: %v", err)
	}
}

func TestConnectionsAndAPIDestinations(t *testing.T) {
	e := start(t)
	ctx := context.Background()
	conn, err := e.c.CreateConnection(ctx, &eb.CreateConnectionInput{Name: aws.String("api"), AuthorizationType: types.ConnectionAuthorizationTypeApiKey,
		AuthParameters: &types.CreateConnectionAuthRequestParameters{ApiKeyAuthParameters: &types.CreateConnectionApiKeyAuthRequestParameters{ApiKeyName: aws.String("x-key"), ApiKeyValue: aws.String("s3cret")}}})
	if err != nil || conn.ConnectionState != types.ConnectionStateAuthorized || aws.ToString(conn.ConnectionArn) == "" {
		t.Fatalf("create connection: %v %+v", err, conn)
	}
	d, err := e.c.DescribeConnection(ctx, &eb.DescribeConnectionInput{Name: aws.String("api")})
	if err != nil || aws.ToString(d.AuthParameters.ApiKeyAuthParameters.ApiKeyName) != "x-key" || d.AuthorizationType != types.ConnectionAuthorizationTypeApiKey {
		t.Fatalf("describe connection: %v %+v", err, d)
	}
	if _, err := e.c.CreateConnection(ctx, &eb.CreateConnectionInput{Name: aws.String("api"), AuthorizationType: types.ConnectionAuthorizationTypeApiKey,
		AuthParameters: &types.CreateConnectionAuthRequestParameters{}}); code(err) != "ResourceAlreadyExistsException" {
		t.Errorf("duplicate connection: %v", err)
	}
	dest, err := e.c.CreateApiDestination(ctx, &eb.CreateApiDestinationInput{Name: aws.String("hook"), ConnectionArn: conn.ConnectionArn, InvocationEndpoint: aws.String("https://example.com/hook"), HttpMethod: types.ApiDestinationHttpMethodPost})
	if err != nil || dest.ApiDestinationState != types.ApiDestinationStateActive {
		t.Fatalf("create api destination: %v %+v", err, dest)
	}
	dd, err := e.c.DescribeApiDestination(ctx, &eb.DescribeApiDestinationInput{Name: aws.String("hook")})
	if err != nil || aws.ToString(dd.InvocationEndpoint) != "https://example.com/hook" || aws.ToInt32(dd.InvocationRateLimitPerSecond) != 300 {
		t.Errorf("describe api destination: %v %+v", err, dd)
	}
	if _, err := e.c.UpdateApiDestination(ctx, &eb.UpdateApiDestinationInput{Name: aws.String("hook"), InvocationRateLimitPerSecond: aws.Int32(10)}); err != nil {
		t.Fatal(err)
	}
	dd, _ = e.c.DescribeApiDestination(ctx, &eb.DescribeApiDestinationInput{Name: aws.String("hook")})
	if aws.ToInt32(dd.InvocationRateLimitPerSecond) != 10 || aws.ToString(dd.InvocationEndpoint) != "https://example.com/hook" {
		t.Errorf("after update: %+v", dd)
	}
	if l, err := e.c.ListConnections(ctx, &eb.ListConnectionsInput{}); err != nil || len(l.Connections) != 1 {
		t.Errorf("list connections: %v %+v", err, l)
	}
	if l, err := e.c.ListApiDestinations(ctx, &eb.ListApiDestinationsInput{}); err != nil || len(l.ApiDestinations) != 1 {
		t.Errorf("list api destinations: %v %+v", err, l)
	}
	if _, err := e.c.DeleteApiDestination(ctx, &eb.DeleteApiDestinationInput{Name: aws.String("hook")}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.c.DeleteConnection(ctx, &eb.DeleteConnectionInput{Name: aws.String("api")}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.c.DescribeConnection(ctx, &eb.DescribeConnectionInput{Name: aws.String("api")}); code(err) != "ResourceNotFoundException" {
		t.Errorf("describe deleted connection: %v", err)
	}
}
