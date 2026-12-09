package secretmanager

// What happens on the service's clock (secrets expiring, rotation messages,
// scheduled version destruction) and the Pub/Sub notifications of every
// change to a secret that has topics.

import (
	"context"
	"database/sql"
	"time"

	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	"cloud.google.com/go/secretmanager/apiv1/secretmanagerpb"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

// emit publishes a notification to each of the secret's topics, with
// Secret Manager's attributes: eventType, dataFormat, secretId, timestamp,
// versionId for version events and deleteType for deletes. The data is the
// JSON of the secret, or of the version for version events. A topic that
// can't be published to is skipped, as Secret Manager skips it too (it
// retries, but there is no caller to tell). Callers hold s.mu.
func (s *Service) emit(sec *secretmanagerpb.Secret, event string, v *secretmanagerpb.SecretVersion, extra map[string]string) {
	if s.pub == nil || len(sec.GetTopics()) == 0 {
		return
	}
	var payload proto.Message = s.outSecret(sec)
	attrs := map[string]string{
		"eventType": event, "dataFormat": "JSON_API_V1",
		"secretId":  s.outName(sec.Name),
		"timestamp": s.now().UTC().Format(time.RFC3339Nano),
	}
	if v != nil {
		payload = s.outVersion(v)
		attrs["versionId"] = s.outName(v.Name)
	}
	for k, val := range extra {
		attrs[k] = val
	}
	data, err := protojson.Marshal(payload)
	if err != nil {
		return
	}
	for _, t := range sec.Topics {
		s.pub.Publish(context.Background(), &pubsubpb.PublishRequest{
			Topic:    t.GetName(),
			Messages: []*pubsubpb.PubsubMessage{{Data: data, Attributes: attrs}},
		})
	}
}

// Tick carries out what is due on the service's clock in every project:
// deleting expired secrets, sending rotation messages, destroying versions
// scheduled for destruction. Start calls it every second; tests step their
// clock and call it.
func (s *Service) Tick() error {
	projects, err := gcplocal.ListProjects(s.stateDir)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var first error
	for _, p := range projects {
		db, err := s.db(p)
		if err == nil {
			err = s.sweep(db)
		}
		if err != nil && first == nil {
			first = err
		}
	}
	return first
}

type dueRow struct {
	key  string
	n    int64
	spec string
}

func queryDue(db *sql.DB, query string, args ...any) ([]dueRow, error) {
	rows, err := db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []dueRow
	for rows.Next() {
		var r dueRow
		if err := rows.Scan(&r.key, &r.n, &r.spec); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// sweep carries out what is due in one project's database. Callers hold s.mu.
func (s *Service) sweep(db *sql.DB) error {
	now := s.now().Unix()

	expired, err := queryDue(db, `SELECT name, 0, spec FROM sm_secrets WHERE expire_at IS NOT NULL AND expire_at <= ? ORDER BY name`, now)
	if err != nil {
		return err
	}
	for _, r := range expired {
		var sec secretmanagerpb.Secret
		if err := protojson.Unmarshal([]byte(r.spec), &sec); err != nil {
			return err
		}
		if err := deleteSecretRows(db, sec.Name); err != nil {
			return err
		}
		s.emit(&sec, "SECRET_DELETE", nil, map[string]string{"deleteType": "EXPIRATION"})
	}

	scheduled, err := queryDue(db, `SELECT secret, number, spec FROM sm_versions WHERE destroy_at IS NOT NULL AND destroy_at <= ? ORDER BY secret, number`, now)
	if err != nil {
		return err
	}
	for _, r := range scheduled {
		var v secretmanagerpb.SecretVersion
		if err := protojson.Unmarshal([]byte(r.spec), &v); err != nil {
			return err
		}
		v.State, v.DestroyTime, v.ScheduledDestroyTime = secretmanagerpb.SecretVersion_DESTROYED, timestamppb.New(s.now()), nil
		v.Etag = etag(&v)
		if err := saveVersion(db, &v, nil); err != nil {
			return err
		}
		if sec, err := readSecret(db, r.key); err == nil {
			s.emit(sec, "SECRET_VERSION_DESTROY", &v, nil)
		}
	}

	due, err := queryDue(db, `SELECT name, 0, spec FROM sm_secrets WHERE rotate_at IS NOT NULL AND rotate_at <= ? ORDER BY name`, now)
	if err != nil {
		return err
	}
	for _, r := range due {
		var sec secretmanagerpb.Secret
		if err := protojson.Unmarshal([]byte(r.spec), &sec); err != nil {
			return err
		}
		rot := sec.GetRotation()
		if next := nextRotation(rot.GetNextRotationTime().AsTime(), s.now(), rot.GetRotationPeriod()); next.IsZero() {
			sec.Rotation = nil // a rotation with no period happens once
		} else {
			rot.NextRotationTime = timestamppb.New(next)
		}
		sec.Etag = etag(&sec)
		expire, rotate := dueTimes(&sec)
		if err := saveSpec(db, `UPDATE sm_secrets SET spec = ?, expire_at = ?, rotate_at = ? WHERE name = ?`, &sec, expire, rotate, sec.Name); err != nil {
			return err
		}
		s.emit(&sec, "SECRET_ROTATE", nil, nil)
	}
	return nil
}

func readSecret(db *sql.DB, name string) (*secretmanagerpb.Secret, error) {
	var spec string
	if err := db.QueryRow(`SELECT spec FROM sm_secrets WHERE name = ?`, name).Scan(&spec); err != nil {
		return nil, err
	}
	var sec secretmanagerpb.Secret
	return &sec, protojson.Unmarshal([]byte(spec), &sec)
}
