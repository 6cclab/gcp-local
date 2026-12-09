package eventarc

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"cloud.google.com/go/eventarc/apiv1/eventarcpb"
	"cloud.google.com/go/eventarc/publishing/apiv1/publishingpb"
	"cloud.google.com/go/logging/apiv2/loggingpb"
	"google.golang.org/genproto/googleapis/cloud/audit"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"

	"github.com/6cclab/stackyard/pkg/gcp/eventpattern"
)

const auditWritten = "google.cloud.audit.log.v1.written"

const auditSchema = "https://googleapis.github.io/google-cloudevents/jsonschema/google/events/cloud/audit/v1/LogEntryData.json"

type cloudEvent struct {
	headers  map[string]string
	body     []byte
	protobuf []byte
}

func (s *Service) AuditEntry(ctx context.Context, project string, entry *loggingpb.LogEntry) {
	log := &audit.AuditLog{}
	if err := entry.GetProtoPayload().UnmarshalTo(log); err != nil {
		return
	}
	data := proto.Clone(entry).(*loggingpb.LogEntry)
	// The CloudEvent LogEntryData schema uses the same field numbers as
	// LogEntry but embeds AuditLog directly in field 2 instead of using Any.
	data.Payload = nil
	base, err := protojson.Marshal(data)
	if err != nil {
		return
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(base, &fields); err != nil {
		return
	}
	logJSON, err := protojson.Marshal(log)
	if err != nil {
		return
	}
	fields["protoPayload"] = logJSON
	body, err := json.Marshal(fields)
	if err != nil {
		return
	}
	binary, err := proto.Marshal(data)
	if err != nil {
		return
	}
	binary = protowire.AppendTag(binary, 2, protowire.BytesType)
	binary = protowire.AppendBytes(binary, entry.GetProtoPayload().GetValue())
	event := cloudEvent{body: body, protobuf: binary, headers: map[string]string{
		"Ce-Specversion": "1.0", "Ce-Type": auditWritten, "Ce-Id": entry.InsertId,
		"Ce-Source":      "//cloudaudit.googleapis.com/projects/" + project + "/logs/activity",
		"Ce-Subject":     log.ServiceName + "/" + log.ResourceName,
		"Ce-Time":        entry.Timestamp.AsTime().Format(time.RFC3339Nano),
		"Ce-Dataschema":  auditSchema,
		"Ce-Servicename": log.ServiceName, "Ce-Methodname": log.MethodName, "Ce-Resourcename": log.ResourceName,
		"Content-Type": "application/json",
	}}
	_ = s.dispatch(ctx, project, "", event)
}

func matchesEvent(filters []*eventarcpb.EventFilter, headers map[string]string) bool {
	for _, f := range filters {
		actual, ok := headers[http.CanonicalHeaderKey("ce-"+f.Attribute)]
		if !ok {
			return false
		}
		if f.Operator == "match-path-pattern" {
			if !eventpattern.Match(f.Value, actual) {
				return false
			}
		} else if actual != f.Value {
			return false
		}
	}
	return true
}

func (s *Service) projectTriggers(project string) ([]*eventarcpb.Trigger, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	rows, err := db.Query("SELECT spec FROM eventarc_triggers ORDER BY name")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*eventarcpb.Trigger
	for rows.Next() {
		var spec string
		if err := rows.Scan(&spec); err != nil {
			return nil, err
		}
		t := &eventarcpb.Trigger{}
		if err := protojson.Unmarshal([]byte(spec), t); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func (s *Service) dispatch(ctx context.Context, project, channel string, event cloudEvent) error {
	triggers, err := s.projectTriggers(project)
	if err != nil {
		return err
	}
	var failure error
	for _, t := range triggers {
		if t.Channel != channel || !matchesEvent(t.EventFilters, event.headers) {
			continue
		}
		n, err := parseTriggerName(t.Name)
		if err != nil {
			return err
		}
		headers, body := event.headers, event.body
		if event.protobuf != nil && t.GetEventDataContentType() == "application/protobuf" {
			headers = make(map[string]string, len(event.headers))
			for name, value := range event.headers {
				headers[name] = value
			}
			headers["Content-Type"] = "application/protobuf"
			body = event.protobuf
		}
		code := s.deliver(ctx, n, t, headers, body)
		s.recordSent(t.Name, code)
		if (code < 200 || code >= 300) && t.GetRetryPolicy().GetMaxAttempts() != 1 {
			failure = status.Errorf(codes.Unavailable, "Event delivery to %s failed.", t.Name)
		}
	}
	return failure
}

func (s *Service) PublishEvents(ctx context.Context, r *publishingpb.PublishEventsRequest) (*publishingpb.PublishEventsResponse, error) {
	if err := s.publish(ctx, r.GetChannel(), r.GetTextEvents(), r.GetEvents()); err != nil {
		return nil, err
	}
	return &publishingpb.PublishEventsResponse{}, nil
}

func (s *Service) PublishChannelConnectionEvents(ctx context.Context, r *publishingpb.PublishChannelConnectionEventsRequest) (*publishingpb.PublishChannelConnectionEventsResponse, error) {
	c, err := s.GetChannelConnection(ctx, &eventarcpb.GetChannelConnectionRequest{Name: r.GetChannelConnection()})
	if err != nil {
		return nil, err
	}
	if err := s.publish(ctx, c.Channel, r.GetTextEvents(), r.GetEvents()); err != nil {
		return nil, err
	}
	return &publishingpb.PublishChannelConnectionEventsResponse{}, nil
}

func (s *Service) publish(ctx context.Context, channel string, texts []string, messages []*anypb.Any) error {
	if len(texts)+len(messages) == 0 {
		return status.Error(codes.InvalidArgument, "At least one CloudEvent is required.")
	}
	if len(texts) > 0 && len(messages) > 0 {
		return status.Error(codes.InvalidArgument, "Specify either events or textEvents.")
	}
	subscriber, err := s.GetChannel(ctx, &eventarcpb.GetChannelRequest{Name: channel})
	if err != nil {
		return err
	}
	if subscriber.State == eventarcpb.Channel_INACTIVE {
		return status.Error(codes.FailedPrecondition, "The channel is inactive.")
	}
	project, _, _ := resourceParts(channel, channels)
	batch := make([]cloudEvent, 0, len(texts)+len(messages))
	for _, value := range texts {
		event, err := decodeCloudEvent([]byte(value))
		if err != nil {
			return status.Errorf(codes.InvalidArgument, "Invalid CloudEvent: %v", err)
		}
		batch = append(batch, event)
	}
	for _, value := range messages {
		event, err := decodeProtoEvent(value)
		if err != nil {
			return status.Errorf(codes.InvalidArgument, "Invalid CloudEvent: %v", err)
		}
		batch = append(batch, event)
	}
	for _, event := range batch {
		if err := s.dispatch(ctx, project, channel, event); err != nil {
			return err
		}
	}
	return nil
}

func decodeCloudEvent(raw []byte) (cloudEvent, error) {
	event := cloudEvent{headers: map[string]string{}}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return event, err
	}
	for key, val := range fields {
		switch key {
		case "data":
			// Decode after reading datacontenttype.
		case "data_base64":
			if _, exists := fields["data"]; exists {
				return event, fmt.Errorf("data and data_base64 are mutually exclusive")
			}
			var encoded string
			if err := json.Unmarshal(val, &encoded); err != nil {
				return event, err
			}
			decoded, err := base64.StdEncoding.DecodeString(encoded)
			if err != nil {
				return event, err
			}
			event.body = decoded
		case "datacontenttype":
			var value string
			if err := json.Unmarshal(val, &value); err != nil {
				return event, err
			}
			event.headers["Content-Type"] = value
		default:
			var value string
			if err := json.Unmarshal(val, &value); err != nil {
				value = string(val)
			}
			event.headers[http.CanonicalHeaderKey("ce-"+key)] = value
		}
	}
	if _, ok := fields["data_base64"]; ok && event.headers["Content-Type"] == "" {
		event.headers["Content-Type"] = "application/octet-stream"
	}
	if data, ok := fields["data"]; ok {
		if event.headers["Content-Type"] == "" {
			event.headers["Content-Type"] = "application/json"
		}
		event.body = data
		if !strings.Contains(event.headers["Content-Type"], "json") {
			var value string
			if json.Unmarshal(data, &value) == nil {
				event.body = []byte(value)
			}
		}
	}
	return event, validateCloudEvent(event)
}

func validateCloudEvent(event cloudEvent) error {
	h := event.headers
	if h["Ce-Specversion"] != "1.0" || h["Ce-Type"] == "" || h["Ce-Source"] == "" || h["Ce-Id"] == "" {
		return fmt.Errorf("specversion 1.0, type, source and id are required")
	}
	return nil
}

func decodeProtoEvent(value *anypb.Any) (cloudEvent, error) {
	message := &publishingpb.CloudEvent{}
	if err := value.UnmarshalTo(message); err != nil {
		return cloudEvent{}, err
	}
	event := cloudEvent{headers: map[string]string{
		"Ce-Id": message.Id, "Ce-Source": message.Source, "Ce-Specversion": message.SpecVersion, "Ce-Type": message.Type,
	}}
	for key, attribute := range message.Attributes {
		var val string
		switch item := attribute.GetAttr().(type) {
		case *publishingpb.CloudEvent_CloudEventAttributeValue_CeString:
			val = item.CeString
		case *publishingpb.CloudEvent_CloudEventAttributeValue_CeUri:
			val = item.CeUri
		case *publishingpb.CloudEvent_CloudEventAttributeValue_CeUriRef:
			val = item.CeUriRef
		case *publishingpb.CloudEvent_CloudEventAttributeValue_CeInteger:
			val = fmt.Sprint(item.CeInteger)
		case *publishingpb.CloudEvent_CloudEventAttributeValue_CeBoolean:
			val = fmt.Sprint(item.CeBoolean)
		case *publishingpb.CloudEvent_CloudEventAttributeValue_CeBytes:
			val = base64.StdEncoding.EncodeToString(item.CeBytes)
		case *publishingpb.CloudEvent_CloudEventAttributeValue_CeTimestamp:
			val = item.CeTimestamp.AsTime().Format(time.RFC3339Nano)
		}
		if key == "datacontenttype" {
			event.headers["Content-Type"] = val
		} else {
			header := http.CanonicalHeaderKey("ce-" + key)
			if _, exists := event.headers[header]; !exists {
				event.headers[header] = val
			}
		}
	}
	switch data := message.GetData().(type) {
	case *publishingpb.CloudEvent_BinaryData:
		event.body = data.BinaryData
		if event.headers["Content-Type"] == "" {
			event.headers["Content-Type"] = "application/octet-stream"
		}
	case *publishingpb.CloudEvent_TextData:
		event.body = []byte(data.TextData)
	case *publishingpb.CloudEvent_ProtoData:
		event.body = data.ProtoData.GetValue()
		if event.headers["Content-Type"] == "" {
			event.headers["Content-Type"] = "application/protobuf"
		}
	}
	return event, validateCloudEvent(event)
}
