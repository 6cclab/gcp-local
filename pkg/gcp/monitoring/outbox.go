package monitoring

import (
	"encoding/json"
	"fmt"
	"net/url"
	"time"

	"cloud.google.com/go/monitoring/apiv3/v2/monitoringpb"
)

const outboxMigration = `
CREATE TABLE monitoring_outbox (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	time INTEGER NOT NULL,
	policy TEXT NOT NULL,
	channel TEXT NOT NULL,
	type TEXT NOT NULL,
	recipient TEXT NOT NULL,
	payload BLOB NOT NULL
);
CREATE INDEX monitoring_outbox_policy ON monitoring_outbox (policy, id);
`

type Notification struct {
	ID        int64           `json:"id"`
	Time      time.Time       `json:"time"`
	Policy    string          `json:"policy"`
	Channel   string          `json:"channel"`
	Type      string          `json:"type"`
	Recipient string          `json:"recipient"`
	Payload   json.RawMessage `json:"payload"`
}

func channelPayload(ch *monitoringpb.NotificationChannel, policy, summary, id string, closing bool) (recipient string, payload []byte) {
	state := "open"
	if closing {
		state = "closed"
	}
	text := fmt.Sprintf("%s: %s (%s)", policy, summary, state)
	var body any
	switch ch.Type {
	case "email":
		recipient = ch.Labels["email_address"]
		body = map[string]string{"to": recipient, "subject": policy + " (" + state + ")", "body": text}
	case "sms":
		recipient = ch.Labels["number"]
		body = map[string]string{"to": recipient, "body": text}
	case "slack":
		recipient = ch.Labels["channel_name"]
		body = map[string]string{"channel": recipient, "text": text}
	case "google_chat", "googlechat", "chat":
		recipient = ch.Labels["space"]
		body = map[string]string{"text": text}
	case "pagerduty":
		action := "trigger"
		if closing {
			action = "resolve"
		}
		event := map[string]any{"event_action": action, "dedup_key": id}
		if !closing {
			event["payload"] = map[string]string{"summary": text, "severity": "error", "source": "gcp-local"}
		}
		body = event
	default:
		return "", nil
	}
	if recipient == "" {
		if u, err := url.Parse(ch.Labels["url"]); err == nil {
			recipient = u.Host
		}
	}
	payload, _ = json.Marshal(body)
	return recipient, payload
}

func (s *Service) saveNotification(project string, notification Notification) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return err
	}
	_, err = db.Exec(`INSERT INTO monitoring_outbox(time,policy,channel,type,recipient,payload) VALUES (?,?,?,?,?,?)`,
		notification.Time.UnixNano(), notification.Policy, notification.Channel, notification.Type, notification.Recipient, []byte(notification.Payload))
	return err
}

// Outbox lists locally recorded notifications newest first. An empty policy
// lists all channels in the project.
func (s *Service) Outbox(project, policy string, limit int) ([]Notification, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 100
	}
	rows, err := db.Query(`SELECT id,time,policy,channel,type,recipient,payload FROM monitoring_outbox
		WHERE (? = '' OR policy = ?) ORDER BY id DESC LIMIT ?`, policy, policy, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []Notification{}
	for rows.Next() {
		var n Notification
		var stamp int64
		var payload []byte
		if err := rows.Scan(&n.ID, &stamp, &n.Policy, &n.Channel, &n.Type, &n.Recipient, &payload); err != nil {
			return nil, err
		}
		n.Time, n.Payload = time.Unix(0, stamp), payload
		result = append(result, n)
	}
	return result, rows.Err()
}
