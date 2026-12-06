package logging

import (
	"encoding/json"

	"cloud.google.com/go/logging/apiv2/loggingpb"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

// interceptChildren is in the REST discovery document but absent from the Go
// protobuf. Preserve it with the rest of the sink using a private wire field.
const interceptField = 50000

func interceptChildren(sink *loggingpb.LogSink) bool {
	if sink == nil {
		return false
	}
	for data := sink.ProtoReflect().GetUnknown(); len(data) > 0; {
		field, typ, n := protowire.ConsumeField(data)
		if n < 0 {
			return false
		}
		if field == interceptField && typ == protowire.VarintType {
			_, _, tag := protowire.ConsumeTag(data)
			value, _ := protowire.ConsumeVarint(data[tag:n])
			return value != 0
		}
		data = data[n:]
	}
	return false
}

func setInterceptChildren(sink *loggingpb.LogSink, value bool) {
	m := sink.ProtoReflect()
	var kept []byte
	for data := m.GetUnknown(); len(data) > 0; {
		field, _, n := protowire.ConsumeField(data)
		if n < 0 {
			break
		}
		if field != interceptField {
			kept = append(kept, data[:n]...)
		}
		data = data[n:]
	}
	if value {
		kept = protowire.AppendVarint(protowire.AppendTag(kept, interceptField, protowire.VarintType), 1)
	}
	m.SetUnknown(kept)
}

func decodeLoggingJSON(data []byte, target proto.Message) error {
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(data, target); err != nil {
		return err
	}
	if settings, ok := target.(*loggingpb.Settings); ok {
		var fields struct {
			DefaultSinkConfig json.RawMessage `json:"defaultSinkConfig"`
		}
		if err := json.Unmarshal(data, &fields); err != nil {
			return err
		}
		putDefaultSinkConfig(settings, fields.DefaultSinkConfig)
		return nil
	}
	var sink *loggingpb.LogSink
	switch msg := target.(type) {
	case *loggingpb.LogSink:
		sink = msg
	case *loggingpb.CreateSinkRequest:
		sink = msg.Sink
	case *loggingpb.UpdateSinkRequest:
		sink = msg.Sink
	}
	if sink == nil {
		return nil
	}
	var fields struct {
		InterceptChildren bool             `json:"interceptChildren"`
		SnakeCase         bool             `json:"intercept_children"`
		Sink              *json.RawMessage `json:"sink"`
	}
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	if fields.Sink != nil {
		if err := json.Unmarshal(*fields.Sink, &fields); err != nil {
			return err
		}
	}
	setInterceptChildren(sink, fields.InterceptChildren || fields.SnakeCase)
	return nil
}

func encodeLoggingJSON(data []byte, out proto.Message) ([]byte, error) {
	switch msg := out.(type) {
	case *loggingpb.Settings:
		raw := getDefaultSinkConfig(msg)
		if len(raw) == 0 {
			return data, nil
		}
		var body map[string]json.RawMessage
		if err := json.Unmarshal(data, &body); err != nil {
			return nil, err
		}
		body["defaultSinkConfig"] = raw
		return json.Marshal(body)
	case *loggingpb.LogSink:
		return addInterceptJSON(data, msg)
	case *loggingpb.ListSinksResponse:
		var body map[string]json.RawMessage
		if err := json.Unmarshal(data, &body); err != nil {
			return nil, err
		}
		if len(msg.Sinks) == 0 {
			return data, nil
		}
		var sinks []json.RawMessage
		if err := json.Unmarshal(body["sinks"], &sinks); err != nil {
			return nil, err
		}
		for i, sink := range msg.Sinks {
			encoded, err := addInterceptJSON(sinks[i], sink)
			if err != nil {
				return nil, err
			}
			sinks[i] = encoded
		}
		var err error
		body["sinks"], err = json.Marshal(sinks)
		if err != nil {
			return nil, err
		}
		return json.Marshal(body)
	}
	return data, nil
}

func addInterceptJSON(data []byte, sink *loggingpb.LogSink) ([]byte, error) {
	if !interceptChildren(sink) {
		return data, nil
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(data, &body); err != nil {
		return nil, err
	}
	body["interceptChildren"] = json.RawMessage("true")
	return json.Marshal(body)
}
