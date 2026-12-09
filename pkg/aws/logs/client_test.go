package logs_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	cwl "github.com/aws/aws-sdk-go-v2/service/cloudwatchlogs"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatchlogs/types"
	"github.com/aws/smithy-go"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/awstest"
	"github.com/6cclab/stackyard/pkg/aws/logs"
)

type sent struct {
	arn string
	msg awslocal.Message
}

type recorder struct {
	mu   sync.Mutex
	sent []sent
}

func (r *recorder) Receive(_ context.Context, arn string, m awslocal.Message) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sent = append(r.sent, sent{arn, m})
	return nil
}

func (r *recorder) all() []sent {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]sent(nil), r.sent...)
}

type env struct {
	*logs.Service
	c     *cwl.Client
	clock *awstest.Clock
	rec   *recorder
}

func start(t *testing.T) env {
	t.Helper()
	st := awstest.New(t)
	clock := awstest.NewClock()
	targets := awslocal.NewTargets()
	rec := &recorder{}
	targets.Register("lambda", rec)
	targets.Register("firehose", rec)
	svc := logs.Open(st.StateDir, targets, clock.Now)
	t.Cleanup(func() { svc.Close() })
	st.Edge.Handle("logs", svc.Handler(), logs.TargetPrefix)
	return env{svc, cwl.NewFromConfig(st.Config()), clock, rec}
}

func code(err error) string {
	var ae smithy.APIError
	if errors.As(err, &ae) {
		return ae.ErrorCode()
	}
	return ""
}

func ms(clock *awstest.Clock, d time.Duration) int64 { return clock.Now().Add(d).UnixMilli() }

func mustGroupAndStream(t *testing.T, e env, group, stream string) {
	t.Helper()
	ctx := context.Background()
	if _, err := e.c.CreateLogGroup(ctx, &cwl.CreateLogGroupInput{LogGroupName: aws.String(group)}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.c.CreateLogStream(ctx, &cwl.CreateLogStreamInput{LogGroupName: aws.String(group), LogStreamName: aws.String(stream)}); err != nil {
		t.Fatal(err)
	}
}

func put(t *testing.T, e env, group, stream string, events ...types.InputLogEvent) *cwl.PutLogEventsOutput {
	t.Helper()
	out, err := e.c.PutLogEvents(context.Background(), &cwl.PutLogEventsInput{LogGroupName: aws.String(group), LogStreamName: aws.String(stream), LogEvents: events})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func ev(ts int64, msg string) types.InputLogEvent {
	return types.InputLogEvent{Timestamp: aws.Int64(ts), Message: aws.String(msg)}
}

func TestGroupLifecycle(t *testing.T) {
	e := start(t)
	ctx := context.Background()
	for _, name := range []string{"/app/web", "/app/worker", "/other"} {
		in := &cwl.CreateLogGroupInput{LogGroupName: aws.String(name), Tags: map[string]string{"env": "dev"}}
		if _, err := e.c.CreateLogGroup(ctx, in); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := e.c.CreateLogGroup(ctx, &cwl.CreateLogGroupInput{LogGroupName: aws.String("/app/web")}); code(err) != "ResourceAlreadyExistsException" {
		t.Errorf("duplicate group: %v", err)
	}
	if _, err := e.c.CreateLogGroup(ctx, &cwl.CreateLogGroupInput{LogGroupName: aws.String("bad name")}); code(err) != "InvalidParameterException" {
		t.Errorf("bad name: %v", err)
	}

	got, err := e.c.DescribeLogGroups(ctx, &cwl.DescribeLogGroupsInput{LogGroupNamePrefix: aws.String("/app")})
	if err != nil || len(got.LogGroups) != 2 {
		t.Fatalf("prefix: %v %+v", err, got)
	}
	g := got.LogGroups[0]
	if aws.ToString(g.LogGroupName) != "/app/web" || aws.ToString(g.Arn) != "arn:aws:logs:us-east-1:000000000000:log-group:/app/web:*" ||
		aws.ToString(g.LogGroupArn) != "arn:aws:logs:us-east-1:000000000000:log-group:/app/web" || g.LogGroupClass != types.LogGroupClassStandard {
		t.Errorf("group = %+v", g)
	}
	got, err = e.c.DescribeLogGroups(ctx, &cwl.DescribeLogGroupsInput{LogGroupNamePattern: aws.String("WORK")})
	if err != nil || len(got.LogGroups) != 1 || aws.ToString(got.LogGroups[0].LogGroupName) != "/app/worker" {
		t.Errorf("pattern: %v %+v", err, got)
	}
	if _, err := e.c.DescribeLogGroups(ctx, &cwl.DescribeLogGroupsInput{LogGroupNamePrefix: aws.String("/"), LogGroupNamePattern: aws.String("x")}); code(err) != "InvalidParameterException" {
		t.Errorf("prefix and pattern together: %v", err)
	}

	var names []string
	pager := cwl.NewDescribeLogGroupsPaginator(e.c, &cwl.DescribeLogGroupsInput{Limit: aws.Int32(2)})
	pages := 0
	for pager.HasMorePages() {
		p, err := pager.NextPage(ctx)
		if err != nil {
			t.Fatal(err)
		}
		pages++
		for _, g := range p.LogGroups {
			names = append(names, aws.ToString(g.LogGroupName))
		}
	}
	if pages != 2 || len(names) != 3 || names[2] != "/other" {
		t.Errorf("paged %d pages: %v", pages, names)
	}

	// retention, tags (both APIs)
	if _, err := e.c.PutRetentionPolicy(ctx, &cwl.PutRetentionPolicyInput{LogGroupName: aws.String("/app/web"), RetentionInDays: aws.Int32(8)}); code(err) != "InvalidParameterException" {
		t.Errorf("retention 8 days: %v", err)
	}
	if _, err := e.c.PutRetentionPolicy(ctx, &cwl.PutRetentionPolicyInput{LogGroupName: aws.String("/app/web"), RetentionInDays: aws.Int32(14)}); err != nil {
		t.Fatal(err)
	}
	got, _ = e.c.DescribeLogGroups(ctx, &cwl.DescribeLogGroupsInput{LogGroupNamePrefix: aws.String("/app/web")})
	if aws.ToInt32(got.LogGroups[0].RetentionInDays) != 14 {
		t.Errorf("retention = %v", got.LogGroups[0].RetentionInDays)
	}
	if _, err := e.c.DeleteRetentionPolicy(ctx, &cwl.DeleteRetentionPolicyInput{LogGroupName: aws.String("/app/web")}); err != nil {
		t.Fatal(err)
	}
	got, _ = e.c.DescribeLogGroups(ctx, &cwl.DescribeLogGroupsInput{LogGroupNamePrefix: aws.String("/app/web")})
	if got.LogGroups[0].RetentionInDays != nil {
		t.Errorf("retention after delete = %v", got.LogGroups[0].RetentionInDays)
	}

	arn := "arn:aws:logs:us-east-1:000000000000:log-group:/app/web"
	if _, err := e.c.TagResource(ctx, &cwl.TagResourceInput{ResourceArn: aws.String(arn + ":*"), Tags: map[string]string{"team": "core"}}); err != nil {
		t.Fatal(err)
	}
	tags, err := e.c.ListTagsForResource(ctx, &cwl.ListTagsForResourceInput{ResourceArn: aws.String(arn)})
	if err != nil || len(tags.Tags) != 2 || tags.Tags["team"] != "core" {
		t.Errorf("tags = %v (%v)", tags, err)
	}
	if _, err := e.c.UntagResource(ctx, &cwl.UntagResourceInput{ResourceArn: aws.String(arn), TagKeys: []string{"env"}}); err != nil {
		t.Fatal(err)
	}
	old, err := e.c.ListTagsLogGroup(ctx, &cwl.ListTagsLogGroupInput{LogGroupName: aws.String("/app/web")})
	if err != nil || len(old.Tags) != 1 || old.Tags["team"] != "core" {
		t.Errorf("old tags = %v (%v)", old, err)
	}
	e.c.TagLogGroup(ctx, &cwl.TagLogGroupInput{LogGroupName: aws.String("/app/web"), Tags: map[string]string{"a": "b"}})
	e.c.UntagLogGroup(ctx, &cwl.UntagLogGroupInput{LogGroupName: aws.String("/app/web"), Tags: []string{"team"}})
	old, _ = e.c.ListTagsLogGroup(ctx, &cwl.ListTagsLogGroupInput{LogGroupName: aws.String("/app/web")})
	if len(old.Tags) != 1 || old.Tags["a"] != "b" {
		t.Errorf("old tags after tag/untag = %v", old.Tags)
	}

	if _, err := e.c.DeleteLogGroup(ctx, &cwl.DeleteLogGroupInput{LogGroupName: aws.String("/app/web")}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.c.DeleteLogGroup(ctx, &cwl.DeleteLogGroupInput{LogGroupName: aws.String("/app/web")}); code(err) != "ResourceNotFoundException" {
		t.Errorf("delete twice: %v", err)
	}
}

func TestStreams(t *testing.T) {
	e := start(t)
	ctx := context.Background()
	mustGroupAndStream(t, e, "g", "b-stream")
	for _, n := range []string{"a-stream", "c-stream"} {
		if _, err := e.c.CreateLogStream(ctx, &cwl.CreateLogStreamInput{LogGroupName: aws.String("g"), LogStreamName: aws.String(n)}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := e.c.CreateLogStream(ctx, &cwl.CreateLogStreamInput{LogGroupName: aws.String("g"), LogStreamName: aws.String("a-stream")}); code(err) != "ResourceAlreadyExistsException" {
		t.Errorf("duplicate stream: %v", err)
	}
	if _, err := e.c.CreateLogStream(ctx, &cwl.CreateLogStreamInput{LogGroupName: aws.String("nope"), LogStreamName: aws.String("x")}); code(err) != "ResourceNotFoundException" {
		t.Errorf("stream in missing group: %v", err)
	}

	names := func(in *cwl.DescribeLogStreamsInput) []string {
		in.LogGroupName = aws.String("g")
		out, err := e.c.DescribeLogStreams(ctx, in)
		if err != nil {
			t.Fatal(err)
		}
		var n []string
		for _, s := range out.LogStreams {
			n = append(n, aws.ToString(s.LogStreamName))
		}
		return n
	}
	eq := func(got []string, want ...string) {
		t.Helper()
		if len(got) != len(want) {
			t.Fatalf("got %v, want %v", got, want)
		}
		for i := range got {
			if got[i] != want[i] {
				t.Fatalf("got %v, want %v", got, want)
			}
		}
	}
	eq(names(&cwl.DescribeLogStreamsInput{}), "a-stream", "b-stream", "c-stream")
	eq(names(&cwl.DescribeLogStreamsInput{Descending: aws.Bool(true)}), "c-stream", "b-stream", "a-stream")
	eq(names(&cwl.DescribeLogStreamsInput{LogStreamNamePrefix: aws.String("b")}), "b-stream")

	put(t, e, "g", "c-stream", ev(ms(e.clock, -time.Hour), "old"))
	put(t, e, "g", "a-stream", ev(ms(e.clock, -time.Minute), "new"))
	eq(names(&cwl.DescribeLogStreamsInput{OrderBy: types.OrderByLastEventTime}), "b-stream", "c-stream", "a-stream")
	eq(names(&cwl.DescribeLogStreamsInput{OrderBy: types.OrderByLastEventTime, Descending: aws.Bool(true)}), "a-stream", "c-stream", "b-stream")
	if _, err := e.c.DescribeLogStreams(ctx, &cwl.DescribeLogStreamsInput{LogGroupName: aws.String("g"), OrderBy: types.OrderByLastEventTime, LogStreamNamePrefix: aws.String("a")}); code(err) != "InvalidParameterException" {
		t.Errorf("order by time with prefix: %v", err)
	}

	out, err := e.c.DescribeLogStreams(ctx, &cwl.DescribeLogStreamsInput{LogGroupName: aws.String("g"), LogStreamNamePrefix: aws.String("a"), Limit: aws.Int32(1)})
	if err != nil || len(out.LogStreams) != 1 {
		t.Fatal(err)
	}
	s := out.LogStreams[0]
	if aws.ToInt64(s.LastEventTimestamp) != ms(e.clock, -time.Minute) || aws.ToInt64(s.LastIngestionTime) != ms(e.clock, 0) || aws.ToInt64(s.StoredBytes) == 0 {
		t.Errorf("stream stats = %+v", s)
	}

	pager := cwl.NewDescribeLogStreamsPaginator(e.c, &cwl.DescribeLogStreamsInput{LogGroupName: aws.String("g"), Limit: aws.Int32(2)})
	total := 0
	for pager.HasMorePages() {
		p, err := pager.NextPage(ctx)
		if err != nil {
			t.Fatal(err)
		}
		total += len(p.LogStreams)
	}
	if total != 3 {
		t.Errorf("paged streams = %d", total)
	}

	if _, err := e.c.DeleteLogStream(ctx, &cwl.DeleteLogStreamInput{LogGroupName: aws.String("g"), LogStreamName: aws.String("c-stream")}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.c.GetLogEvents(ctx, &cwl.GetLogEventsInput{LogGroupName: aws.String("g"), LogStreamName: aws.String("c-stream")}); code(err) != "ResourceNotFoundException" {
		t.Errorf("events of a deleted stream: %v", err)
	}
}

func TestPutAndGetLogEvents(t *testing.T) {
	e := start(t)
	ctx := context.Background()
	mustGroupAndStream(t, e, "g", "s")
	base := ms(e.clock, -time.Hour)
	var events []types.InputLogEvent
	for i := range 5 {
		events = append(events, ev(base+int64(i)*1000, "line "+string(rune('0'+i))))
	}
	out := put(t, e, "g", "s", events...)
	if out.RejectedLogEventsInfo != nil || aws.ToString(out.NextSequenceToken) == "" {
		t.Errorf("put = %+v", out)
	}
	// A sequence token is not required, and the stale one isn't checked.
	if _, err := e.c.PutLogEvents(ctx, &cwl.PutLogEventsInput{LogGroupName: aws.String("g"), LogStreamName: aws.String("s"),
		LogEvents: []types.InputLogEvent{ev(base+5000, "line 5")}, SequenceToken: aws.String("stale")}); err != nil {
		t.Errorf("put with a stale token: %v", err)
	}

	msgs := func(o *cwl.GetLogEventsOutput) []string {
		var m []string
		for _, e := range o.Events {
			m = append(m, aws.ToString(e.Message))
		}
		return m
	}
	// Without startFromHead, you get the newest events, oldest first.
	got, err := e.c.GetLogEvents(ctx, &cwl.GetLogEventsInput{LogGroupName: aws.String("g"), LogStreamName: aws.String("s"), Limit: aws.Int32(2)})
	if err != nil {
		t.Fatal(err)
	}
	if m := msgs(got); len(m) != 2 || m[0] != "line 4" || m[1] != "line 5" {
		t.Errorf("newest = %v", m)
	}
	// Backward from there.
	back, err := e.c.GetLogEvents(ctx, &cwl.GetLogEventsInput{LogGroupName: aws.String("g"), LogStreamName: aws.String("s"), Limit: aws.Int32(2), NextToken: got.NextBackwardToken})
	if err != nil {
		t.Fatal(err)
	}
	if m := msgs(back); len(m) != 2 || m[0] != "line 2" || m[1] != "line 3" {
		t.Errorf("backward = %v", m)
	}
	// Forward from the start, to the end, then the token repeats.
	head, err := e.c.GetLogEvents(ctx, &cwl.GetLogEventsInput{LogGroupName: aws.String("g"), LogStreamName: aws.String("s"), Limit: aws.Int32(4), StartFromHead: aws.Bool(true)})
	if err != nil {
		t.Fatal(err)
	}
	if m := msgs(head); len(m) != 4 || m[0] != "line 0" || m[3] != "line 3" {
		t.Errorf("from head = %v", m)
	}
	rest, _ := e.c.GetLogEvents(ctx, &cwl.GetLogEventsInput{LogGroupName: aws.String("g"), LogStreamName: aws.String("s"), NextToken: head.NextForwardToken})
	if m := msgs(rest); len(m) != 2 || m[0] != "line 4" {
		t.Errorf("rest = %v", m)
	}
	end, _ := e.c.GetLogEvents(ctx, &cwl.GetLogEventsInput{LogGroupName: aws.String("g"), LogStreamName: aws.String("s"), NextToken: rest.NextForwardToken})
	if len(end.Events) != 0 || aws.ToString(end.NextForwardToken) != aws.ToString(rest.NextForwardToken) {
		t.Errorf("at the end: %d events, token %q then %q", len(end.Events), aws.ToString(rest.NextForwardToken), aws.ToString(end.NextForwardToken))
	}
	// New events show up after the end token.
	put(t, e, "g", "s", ev(base+6000, "line 6"))
	more, _ := e.c.GetLogEvents(ctx, &cwl.GetLogEventsInput{LogGroupName: aws.String("g"), LogStreamName: aws.String("s"), NextToken: end.NextForwardToken})
	if m := msgs(more); len(m) != 1 || m[0] != "line 6" {
		t.Errorf("after the end token = %v", m)
	}
	// Time range: start inclusive, end exclusive.
	ranged, _ := e.c.GetLogEvents(ctx, &cwl.GetLogEventsInput{LogGroupName: aws.String("g"), LogStreamName: aws.String("s"), StartFromHead: aws.Bool(true),
		StartTime: aws.Int64(base + 1000), EndTime: aws.Int64(base + 3000)})
	if m := msgs(ranged); len(m) != 2 || m[0] != "line 1" || m[1] != "line 2" {
		t.Errorf("range = %v", m)
	}
	// An empty stream.
	if _, err := e.c.CreateLogStream(ctx, &cwl.CreateLogStreamInput{LogGroupName: aws.String("g"), LogStreamName: aws.String("empty")}); err != nil {
		t.Fatal(err)
	}
	none, err := e.c.GetLogEvents(ctx, &cwl.GetLogEventsInput{LogGroupName: aws.String("g"), LogStreamName: aws.String("empty")})
	if err != nil || len(none.Events) != 0 || aws.ToString(none.NextForwardToken) == "" {
		t.Errorf("empty stream: %v %+v", err, none)
	}

	if _, err := e.c.PutLogEvents(ctx, &cwl.PutLogEventsInput{LogGroupName: aws.String("g"), LogStreamName: aws.String("nope"), LogEvents: events[:1]}); code(err) != "ResourceNotFoundException" {
		t.Errorf("put to missing stream: %v", err)
	}
	if _, err := e.c.PutLogEvents(ctx, &cwl.PutLogEventsInput{LogGroupName: aws.String("g"), LogStreamName: aws.String("s"), LogEvents: []types.InputLogEvent{ev(base+9, "b"), ev(base+1, "a")}}); code(err) != "InvalidParameterException" {
		t.Errorf("out of order batch: %v", err)
	}
}

func TestPutLogEventsRejections(t *testing.T) {
	e := start(t)
	ctx := context.Background()
	mustGroupAndStream(t, e, "g", "s")
	if _, err := e.c.PutRetentionPolicy(ctx, &cwl.PutRetentionPolicyInput{LogGroupName: aws.String("g"), RetentionInDays: aws.Int32(3)}); err != nil {
		t.Fatal(err)
	}
	out := put(t, e, "g", "s",
		ev(ms(e.clock, -15*24*time.Hour), "too old"),
		ev(ms(e.clock, -5*24*time.Hour), "expired"),
		ev(ms(e.clock, -time.Hour), "fine 1"),
		ev(ms(e.clock, time.Minute), "fine 2"),
		ev(ms(e.clock, 3*time.Hour), "too new"),
	)
	r := out.RejectedLogEventsInfo
	if r == nil || aws.ToInt32(r.TooOldLogEventEndIndex) != 1 || aws.ToInt32(r.ExpiredLogEventEndIndex) != 2 || aws.ToInt32(r.TooNewLogEventStartIndex) != 4 {
		t.Fatalf("rejected = %+v", r)
	}
	got, _ := e.c.GetLogEvents(ctx, &cwl.GetLogEventsInput{LogGroupName: aws.String("g"), LogStreamName: aws.String("s"), StartFromHead: aws.Bool(true)})
	if len(got.Events) != 2 || aws.ToString(got.Events[0].Message) != "fine 1" || aws.ToString(got.Events[1].Message) != "fine 2" {
		t.Errorf("stored = %+v", got.Events)
	}
}

func TestFilterLogEvents(t *testing.T) {
	e := start(t)
	ctx := context.Background()
	mustGroupAndStream(t, e, "g", "web-1")
	e.c.CreateLogStream(ctx, &cwl.CreateLogStreamInput{LogGroupName: aws.String("g"), LogStreamName: aws.String("web-2")})
	e.c.CreateLogStream(ctx, &cwl.CreateLogStreamInput{LogGroupName: aws.String("g"), LogStreamName: aws.String("job-1")})
	base := ms(e.clock, -time.Hour)
	put(t, e, "g", "web-1", ev(base, "INFO start"), ev(base+2000, `{"level":"error","code":500}`), ev(base+4000, "ERROR disk full"))
	put(t, e, "g", "web-2", ev(base+1000, "INFO ok"), ev(base+3000, `{"level":"info","code":200}`))
	put(t, e, "g", "job-1", ev(base+500, "ERROR job failed"))

	filter := func(in cwl.FilterLogEventsInput) []string {
		t.Helper()
		in.LogGroupName = aws.String("g")
		var m []string
		pager := cwl.NewFilterLogEventsPaginator(e.c, &in)
		for pager.HasMorePages() {
			p, err := pager.NextPage(ctx)
			if err != nil {
				t.Fatal(err)
			}
			for _, ev := range p.Events {
				m = append(m, aws.ToString(ev.Message))
			}
		}
		return m
	}
	check := func(got []string, want ...string) {
		t.Helper()
		if len(got) != len(want) {
			t.Fatalf("got %q, want %q", got, want)
		}
		for i := range got {
			if got[i] != want[i] {
				t.Fatalf("got %q, want %q", got, want)
			}
		}
	}
	check(filter(cwl.FilterLogEventsInput{FilterPattern: aws.String("ERROR")}), "ERROR job failed", "ERROR disk full")
	check(filter(cwl.FilterLogEventsInput{FilterPattern: aws.String("ERROR"), LogStreamNames: []string{"web-1"}}), "ERROR disk full")
	check(filter(cwl.FilterLogEventsInput{LogStreamNamePrefix: aws.String("web"), FilterPattern: aws.String("?ERROR ?INFO")}), "INFO start", "INFO ok", "ERROR disk full")
	check(filter(cwl.FilterLogEventsInput{FilterPattern: aws.String(`{ $.level = "error" && $.code > 400 }`)}), `{"level":"error","code":500}`)
	check(filter(cwl.FilterLogEventsInput{StartTime: aws.Int64(base + 1000), EndTime: aws.Int64(base + 3000)}), "INFO ok", `{"level":"error","code":500}`, `{"level":"info","code":200}`)
	check(filter(cwl.FilterLogEventsInput{FilterPattern: aws.String("INFO"), Limit: aws.Int32(1)}), "INFO start", "INFO ok")
	if all := filter(cwl.FilterLogEventsInput{Limit: aws.Int32(2)}); len(all) != 6 {
		t.Errorf("paged through %d events, want 6", len(all))
	}
	if _, err := e.c.FilterLogEvents(ctx, &cwl.FilterLogEventsInput{LogGroupName: aws.String("g"), FilterPattern: aws.String(`{ $.a = }`)}); code(err) != "InvalidParameterException" {
		t.Errorf("bad pattern: %v", err)
	}
	if _, err := e.c.FilterLogEvents(ctx, &cwl.FilterLogEventsInput{LogGroupName: aws.String("nope")}); code(err) != "ResourceNotFoundException" {
		t.Errorf("missing group: %v", err)
	}
}

func TestRetentionIsEnforcedOnTheClock(t *testing.T) {
	e := start(t)
	ctx := context.Background()
	mustGroupAndStream(t, e, "kept", "s")
	mustGroupAndStream(t, e, "short", "s")
	e.c.PutRetentionPolicy(ctx, &cwl.PutRetentionPolicyInput{LogGroupName: aws.String("short"), RetentionInDays: aws.Int32(1)})
	for _, g := range []string{"kept", "short"} {
		put(t, e, g, "s", ev(ms(e.clock, -time.Minute), "x"))
	}
	count := func(g string) int {
		out, err := e.c.GetLogEvents(ctx, &cwl.GetLogEventsInput{LogGroupName: aws.String(g), LogStreamName: aws.String("s"), StartFromHead: aws.Bool(true)})
		if err != nil {
			t.Fatal(err)
		}
		return len(out.Events)
	}
	e.Tick(ctx)
	if count("short") != 1 {
		t.Fatal("event deleted before it expired")
	}
	e.clock.Advance(23 * time.Hour)
	e.Tick(ctx)
	if count("short") != 1 {
		t.Fatal("event deleted 23 hours into a 1 day retention")
	}
	e.clock.Advance(2 * time.Hour)
	e.Tick(ctx)
	if count("short") != 0 || count("kept") != 1 {
		t.Errorf("after the retention: short has %d, kept has %d", count("short"), count("kept"))
	}
}

func TestSubscriptionFiltersDeliver(t *testing.T) {
	e := start(t)
	ctx := context.Background()
	mustGroupAndStream(t, e, "g", "s")
	lambda := "arn:aws:lambda:us-east-1:000000000000:function:ship"
	stream := "arn:aws:firehose:us-east-1:000000000000:deliverystream/logs"
	if _, err := e.c.PutSubscriptionFilter(ctx, &cwl.PutSubscriptionFilterInput{LogGroupName: aws.String("g"), FilterName: aws.String("errors"), FilterPattern: aws.String("ERROR"), DestinationArn: aws.String(lambda)}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.c.PutSubscriptionFilter(ctx, &cwl.PutSubscriptionFilterInput{LogGroupName: aws.String("g"), FilterName: aws.String("all"), FilterPattern: aws.String(""), DestinationArn: aws.String(stream)}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.c.PutSubscriptionFilter(ctx, &cwl.PutSubscriptionFilterInput{LogGroupName: aws.String("g"), FilterName: aws.String("third"), FilterPattern: aws.String(""), DestinationArn: aws.String(stream)}); code(err) != "LimitExceededException" {
		t.Errorf("third filter: %v", err)
	}
	if _, err := e.c.PutSubscriptionFilter(ctx, &cwl.PutSubscriptionFilterInput{LogGroupName: aws.String("g"), FilterName: aws.String("all"), FilterPattern: aws.String(""), DestinationArn: aws.String("arn:aws:sqs:us-east-1:000000000000:q")}); code(err) != "InvalidParameterException" {
		t.Errorf("sqs destination: %v", err)
	}
	desc, err := e.c.DescribeSubscriptionFilters(ctx, &cwl.DescribeSubscriptionFiltersInput{LogGroupName: aws.String("g")})
	if err != nil || len(desc.SubscriptionFilters) != 2 || desc.SubscriptionFilters[0].Distribution != types.DistributionByLogStream {
		t.Fatalf("describe: %v %+v", err, desc)
	}

	base := ms(e.clock, -time.Minute)
	put(t, e, "g", "s", ev(base, "INFO fine"), ev(base+1, "ERROR bad"))

	got := e.rec.all()
	if len(got) != 2 {
		t.Fatalf("deliveries = %d, want 2", len(got))
	}
	unzip := func(b []byte) map[string]any {
		t.Helper()
		zr, err := gzip.NewReader(bytes.NewReader(b))
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(zr)
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	for _, d := range got {
		switch d.arn {
		case lambda:
			var wrapper struct{ Awslogs struct{ Data string } }
			if err := json.Unmarshal(d.msg.Body, &wrapper); err != nil {
				t.Fatal(err)
			}
			zipped, err := base64.StdEncoding.DecodeString(wrapper.Awslogs.Data)
			if err != nil {
				t.Fatal(err)
			}
			p := unzip(zipped)
			evs := p["logEvents"].([]any)
			if p["messageType"] != "DATA_MESSAGE" || p["owner"] != "000000000000" || p["logGroup"] != "g" || p["logStream"] != "s" || len(evs) != 1 ||
				evs[0].(map[string]any)["message"] != "ERROR bad" || p["subscriptionFilters"].([]any)[0] != "errors" {
				t.Errorf("lambda payload = %v", p)
			}
		case stream:
			p := unzip(d.msg.Body)
			if len(p["logEvents"].([]any)) != 2 || p["subscriptionFilters"].([]any)[0] != "all" {
				t.Errorf("firehose payload = %v", p)
			}
		default:
			t.Errorf("delivered to %s", d.arn)
		}
	}

	if _, err := e.c.DeleteSubscriptionFilter(ctx, &cwl.DeleteSubscriptionFilterInput{LogGroupName: aws.String("g"), FilterName: aws.String("errors")}); err != nil {
		t.Fatal(err)
	}
	put(t, e, "g", "s", ev(base+2, "ERROR again"))
	if n := len(e.rec.all()); n != 3 {
		t.Errorf("deliveries after deleting a filter = %d, want 3", n)
	}
	if _, err := e.c.DeleteSubscriptionFilter(ctx, &cwl.DeleteSubscriptionFilterInput{LogGroupName: aws.String("g"), FilterName: aws.String("errors")}); code(err) != "ResourceNotFoundException" {
		t.Errorf("delete twice: %v", err)
	}
}

func TestMetricFiltersAndPolicies(t *testing.T) {
	e := start(t)
	ctx := context.Background()
	mustGroupAndStream(t, e, "g", "s")
	_, err := e.c.PutMetricFilter(ctx, &cwl.PutMetricFilterInput{
		LogGroupName: aws.String("g"), FilterName: aws.String("errors"), FilterPattern: aws.String(`{ $.level = "error" }`),
		MetricTransformations: []types.MetricTransformation{{MetricName: aws.String("Errors"), MetricNamespace: aws.String("App"), MetricValue: aws.String("1"), DefaultValue: aws.Float64(0)}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.c.PutMetricFilter(ctx, &cwl.PutMetricFilterInput{LogGroupName: aws.String("g"), FilterName: aws.String("bad"), FilterPattern: aws.String("{ $. = }"),
		MetricTransformations: []types.MetricTransformation{{MetricName: aws.String("M"), MetricNamespace: aws.String("N"), MetricValue: aws.String("1")}}}); code(err) != "InvalidParameterException" {
		t.Errorf("bad pattern: %v", err)
	}
	out, err := e.c.DescribeMetricFilters(ctx, &cwl.DescribeMetricFiltersInput{LogGroupName: aws.String("g"), FilterNamePrefix: aws.String("err")})
	if err != nil || len(out.MetricFilters) != 1 {
		t.Fatalf("describe: %v %+v", err, out)
	}
	f := out.MetricFilters[0]
	if aws.ToString(f.FilterPattern) != `{ $.level = "error" }` || aws.ToString(f.MetricTransformations[0].MetricName) != "Errors" || aws.ToFloat64(f.MetricTransformations[0].DefaultValue) != 0 {
		t.Errorf("filter = %+v", f)
	}
	byMetric, _ := e.c.DescribeMetricFilters(ctx, &cwl.DescribeMetricFiltersInput{MetricName: aws.String("Errors"), MetricNamespace: aws.String("App")})
	if len(byMetric.MetricFilters) != 1 || aws.ToString(byMetric.MetricFilters[0].LogGroupName) != "g" {
		t.Errorf("by metric = %+v", byMetric.MetricFilters)
	}
	groups, _ := e.c.DescribeLogGroups(ctx, &cwl.DescribeLogGroupsInput{})
	if aws.ToInt32(groups.LogGroups[0].MetricFilterCount) != 1 {
		t.Errorf("metric filter count = %v", groups.LogGroups[0].MetricFilterCount)
	}
	if _, err := e.c.DeleteMetricFilter(ctx, &cwl.DeleteMetricFilterInput{LogGroupName: aws.String("g"), FilterName: aws.String("errors")}); err != nil {
		t.Fatal(err)
	}
	out, _ = e.c.DescribeMetricFilters(ctx, &cwl.DescribeMetricFiltersInput{LogGroupName: aws.String("g")})
	if len(out.MetricFilters) != 0 {
		t.Errorf("after delete: %+v", out.MetricFilters)
	}

	doc := `{"Version":"2012-10-17","Statement":[]}`
	put1, err := e.c.PutResourcePolicy(ctx, &cwl.PutResourcePolicyInput{PolicyName: aws.String("route53"), PolicyDocument: aws.String(doc)})
	if err != nil || aws.ToString(put1.ResourcePolicy.PolicyDocument) != doc {
		t.Fatalf("put policy: %v %+v", err, put1)
	}
	if _, err := e.c.PutResourcePolicy(ctx, &cwl.PutResourcePolicyInput{PolicyName: aws.String("route53"), PolicyDocument: aws.String(doc), ExpectedRevisionId: aws.String("stale")}); code(err) != "OperationAbortedException" {
		t.Errorf("stale revision: %v", err)
	}
	pols, err := e.c.DescribeResourcePolicies(ctx, &cwl.DescribeResourcePoliciesInput{})
	if err != nil || len(pols.ResourcePolicies) != 1 || pols.ResourcePolicies[0].PolicyScope != types.PolicyScopeAccount {
		t.Errorf("policies = %v %+v", err, pols)
	}
	if _, err := e.c.DeleteResourcePolicy(ctx, &cwl.DeleteResourcePolicyInput{PolicyName: aws.String("route53")}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.c.DeleteResourcePolicy(ctx, &cwl.DeleteResourcePolicyInput{PolicyName: aws.String("route53")}); code(err) != "ResourceNotFoundException" {
		t.Errorf("delete policy twice: %v", err)
	}
}

func TestInsightsQuery(t *testing.T) {
	e := start(t)
	ctx := context.Background()
	mustGroupAndStream(t, e, "g", "s")
	base := ms(e.clock, -time.Hour)
	put(t, e, "g", "s", ev(base, "INFO start"), ev(base+1000, "ERROR one"), ev(base+2000, "ERROR two"))

	run := func(query string) (*cwl.GetQueryResultsOutput, error) {
		start, err := e.c.StartQuery(ctx, &cwl.StartQueryInput{
			LogGroupName: aws.String("g"), QueryString: aws.String(query),
			StartTime: aws.Int64(e.clock.Now().Add(-2 * time.Hour).Unix()), EndTime: aws.Int64(e.clock.Now().Unix()),
		})
		if err != nil {
			return nil, err
		}
		return e.c.GetQueryResults(ctx, &cwl.GetQueryResultsInput{QueryId: start.QueryId})
	}
	res, err := run("fields @timestamp, @message | filter @message like /ERROR/ | sort @timestamp desc | limit 1")
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != types.QueryStatusComplete || len(res.Results) != 1 || aws.ToString(res.Results[0][1].Value) != "ERROR two" {
		t.Errorf("results = %+v", res)
	}
	if res.Statistics.RecordsScanned != 3 || res.Statistics.RecordsMatched != 2 || res.Statistics.BytesScanned != float64(len("INFO startERROR oneERROR two")) {
		t.Errorf("statistics = %+v", res.Statistics)
	}
	stats, err := run("filter @message like /ERROR/ | stats count(*) by bin(5m)")
	if err != nil {
		t.Fatal(err)
	}
	if len(stats.Results) != 1 || len(stats.Results[0]) != 2 ||
		aws.ToString(stats.Results[0][0].Field) != "bin(5m)" ||
		aws.ToString(stats.Results[0][1].Field) != "count(*)" ||
		aws.ToString(stats.Results[0][1].Value) != "2" ||
		stats.Statistics.RecordsMatched != 2 || stats.Statistics.RecordsScanned != 3 {
		t.Errorf("aggregate results = %+v", stats)
	}
	if _, err := run("fields mystery(@message)"); code(err) != "MalformedQueryException" || !strings.Contains(err.Error(), "mystery") {
		t.Errorf("unknown function: %v", err)
	}
	if _, err := e.c.GetQueryResults(ctx, &cwl.GetQueryResultsInput{QueryId: aws.String("nope")}); code(err) != "ResourceNotFoundException" {
		t.Errorf("unknown query: %v", err)
	}
}

func TestWriteCreatesGroupAndStream(t *testing.T) {
	e := start(t)
	ctx := context.Background()
	now := e.clock.Now()
	if err := e.Write(ctx, awslocal.DefaultAccount, "us-east-1", "/aws/lambda/fn", "2026/12/04/[$LATEST]abc", []logs.Event{
		{Timestamp: now, Message: "START"}, {Timestamp: now.Add(-time.Second), Message: "earlier"}, {Timestamp: now.Add(time.Second), Message: "END"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := e.Write(ctx, awslocal.DefaultAccount, "us-east-1", "/aws/lambda/fn", "2026/12/04/[$LATEST]abc", []logs.Event{{Timestamp: now.Add(2 * time.Second), Message: "again"}}); err != nil {
		t.Fatal(err)
	}
	got, err := e.c.GetLogEvents(ctx, &cwl.GetLogEventsInput{LogGroupName: aws.String("/aws/lambda/fn"), LogStreamName: aws.String("2026/12/04/[$LATEST]abc"), StartFromHead: aws.Bool(true)})
	if err != nil || len(got.Events) != 4 || aws.ToString(got.Events[0].Message) != "earlier" || aws.ToString(got.Events[3].Message) != "again" {
		t.Errorf("events = %v (%v)", got, err)
	}
	// Another region has its own groups.
	if err := e.Write(ctx, awslocal.DefaultAccount, "eu-west-1", "/aws/lambda/fn", "s", []logs.Event{{Timestamp: now, Message: "x"}}); err != nil {
		t.Fatal(err)
	}
	groups, _ := e.c.DescribeLogGroups(ctx, &cwl.DescribeLogGroupsInput{})
	if len(groups.LogGroups) != 1 {
		t.Errorf("us-east-1 groups = %d, want 1", len(groups.LogGroups))
	}
}

func TestInsightsQueryHistory(t *testing.T) {
	e := start(t)
	ctx := context.Background()
	mustGroupAndStream(t, e, "g", "s")
	mustGroupAndStream(t, e, "other", "s")
	startQuery := func(query string, groups ...string) (id string, created int64) {
		t.Helper()
		e.clock.Advance(time.Second)
		created = e.clock.Now().Unix()
		out, err := e.c.StartQuery(ctx, &cwl.StartQueryInput{
			LogGroupNames: groups, QueryString: aws.String(query),
			StartTime: aws.Int64(created - 60), EndTime: aws.Int64(created),
		})
		if err != nil {
			t.Fatal(err)
		}
		return aws.ToString(out.QueryId), created
	}
	first, _ := startQuery("fields @message", "g")
	_, _ = startQuery("fields @log", "other")
	lastQuery := "stats count(*)"
	last, created := startQuery(lastQuery, "other", "g")

	in := &cwl.DescribeQueriesInput{LogGroupName: aws.String("g"), Status: types.QueryStatusComplete, MaxResults: aws.Int32(1)}
	page, err := e.c.DescribeQueries(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Queries) != 1 || page.NextToken == nil {
		t.Fatalf("first page = %+v", page)
	}
	q := page.Queries[0]
	if aws.ToString(q.QueryId) != last || aws.ToString(q.LogGroupName) != "g" ||
		aws.ToString(q.QueryString) != lastQuery || aws.ToInt64(q.CreateTime) != created || q.Status != types.QueryStatusComplete {
		t.Errorf("query metadata = %+v", q)
	}

	in.NextToken = page.NextToken
	page, err = e.c.DescribeQueries(ctx, in)
	if err != nil || len(page.Queries) != 1 || aws.ToString(page.Queries[0].QueryId) != first || page.NextToken != nil {
		t.Fatalf("second page = %+v (%v)", page, err)
	}
	page, err = e.c.DescribeQueries(ctx, &cwl.DescribeQueriesInput{Status: types.QueryStatusRunning})
	if err != nil || len(page.Queries) != 0 {
		t.Errorf("running queries = %+v (%v)", page, err)
	}
	page, err = e.c.DescribeQueries(ctx, &cwl.DescribeQueriesInput{}, func(o *cwl.Options) { o.Region = "eu-west-1" })
	if err != nil || len(page.Queries) != 0 {
		t.Errorf("other region queries = %+v (%v)", page, err)
	}
	page, err = e.c.DescribeQueries(ctx, &cwl.DescribeQueriesInput{}, func(o *cwl.Options) {
		o.Credentials = credentials.NewStaticCredentialsProvider("111111111111", "test", "")
	})
	if err != nil || len(page.Queries) != 0 {
		t.Errorf("other account queries = %+v (%v)", page, err)
	}
	if _, err := e.c.DescribeQueries(ctx, &cwl.DescribeQueriesInput{MaxResults: aws.Int32(1001)}); code(err) != "InvalidParameterException" {
		t.Errorf("invalid maxResults: %v", err)
	}
	stopped, err := e.c.StopQuery(ctx, &cwl.StopQueryInput{QueryId: aws.String(last)})
	if err != nil || stopped.Success {
		t.Errorf("stop completed query = %+v (%v)", stopped, err)
	}
	if _, err := e.c.StopQuery(ctx, &cwl.StopQueryInput{QueryId: aws.String("missing")}); code(err) != "ResourceNotFoundException" {
		t.Errorf("stop missing query: %v", err)
	}
	if _, err := e.c.StopQuery(ctx, &cwl.StopQueryInput{QueryId: aws.String(last)}, func(o *cwl.Options) { o.Region = "eu-west-1" }); code(err) != "ResourceNotFoundException" {
		t.Errorf("stop query from another region: %v", err)
	}
}
