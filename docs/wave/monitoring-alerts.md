# Monitoring alerts (wave 2 draft)

## 1. README section draft

### Cloud Monitoring alerting

Alert policies are evaluated, incidents open and close, notification channels are notified and
uptime checks run. Nothing to configure: create policies, channels and checks as you would in Google
Cloud (client libraries or Terraform) and write the metrics they watch with `CreateTimeSeries`.

- **When**: every 10 seconds on gcp-local's clock (`monitoring.EvalEvery`), a pass reads each project's
  policies, judges their conditions, opens and closes incidents and runs the uptime checks that are
  due.
- **Conditions**: `conditionThreshold` (filter, aggregations, comparison, threshold, duration, trigger
  count or percent, `denominatorFilter`, `evaluationMissingData`), `conditionAbsent` and
  `conditionMatchedLog` (with the policy's `notificationRateLimit`). Policies with `OR` open an
  incident per condition and per series (per `group_by_fields` label set); `AND` opens one incident
  for the policy once every condition is violated.
- **Incidents** open when a condition is violated for its whole `duration` and close when it isn't.
  An incident whose series has no data stays open until `alertStrategy.autoClose` (7 days by
  default). A disabled or deleted policy closes its incidents. Open incidents survive a restart.
- **Where to see incidents**: Cloud Monitoring has no public incidents API, so gcp-local writes each
  opening, closing and notification to the Cloud Logging log `gcp-local-alerts`
  (`logName="projects/PROJECT/logs/gcp-local-alerts"`), and the console lists them.
- **Notifications** (on opening, and on closing unless `alertStrategy.notificationPrompts` says
  otherwise; a log match incident only on opening):
  - `webhook_tokenauth` and `webhook_basicauth`: a POST of Google's incident JSON (version 1.2).
  - `pubsub`: the same JSON, published to the channel's topic.
  - `email`, `sms`, `slack`, `pagerduty`, `google_chat`: recorded in the log, not sent.
  - A policy covered by a snooze notifies nobody; the incident still opens.
- **Uptime checks** run on their `period` from gcp-local, against the `host` of their
  `monitored_resource`, the `port` and `path` of the `http_check` (or the `tcp_check` port): status
  codes (`accepted_response_status_codes`, any 2xx by default), content matchers (contains, not
  contains, regex, not regex), basic auth, headers, method and body. Each run writes
  `monitoring.googleapis.com/uptime_check/check_passed` (BOOL) and `request_latency` (distribution,
  ms), so alert policies on them work. Point a check at anything on this machine, such as a Cloud Run
  service or a load balancer port.
- **Not emulated**: MQL (`conditionMonitoringQueryLanguage`) and PromQL
  (`conditionPrometheusQueryLanguage`) conditions are logged as unsupported and never fire; forecast
  conditions; `notificationChannelStrategy`; label extractors on log match conditions;
  absence conditions don't apply their aggregations; aligners and reducers beyond those `ListTimeSeries`
  has; uptime checks of resource groups, JSON path content matchers and SSL certificate checks;
  email, SMS, Slack, PagerDuty and Google Chat delivery.

## 2. BRIEF phase draft (replaces the "Not emulated" line of Phase 17 and adds bullets under Built)

Built (add):
- **Alerting** (`pkg/monitoring/alerting.go`, `alerting_rules.go`): a loop on the injected clock
  (`Options.EvalEvery`, default 10 s; `Tick()` runs one pass, tests step the clock and call it) judges
  every enabled alert policy against the stored series, reading them with the code `ListTimeSeries`
  uses (`Service.query`). Threshold conditions: aggregations (a one-minute NEXT_OLDER when none),
  duration as the number of aligned points that must all violate, `evaluationMissingData`, trigger
  count and percent, `denominatorFilter` ratios. Absence conditions: a series with points in the last
  24 hours and none in the last `duration`. Log match conditions: entries read from Cloud Logging
  since the last pass (never gcp-local's own alert log). `AND` combiners: one incident per policy.
- **Incidents**: opened per condition and series, closed when the condition no longer holds, with
  `alertStrategy.autoClose` for series without data, `notificationPrompts`, `notificationRateLimit`
  for log matches, snoozes; stored in `monitoring_incidents`; written to the Cloud Logging log
  `gcp-local-alerts`; `Service.Incidents` and `Service.OpenIncidents(project)` for the console (`ConfigCounts` is unchanged: the console test matches its JSON).
- **Notifications** (`notify.go`): webhook (token and basic auth) and Pub/Sub channels get Google's
  incident JSON, version 1.2; other channel types are recorded in the log.
- **Uptime checks** (`uptime.go`): HTTP(S) and TCP checks on their period; results in
  `uptime_check/check_passed` and `request_latency`.
- **IaC**: `examples/terraform/monitoring-alerts`: an alert on a custom metric notifying a Pub/Sub
  topic and a webhook, an uptime check and an alert on its failure.

Not emulated (replaces "evaluating anything ..."): SLOs aren't computed; Google's own service metrics;
MQL and PromQL (also in alert conditions: logged as unsupported); metrics scopes; forecast alert
conditions; email, SMS, Slack, PagerDuty and Google Chat delivery (recorded in the log); uptime checks
of resource groups and JSON path matchers.

## 3. Console needs

- Resource collections: nothing new from the discovery doc; incidents have no public API. Add a
  panel "Incidents" to the Monitoring page backed by `monitoring.Service.Incidents(project, limit)`
  (`[]monitoring.Incident{ID, Policy, Condition, State ("open" or "closed"), Summary, Opened, Closed}`,
  open ones first, then closed, newest first) and show `Service.OpenIncidents(project)` as a tile.
- `pkg/console` takes `monitoring.Service` already (`dash.Monitoring`); add `Incidents` to the interface
  it uses.

## 4. User-visible strings added

Log entries in `gcp-local-alerts` (`jsonPayload.message`):
- `Incident %s opened for %q: %s`
- `Incident %s closed for %q. %s`
- `Incident %s: notified the %s channel %q.`
- `Incident %s: the %s channel %q wasn't notified. %s`
- `Incident %s: gcp-local doesn't send %s notifications. It would have notified %q.`
- `Incident %s: a snooze covers %q, so its channels weren't notified.`
- `Condition %q of %q can't be evaluated: %s` with: `gcp-local doesn't run Monitoring Query Language conditions. Use a threshold, absence or log match condition`, `gcp-local doesn't run PromQL conditions. Use a threshold, absence or log match condition`, `Cloud Logging isn't running, so log entries can't be matched`, and the aggregation errors `ListTimeSeries` gives.
- Close reasons: `The condition is no longer met.`, `The alert policy is disabled.`, `The alert policy was deleted.`, `The condition was removed from the policy.`, `The series has no data, and the condition treats missing data as inactive.`, `Auto-closed: no data for %s.`
- Uptime: `Uptime check %q checks a resource group, which gcp-local doesn't run. Check a URL or host with monitored_resource.`, `Uptime check %q has no host in its monitored_resource labels, so it can't run.`, `Uptime check %q: its result wasn't recorded. %s`

Incident summary (also in the webhook payload's `summary`):
- `%s is above|below|at or above|at or below|equal to|different from the threshold of %s with a value of %s. (%s)`
- `%d of %d series violate the condition. %s`
- `%s has reported no data for %s. (%s)`
- `%d log entries matched %q. The latest: %s`

Webhook errors (in the log): `The URL %q isn't valid.`, `The webhook answered %s.`, `Pub/Sub isn't running. Start it to publish to %s.`

One change to an existing message path: `CreateTimeSeries` now checks that a type is writable before looking at the series (the message
is unchanged), so gcp-local can write the uptime metrics itself.
