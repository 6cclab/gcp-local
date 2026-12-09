package monitoring

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"cloud.google.com/go/logging/apiv2/loggingpb"
	"cloud.google.com/go/monitoring/apiv3/v2/monitoringpb"
	"google.golang.org/genproto/googleapis/api/monitoredres"
	ltype "google.golang.org/genproto/googleapis/logging/type"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

// Alerting: a loop reads each project's alert policies, judges their
// conditions against the stored time series on the injected clock, opens and
// closes incidents, notifies channels and writes what happened to Cloud
// Logging. Cloud Monitoring has no public incidents API, so incidents are
// read from the log and from Incidents.

// alertLogID is the Cloud Logging log that records incidents and
// notifications.
const alertLogID = "gcp-local-alerts"

var incidentMigration = `
CREATE TABLE monitoring_incidents (
	id        TEXT PRIMARY KEY,
	policy    TEXT NOT NULL,
	condition TEXT NOT NULL,
	key       TEXT NOT NULL,
	closed    INTEGER NOT NULL DEFAULT 0, -- 0 while open, else when it closed
	data      TEXT NOT NULL
);
CREATE INDEX monitoring_incidents_closed ON monitoring_incidents (closed);
`

// LogEntries is what log match conditions need from Cloud Logging.
type LogEntries interface {
	ListLogEntries(context.Context, *loggingpb.ListLogEntriesRequest) (*loggingpb.ListLogEntriesResponse, error)
}

// incident is an alert that opened for a condition and, for per-series
// conditions, one set of labels.
type incident struct {
	ID               string
	Policy           string // the policy's name
	PolicyDisplay    string
	Condition        string // the condition's name
	ConditionDisplay string
	Key              string // the series' labels; empty for a whole condition
	Opened           time.Time
	Closed           time.Time
	LastSeen         time.Time
	LastNotified     time.Time
	Summary          string
	MetricType       string
	MetricLabels     map[string]string
	ResourceType     string
	ResourceLabels   map[string]string
	Observed         float64
	Threshold        float64
	LogMatch         bool
	CloseReason      string
}

// keyState is a condition's verdict on one series (or, for a trigger and
// log matches, on the whole condition).
type keyState struct {
	verdict   verdict
	summary   string
	ts        *monitoringpb.TimeSeries
	observed  float64
	threshold float64
}

// condOutcome is what one condition says at one moment.
type condOutcome struct {
	cond     *monitoringpb.AlertPolicy_Condition
	states   map[string]keyState // series without data aren't here
	logMatch bool
	err      error
	// closeVanished: a series without data closes its incident (missing data
	// is INACTIVE); otherwise it stays open until auto_close.
	closeVanished bool
}

// Tick runs one pass: the due uptime checks, then every policy. The loop
// calls it; tests step the clock and call it themselves.
func (s *Service) Tick() {
	s.tickMu.Lock()
	defer s.tickMu.Unlock()
	if s.ctx.Err() != nil {
		return
	}
	now := s.opts.Now()
	for _, sample := range s.samplers {
		s.Record(sample()...)
	}
	projects, _ := gcplocal.ListProjects(s.stateDir)
	for _, p := range projects {
		s.runUptimeChecks(p, now)
		s.evaluate(p, now)
	}
}

func (s *Service) loop() {
	defer s.wg.Done()
	t := time.NewTicker(s.opts.EvalEvery)
	defer t.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-t.C:
			s.Tick()
		}
	}
}

func (s *Service) evaluate(project string, now time.Time) {
	s.mu.Lock()
	policies, err := listLocked(s, project, kindPolicy, "projects/"+project+"/alertPolicies/", func() *monitoringpb.AlertPolicy { return &monitoringpb.AlertPolicy{} })
	channels, _ := listLocked(s, project, kindChannel, "projects/"+project+"/notificationChannels/", func() *monitoringpb.NotificationChannel { return &monitoringpb.NotificationChannel{} })
	snoozes, _ := listLocked(s, project, kindSnooze, "projects/"+project+"/snoozes/", func() *monitoringpb.Snooze { return &monitoringpb.Snooze{} })
	open, err2 := s.loadIncidentsLocked(project, true)
	s.mu.Unlock()
	if err != nil || err2 != nil {
		return
	}
	chans := map[string]*monitoringpb.NotificationChannel{}
	for _, c := range channels {
		chans[c.Name] = c
	}
	byPolicy := map[string][]*incident{}
	for _, inc := range open {
		byPolicy[inc.Policy] = append(byPolicy[inc.Policy], inc)
	}
	known := map[string]bool{}
	for _, p := range policies {
		known[p.Name] = true
		r := &run{s: s, project: project, p: p, chans: chans, now: now, snoozed: snoozedAt(snoozes, p.Name, now)}
		if !p.Enabled.GetValue() {
			for _, inc := range byPolicy[p.Name] {
				r.close(inc, "The alert policy is disabled.")
			}
			continue
		}
		r.evalPolicy(byPolicy[p.Name])
	}
	for name, list := range byPolicy {
		if known[name] {
			continue
		}
		r := &run{s: s, project: project, chans: chans, now: now}
		for _, inc := range list {
			r.close(inc, "The alert policy was deleted.")
		}
	}
	s.mu.Lock()
	if db, err := s.db(project); err == nil {
		db.Exec(`DELETE FROM monitoring_incidents WHERE closed > 0 AND closed < ?`, now.Add(-retention).UnixNano())
	}
	s.mu.Unlock()
}

// snoozedAt is whether a snooze silences the policy's notifications now.
func snoozedAt(snoozes []*monitoringpb.Snooze, policy string, now time.Time) bool {
	for _, z := range snoozes {
		if !contains(z.GetCriteria().GetPolicies(), policy) {
			continue
		}
		if !now.Before(z.Interval.GetStartTime().AsTime()) && now.Before(z.Interval.GetEndTime().AsTime()) {
			return true
		}
	}
	return false
}

// run is one policy's evaluation.
type run struct {
	s       *Service
	project string
	p       *monitoringpb.AlertPolicy
	chans   map[string]*monitoringpb.NotificationChannel
	now     time.Time
	snoozed bool
}

func (r *run) evalPolicy(open []*incident) {
	var outcomes []condOutcome
	names := map[string]bool{}
	for _, c := range r.p.Conditions {
		names[c.Name] = true
		outcomes = append(outcomes, r.s.evalCondition(r.project, r.p, c, r.now))
	}
	for _, inc := range open {
		if !names[inc.Condition] {
			r.close(inc, "The condition was removed from the policy.")
		}
	}
	if len(outcomes) > 1 && r.p.Combiner != monitoringpb.AlertPolicy_OR {
		outcomes = []condOutcome{combineAll(outcomes)}
	}
	for _, o := range outcomes {
		if o.err != nil {
			r.s.warnOnce(r.project, o.cond.Name+o.err.Error(), fmt.Sprintf("Condition %q of %q can't be evaluated: %s", o.cond.DisplayName, r.p.DisplayName, o.err))
		}
		r.reconcile(o, open)
	}
}

// combineAll makes one outcome of a policy whose conditions must all hold
// (AND; AND_WITH_MATCHING_RESOURCE is judged the same way): it opens one
// incident for the policy, named for its first condition.
func combineAll(outcomes []condOutcome) condOutcome {
	out := condOutcome{cond: outcomes[0].cond, states: map[string]keyState{}}
	all, anyHealthy := true, false
	var summaries []string
	for _, o := range outcomes {
		var best *keyState
		for _, st := range o.states {
			st := st
			if st.verdict == violated {
				best = &st
				break
			}
			anyHealthy = anyHealthy || st.verdict == healthy
		}
		if best == nil {
			all = false
			continue
		}
		summaries = append(summaries, best.summary)
		if out.states[""].ts == nil {
			out.states[""] = *best
		}
	}
	switch {
	case all:
		st := out.states[""]
		st.summary = strings.Join(summaries, " ")
		out.states[""] = st
	case anyHealthy:
		out.states[""] = keyState{verdict: healthy}
	default:
		out.states = map[string]keyState{}
	}
	return out
}

func (r *run) reconcile(o condOutcome, open []*incident) {
	byKey := map[string]*incident{}
	for _, inc := range open {
		if inc.Condition == o.cond.Name && inc.Closed.IsZero() {
			byKey[inc.Key] = inc
		}
	}
	keys := make([]string, 0, len(o.states))
	for k := range o.states {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, key := range keys {
		st, inc := o.states[key], byKey[key]
		switch {
		case st.verdict == violated && inc == nil:
			r.open(o, key, st)
		case st.verdict == violated:
			inc.LastSeen = r.now
			inc.Summary = st.summary
			inc.Observed = st.observed
			if o.logMatch && !rateLimited(inc.LastNotified, r.now, r.p.GetAlertStrategy().GetNotificationRateLimit().GetPeriod().AsDuration()) {
				r.notify(inc, false)
			}
			r.s.saveIncident(r.project, inc)
		case st.verdict == healthy && inc != nil:
			r.close(inc, "The condition is no longer met.")
		case st.verdict == pending && inc != nil:
			inc.LastSeen = r.now
			r.s.saveIncident(r.project, inc)
		}
	}
	after := autoCloseAfter(r.p)
	for key, inc := range byKey {
		if _, ok := o.states[key]; ok {
			continue
		}
		switch {
		case o.closeVanished:
			r.close(inc, "The series has no data, and the condition treats missing data as inactive.")
		case r.now.Sub(inc.LastSeen) >= after:
			r.close(inc, fmt.Sprintf("Auto-closed: no data for %s.", after))
		}
	}
}

func (r *run) open(o condOutcome, key string, st keyState) {
	inc := &incident{
		ID: "0." + randomHex(6), Policy: r.p.Name, PolicyDisplay: r.p.DisplayName,
		Condition: o.cond.Name, ConditionDisplay: o.cond.DisplayName, Key: key,
		Opened: r.now, LastSeen: r.now, Summary: st.summary, Observed: st.observed, Threshold: st.threshold, LogMatch: o.logMatch,
	}
	if st.ts != nil {
		inc.MetricType, inc.MetricLabels = st.ts.Metric.GetType(), st.ts.Metric.GetLabels()
		inc.ResourceType, inc.ResourceLabels = st.ts.Resource.GetType(), st.ts.Resource.GetLabels()
	}
	r.s.logEvent(r.project, ltype.LogSeverity_WARNING, "incident_opened", inc, fmt.Sprintf("Incident %s opened for %q: %s", inc.ID, r.p.DisplayName, inc.Summary))
	r.notify(inc, false)
	r.s.saveIncident(r.project, inc)
}

func (r *run) close(inc *incident, reason string) {
	inc.Closed, inc.CloseReason = r.now, reason
	r.s.logEvent(r.project, ltype.LogSeverity_INFO, "incident_closed", inc, fmt.Sprintf("Incident %s closed for %q. %s", inc.ID, inc.PolicyDisplay, reason))
	if r.p != nil && notifyOn(r.p, true, inc.LogMatch) {
		r.notify(inc, true)
	}
	r.s.saveIncident(r.project, inc)
}

// ---- Conditions ----

func (s *Service) evalCondition(project string, p *monitoringpb.AlertPolicy, c *monitoringpb.AlertPolicy_Condition, now time.Time) condOutcome {
	o := condOutcome{cond: c, states: map[string]keyState{}}
	var err error
	switch x := c.Condition.(type) {
	case *monitoringpb.AlertPolicy_Condition_ConditionThreshold:
		err = s.evalThreshold(&o, project, x.ConditionThreshold, now)
	case *monitoringpb.AlertPolicy_Condition_ConditionAbsent:
		err = s.evalAbsent(&o, project, x.ConditionAbsent, now)
	case *monitoringpb.AlertPolicy_Condition_ConditionMatchedLog:
		err = s.evalLogMatch(&o, project, p, x.ConditionMatchedLog, now)
	case *monitoringpb.AlertPolicy_Condition_ConditionMonitoringQueryLanguage:
		err = fmt.Errorf("gcp-local doesn't run Monitoring Query Language conditions. Use a threshold, absence or log match condition")
	case *monitoringpb.AlertPolicy_Condition_ConditionPrometheusQueryLanguage:
		err = s.evalPrometheus(&o, project, x.ConditionPrometheusQueryLanguage, now)
	}
	o.err = err
	if err != nil {
		o.states = map[string]keyState{}
	}
	return o
}

func (s *Service) evalThreshold(o *condOutcome, project string, c *monitoringpb.AlertPolicy_Condition_MetricThreshold, now time.Time) error {
	aggs, period := conditionAggregations(c.Aggregations)
	for _, a := range aggs {
		if _, err := checkAggregation(a); err != nil {
			return fmt.Errorf("%s", status0(err))
		}
	}
	need := windowPoints(c.Duration.AsDuration(), period)
	start := now.Add(-time.Duration(need+1) * period)
	f, err := parseSeriesFilter(c.Filter)
	if err != nil {
		return err
	}
	end := now
	if sloSelector.MatchString(c.Filter) {
		end = now.Truncate(period)
	}
	queryAggs := aggs
	if c.GetForecastOptions() != nil && len(c.Aggregations) == 0 && !sloSelector.MatchString(c.Filter) {
		queryAggs = nil
	}
	series, err := s.query(project, c.Filter, f, queryAggs, start, end)
	if err != nil {
		return err
	}
	if c.DenominatorFilter != "" {
		daggs := c.DenominatorAggregations
		if len(daggs) == 0 {
			daggs = c.Aggregations
		}
		daggs, _ = conditionAggregations(daggs)
		df, err := parseSeriesFilter(c.DenominatorFilter)
		if err != nil {
			return err
		}
		dens, err := s.query(project, c.DenominatorFilter, df, daggs, start, now)
		if err != nil {
			return err
		}
		byKey := map[string]*monitoringpb.TimeSeries{}
		for _, d := range dens {
			byKey[labelKey(d)] = d
		}
		var ratios []*monitoringpb.TimeSeries
		for _, n := range series {
			if d := byKey[labelKey(n)]; d != nil {
				ratios = append(ratios, divide(n, d))
			}
		}
		series = ratios
	}
	bad := func(v float64) bool { return compareValue(c.Comparison, v, c.ThresholdValue) }
	o.closeVanished = c.EvaluationMissingData == monitoringpb.AlertPolicy_Condition_EVALUATION_MISSING_DATA_INACTIVE
	type result struct {
		ts      *monitoringpb.TimeSeries
		v       verdict
		value   float64
		summary string
	}
	var results []result
	for _, ts := range series {
		smp := toSamples(ts)
		v := judge(smp, now, period, need, bad, c.EvaluationMissingData)
		var latest sample
		for _, x := range smp {
			if x.At.After(latest.At) {
				latest = x
			}
		}
		if forecast := c.GetForecastOptions(); forecast != nil {
			windowDuration := c.Duration.AsDuration()
			if windowDuration <= 0 {
				windowDuration = period
			}
			cutoff := now.Add(-windowDuration)
			window := make([]sample, 0, len(smp))
			for _, point := range smp {
				if !point.At.Before(cutoff) {
					window = append(window, point)
				}
			}
			value, ok := linearForecast(window, now, forecast.ForecastHorizon.AsDuration())
			v = noData
			if ok {
				v = healthy
				if bad(value) {
					v = violated
				}
				latest = sample{At: now, Value: value}
			}
		}
		if v == noData {
			continue
		}
		results = append(results, result{ts, v, latest.Value, describe(o.cond.DisplayName, ts, c.Comparison, c.ThresholdValue, latest.Value)})
	}
	if c.Trigger.GetType() == nil {
		for _, r := range results {
			o.states[labelKey(r.ts)] = keyState{r.v, r.summary, r.ts, r.value, c.ThresholdValue}
		}
		return nil
	}
	o.setTriggered(c.Trigger, len(results), func(i int) (verdict, keyState) {
		r := results[i]
		return r.v, keyState{r.v, r.summary, r.ts, r.value, c.ThresholdValue}
	})
	return nil
}

// setTriggered makes a whole-condition state of per-series verdicts when the
// condition has a trigger: violated once enough series violate it.
func (o *condOutcome) setTriggered(t *monitoringpb.AlertPolicy_Condition_Trigger, n int, at func(int) (verdict, keyState)) {
	bad, total, pend := 0, 0, 0
	var first *keyState
	for i := 0; i < n; i++ {
		v, st := at(i)
		switch v {
		case violated:
			bad++
			total++
			if first == nil {
				first = &st
			}
		case healthy:
			total++
		case pending:
			pend++
		}
	}
	switch {
	case triggered(bad, total, t):
		st := *first
		st.summary = fmt.Sprintf("%d of %d series violate the condition. %s", bad, total, st.summary)
		o.states[""] = st
	case total > 0:
		o.states[""] = keyState{verdict: healthy}
	case pend > 0:
		o.states[""] = keyState{verdict: pending}
	}
}

// absentLookback is how far back an absence condition looks for a series
// that has stopped reporting.
const absentLookback = 24 * time.Hour

func (s *Service) evalAbsent(o *condOutcome, project string, c *monitoringpb.AlertPolicy_Condition_MetricAbsence, now time.Time) error {
	f, err := parseSeriesFilter(c.Filter)
	if err != nil {
		return err
	}
	d := c.Duration.AsDuration()
	series, err := s.query(project, c.Filter, f, nil, now.Add(-absentLookback-d), now)
	if err != nil {
		return err
	}
	type result struct {
		ts *monitoringpb.TimeSeries
		v  verdict
	}
	var results []result
	for _, ts := range series {
		if len(ts.Points) == 0 {
			continue
		}
		v := violated
		for _, p := range ts.Points {
			if p.Interval.EndTime.AsTime().After(now.Add(-d)) {
				v = healthy
				break
			}
		}
		results = append(results, result{ts, v})
	}
	state := func(r result) keyState {
		return keyState{r.v, fmt.Sprintf("%s has reported no data for %s. (%s)", o.cond.DisplayName, d, seriesLabel(r.ts)), r.ts, 0, 0}
	}
	if c.Trigger.GetType() == nil {
		for _, r := range results {
			o.states[labelKey(r.ts)] = state(r)
		}
		return nil
	}
	o.setTriggered(c.Trigger, len(results), func(i int) (verdict, keyState) { return results[i].v, state(results[i]) })
	return nil
}

// logRead is how far a log match condition has read.
type logRead struct {
	since time.Time
	seen  map[string]bool // entries stamped at since that were counted
}

// logSinceStart is how far back a log match condition looks the first time
// it's evaluated, if its policy is older.
const logSinceStart = 5 * time.Minute

func (s *Service) evalLogMatch(o *condOutcome, project string, p *monitoringpb.AlertPolicy, c *monitoringpb.AlertPolicy_Condition_LogMatch, now time.Time) error {
	o.logMatch = true
	if s.opts.Entries == nil {
		return fmt.Errorf("Cloud Logging isn't running, so log entries can't be matched")
	}
	st, ok := s.logRead[o.cond.Name]
	if !ok {
		st = &logRead{since: p.GetCreationRecord().GetMutateTime().AsTime()}
		if st.since.Before(now.Add(-logSinceStart)) {
			st.since = now
		}
	}
	resp, err := s.opts.Entries.ListLogEntries(context.Background(), &loggingpb.ListLogEntriesRequest{
		ResourceNames: []string{"projects/" + project}, Filter: "(" + c.Filter + ")", OrderBy: "timestamp desc", PageSize: 1000})
	if err != nil {
		return err
	}
	// Entries stamped exactly when the last pass ended may have been counted
	// then, or may have arrived just after: the ones seen aren't counted twice.
	next := &logRead{since: now, seen: map[string]bool{}}
	s.logRead[o.cond.Name] = next
	n := 0
	var first *loggingpb.LogEntry
	for _, e := range resp.Entries {
		at, id := e.Timestamp.AsTime(), e.LogName+"\x00"+e.InsertId
		if at.Before(st.since) || at.After(now) || strings.HasSuffix(e.LogName, "/logs/"+alertLogID) {
			continue
		}
		if at.Equal(now) {
			next.seen[id] = true
		}
		if at.Equal(st.since) && st.seen[id] {
			continue
		}
		if first == nil {
			first = e
		}
		n++
	}
	if n == 0 {
		return nil
	}
	text := first.GetTextPayload()
	if text == "" && first.GetJsonPayload() != nil {
		b, _ := json.Marshal(first.GetJsonPayload().AsMap())
		text = string(b)
	}
	if len(text) > 200 {
		text = text[:200] + "..."
	}
	o.states[""] = keyState{verdict: violated, summary: fmt.Sprintf("%d log entries matched %q. The latest: %s", n, o.cond.DisplayName, text),
		ts: &monitoringpb.TimeSeries{Resource: first.Resource}}
	return nil
}

// status0 is an error's message without its gRPC code.
func status0(err error) string {
	s := err.Error()
	if i := strings.Index(s, "desc = "); i >= 0 {
		return s[i+len("desc = "):]
	}
	return s
}

// ---- Incident storage and records ----

func (s *Service) loadIncidentsLocked(project string, openOnly bool) ([]*incident, error) {
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	q := `SELECT data FROM monitoring_incidents`
	if openOnly {
		q += ` WHERE closed = 0`
	}
	rows, err := db.Query(q + ` ORDER BY rowid`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*incident
	for rows.Next() {
		var data string
		rows.Scan(&data)
		inc := &incident{}
		if json.Unmarshal([]byte(data), inc) == nil {
			out = append(out, inc)
		}
	}
	return out, nil
}

func (s *Service) saveIncident(project string, inc *incident) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return
	}
	data, _ := json.Marshal(inc)
	var closed int64
	if !inc.Closed.IsZero() {
		closed = inc.Closed.UnixNano()
	}
	db.Exec(`INSERT INTO monitoring_incidents (id, policy, condition, key, closed, data) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (id) DO UPDATE SET closed = excluded.closed, data = excluded.data`,
		inc.ID, inc.Policy, inc.Condition, inc.Key, closed, string(data))
}

// logEvent writes what happened to Cloud Logging.
func (s *Service) logEvent(project string, sev ltype.LogSeverity, event string, inc *incident, message string) {
	if s.opts.LogWriter == nil {
		return
	}
	fields := map[string]any{"event": event, "message": message}
	if inc != nil {
		fields["incident_id"] = inc.ID
		fields["policy"] = inc.PolicyDisplay
		fields["condition"] = inc.ConditionDisplay
		fields["state"] = map[bool]string{true: "open", false: "closed"}[inc.Closed.IsZero()]
	}
	st, err := structpb.NewStruct(fields)
	if err != nil {
		return
	}
	s.opts.LogWriter.Write(&loggingpb.LogEntry{
		LogName:   "projects/" + project + "/logs/" + alertLogID,
		Timestamp: timestamppb.New(s.opts.Now()),
		Severity:  sev,
		Resource:  &monitoredres.MonitoredResource{Type: "global", Labels: map[string]string{"project_id": project}},
		Payload:   &loggingpb.LogEntry_JsonPayload{JsonPayload: st},
	})
}

// warnOnce logs a problem with a condition or check the first time it's
// seen, not on every pass.
func (s *Service) warnOnce(project, key, message string) {
	s.warnMu.Lock()
	found := s.warned[project+"\x00"+key]
	s.warned[project+"\x00"+key] = true
	s.warnMu.Unlock()
	if found {
		return
	}
	s.logEvent(project, ltype.LogSeverity_ERROR, "evaluation_failed", nil, message)
}

// Incident is an alert, for the console.
type Incident struct {
	ID, Policy, Condition, State, Summary string
	PolicyName                            string    // projects/P/alertPolicies/ID
	Opened, Closed                        time.Time // Closed is zero while open
}

// Incidents lists a project's incidents, the open ones first and then the
// closed ones, newest first.
func (s *Service) Incidents(project string, limit int) []Incident {
	s.mu.Lock()
	all, err := s.loadIncidentsLocked(project, false)
	s.mu.Unlock()
	if err != nil {
		return nil
	}
	sort.SliceStable(all, func(i, j int) bool {
		a, b := all[i], all[j]
		if a.Closed.IsZero() != b.Closed.IsZero() {
			return a.Closed.IsZero()
		}
		return a.Opened.After(b.Opened)
	})
	var out []Incident
	for _, inc := range all {
		if limit > 0 && len(out) >= limit {
			break
		}
		state := "closed"
		if inc.Closed.IsZero() {
			state = "open"
		}
		out = append(out, Incident{ID: inc.ID, Policy: inc.PolicyDisplay, PolicyName: inc.Policy, Condition: inc.ConditionDisplay, State: state, Summary: inc.Summary, Opened: inc.Opened, Closed: inc.Closed})
	}
	return out
}

// OpenIncidents counts a project's open incidents.
func (s *Service) OpenIncidents(project string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	open, err := s.loadIncidentsLocked(project, true)
	if err != nil {
		return 0
	}
	return len(open)
}
