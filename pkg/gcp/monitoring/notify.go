package monitoring

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"cloud.google.com/go/monitoring/apiv3/v2/monitoringpb"
	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	ltype "google.golang.org/genproto/googleapis/logging/type"
	"google.golang.org/protobuf/encoding/protojson"

	"gcp-local/pkg/gcp/gcplocal"
	"gcp-local/pkg/local"
)

// Publisher publishes Pub/Sub messages: gcp-local's Pub/Sub.
type Publisher interface {
	Publish(context.Context, *pubsubpb.PublishRequest) (*pubsubpb.PublishResponse, error)
}

// notifyTimeout bounds one delivery.
const notifyTimeout = 10 * time.Second

// notify tells the policy's channels about an incident opening or closing,
// and logs what it did. Webhook and Pub/Sub channels are delivered to; the
// other types (email, SMS, Slack and so on) are only recorded in the log.
// A snoozed policy notifies nobody.
func (r *run) notify(inc *incident, closing bool) {
	if r.p == nil {
		return
	}
	if r.snoozed {
		r.s.logEvent(r.project, ltype.LogSeverity_INFO, "notification_snoozed", inc,
			fmt.Sprintf("Incident %s: a snooze covers %q, so its channels weren't notified.", inc.ID, r.p.DisplayName))
		return
	}
	inc.LastNotified = r.now
	body, err := json.Marshal(incidentPayload(r.project, r.p, inc, closing))
	if err != nil {
		return
	}
	for _, name := range r.p.NotificationChannels {
		ch := r.chans[name]
		if ch == nil || !ch.Enabled.GetValue() {
			continue
		}
		label := ch.DisplayName
		if label == "" {
			label = name
		}
		sent, err := r.s.deliver(r.project, ch, body)
		switch {
		case err != nil:
			r.s.logEvent(r.project, ltype.LogSeverity_ERROR, "notification_failed", inc,
				fmt.Sprintf("Incident %s: the %s channel %q wasn't notified. %s", inc.ID, ch.Type, label, err))
		case !sent:
			r.s.logEvent(r.project, ltype.LogSeverity_NOTICE, "notification_recorded", inc,
				fmt.Sprintf("Incident %s: gcp-local doesn't send %s notifications. It would have notified %q.", inc.ID, ch.Type, label))
		default:
			r.s.logEvent(r.project, ltype.LogSeverity_INFO, "notification_sent", inc,
				fmt.Sprintf("Incident %s: notified the %s channel %q.", inc.ID, ch.Type, label))
		}
	}
}

// deliver sends one notification. sent is false for a channel type
// gcp-local only records.
func (s *Service) deliver(project string, ch *monitoringpb.NotificationChannel, body []byte) (sent bool, err error) {
	ctx, cancel := context.WithTimeout(s.ctx, notifyTimeout)
	defer cancel()
	switch ch.Type {
	case "webhook_tokenauth", "webhook_basicauth":
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, ch.Labels["url"], bytes.NewReader(body))
		if err != nil {
			return false, fmt.Errorf("The URL %q isn't valid.", ch.Labels["url"])
		}
		// A copied config's webhook can be a real on-call system.
		if !local.IsLocalHost(req.URL.Hostname()) {
			return false, fmt.Errorf("Not sent: %s isn't on this machine. gcp-local only sends webhooks to this machine, such as localhost, so a local alert can't reach a real on-call system.", req.URL.Host)
		}
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
		if ch.Type == "webhook_basicauth" {
			req.SetBasicAuth(ch.Labels["username"], ch.Labels["password"])
		}
		client := s.opts.Client
		if client == nil {
			client = http.DefaultClient
		}
		res, err := client.Do(req)
		if err != nil {
			return false, err
		}
		defer res.Body.Close()
		io.Copy(io.Discard, io.LimitReader(res.Body, 1<<20))
		if res.StatusCode/100 != 2 {
			return false, fmt.Errorf("The webhook answered %s.", res.Status)
		}
		return true, nil
	case "pubsub":
		if s.opts.PubSub == nil {
			return false, fmt.Errorf("Pub/Sub isn't running. Start it to publish to %s.", ch.Labels["topic"])
		}
		_, err := s.opts.PubSub.Publish(ctx, &pubsubpb.PublishRequest{Topic: ch.Labels["topic"],
			Messages: []*pubsubpb.PubsubMessage{{Data: body, Attributes: map[string]string{"content-type": "application/json"}}}})
		if err != nil {
			return false, err
		}
		return true, nil
	}
	return false, nil
}

// incidentPayload is Google's documented incident JSON, version 1.2, as
// webhook and Pub/Sub channels receive it.
func incidentPayload(project string, p *monitoringpb.AlertPolicy, inc *incident, closed bool) map[string]any {
	state := "open"
	var ended any
	if closed {
		state = "closed"
		ended = inc.Closed.Unix()
	}
	number, _ := strconv.ParseInt(gcplocal.ProjectNumber(project), 10, 64)
	resource := map[string]any{"type": inc.ResourceType, "labels": nonNil(inc.ResourceLabels)}
	resourceName := inc.ResourceType
	if len(inc.ResourceLabels) > 0 {
		resourceName = seriesLabelOf(inc.ResourceLabels)
	}
	cond := map[string]any{"name": inc.Condition, "displayName": inc.ConditionDisplay}
	for _, c := range p.GetConditions() {
		if c.Name == inc.Condition {
			b, _ := protojson.Marshal(c)
			json.Unmarshal(b, &cond)
		}
	}
	doc := map[string]any{}
	if d := p.GetDocumentation(); d != nil {
		doc = map[string]any{"content": d.Content, "mime_type": d.MimeType, "subject": d.Subject}
	}
	return map[string]any{
		"version": "1.2",
		"incident": map[string]any{
			"incident_id":                inc.ID,
			"scoping_project_id":         project,
			"scoping_project_number":     number,
			"url":                        "",
			"started_at":                 inc.Opened.Unix(),
			"ended_at":                   ended,
			"state":                      state,
			"resource_id":                "",
			"resource_name":              resourceName,
			"resource_display_name":      resourceName,
			"resource_type_display_name": inc.ResourceType,
			"resource":                   resource,
			"metric":                     map[string]any{"type": inc.MetricType, "displayName": inc.MetricType, "labels": nonNil(inc.MetricLabels)},
			"metadata":                   map[string]any{"system_labels": map[string]string{}, "user_labels": map[string]string{}},
			"policy_name":                inc.PolicyDisplay,
			"policy_user_labels":         nonNil(p.GetUserLabels()),
			"documentation":              doc,
			"condition":                  cond,
			"condition_name":             inc.ConditionDisplay,
			"threshold_value":            num(inc.Threshold),
			"observed_value":             num(inc.Observed),
			"summary":                    inc.Summary,
		},
	}
}

func nonNil(m map[string]string) map[string]string {
	if m == nil {
		return map[string]string{}
	}
	return m
}

func seriesLabelOf(labels map[string]string) string {
	var out string
	for _, k := range sortedKeys(labels) {
		if k == "project_id" {
			continue
		}
		if out != "" {
			out += " "
		}
		out += k + "=" + labels[k]
	}
	return out
}
