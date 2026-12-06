package logging

import (
	"encoding/json"

	"cloud.google.com/go/logging/apiv2/loggingpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
)

const defaultSettingsField = 50001
const kindDefaults = "defaults"

type defaultSinkConfig struct {
	Mode       string            `json:"mode"`
	Filter     string            `json:"filter,omitempty"`
	Exclusions []json.RawMessage `json:"exclusions,omitempty"`
}

func getDefaultSinkConfig(settings *loggingpb.Settings) []byte {
	if settings == nil {
		return nil
	}
	for data := settings.ProtoReflect().GetUnknown(); len(data) > 0; {
		number, typ, n := protowire.ConsumeField(data)
		if n < 0 {
			return nil
		}
		if number == defaultSettingsField && typ == protowire.BytesType {
			_, _, tag := protowire.ConsumeTag(data)
			raw, _ := protowire.ConsumeBytes(data[tag:n])
			return raw
		}
		data = data[n:]
	}
	return nil
}

func putDefaultSinkConfig(settings *loggingpb.Settings, config []byte) {
	m := settings.ProtoReflect()
	var kept []byte
	for data := m.GetUnknown(); len(data) > 0; {
		number, _, n := protowire.ConsumeField(data)
		if n < 0 {
			break
		}
		if number != defaultSettingsField {
			kept = append(kept, data[:n]...)
		}
		data = data[n:]
	}
	if len(config) > 0 && string(config) != "null" {
		kept = protowire.AppendBytes(protowire.AppendTag(kept, defaultSettingsField, protowire.BytesType), config)
	}
	m.SetUnknown(kept)
}

func (s *Service) applyDefaultSinkConfig(sink *loggingpb.LogSink, raw []byte) error {
	if len(raw) == 0 {
		return nil
	}
	var config defaultSinkConfig
	if err := json.Unmarshal(raw, &config); err != nil {
		return status.Error(codes.InvalidArgument, "Invalid defaultSinkConfig.")
	}
	if _, err := s.parsedLocked(config.Filter); err != nil {
		return err
	}
	switch config.Mode {
	case "APPEND":
		if config.Filter != "" {
			sink.Filter = "(" + sink.Filter + ") AND (" + config.Filter + ")"
		}
	case "OVERWRITE":
		if config.Filter == "" {
			return status.Error(codes.InvalidArgument, "Default sink configuration in OVERWRITE mode needs a filter.")
		}
		sink.Filter = config.Filter
	default:
		return status.Error(codes.InvalidArgument, "Default sink filter mode must be APPEND or OVERWRITE.")
	}
	for _, raw := range config.Exclusions {
		x := &loggingpb.LogExclusion{}
		if err := protojson.Unmarshal(raw, x); err != nil {
			return status.Error(codes.InvalidArgument, "Invalid default sink exclusion.")
		}
		if !sinkIDPattern.MatchString(x.Name) || x.Filter == "" {
			return status.Error(codes.InvalidArgument, "Default sink exclusions require a name and filter.")
		}
		if _, err := s.parsedLocked(x.Filter); err != nil {
			return err
		}
		sink.Exclusions = append(sink.Exclusions, x)
	}
	return nil
}

// initDefaultsLocked snapshots inherited settings when Logging first
// provisions the built-in resources. Existing Logging state keeps its names.
func (s *Service) initDefaultsLocked(key string) error {
	marker := &emptypb.Empty{}
	if ok, err := s.getLocked(key, kindDefaults, scopeName(key), marker); err != nil || ok {
		return err
	}
	db, err := s.db(key)
	if err != nil {
		return err
	}
	var existing bool
	if err := db.QueryRow(`SELECT EXISTS(SELECT 1 FROM logging_entries) OR
   EXISTS(SELECT 1 FROM logging_config WHERE kind IN ('sink', 'bucket', 'view', 'exclusion'))`).Scan(&existing); err != nil {
		return err
	}
	settings := &loggingpb.Settings{}
	if !existing && s.opts.Ancestors != nil {
		for _, parent := range s.opts.Ancestors(scopeName(key)) {
			ancestor, err := parseScope(parent)
			if err != nil {
				continue
			}
			inherited := &loggingpb.Settings{}
			name := scopeName(ancestor) + "/settings"
			ok, err := s.getLocked(ancestor, kindSettings, name, inherited)
			if err != nil {
				return err
			}
			if ok {
				settings = inherited
				break
			}
		}
	}
	location := settings.StorageLocation
	if location == "" {
		location = "global"
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	save := func(kind, name string, m proto.Message) error {
		data, err := proto.Marshal(m)
		if err != nil {
			return err
		}
		_, err = tx.Exec(`INSERT OR IGNORE INTO logging_config (kind, name, spec) VALUES (?, ?, ?)`, kind, name, data)
		return err
	}
	for _, id := range []string{defaultID, requiredID} {
		name := bucketName(key, "global", id)
		b := &loggingpb.LogBucket{}
		builtin(key, kindBucket, name, b)
		b.Name = bucketName(key, location, id)
		if err := save(kindBucket, b.Name, b); err != nil {
			return err
		}

		sinkName := sinkKey(key, id)
		sink := &loggingpb.LogSink{}
		builtin(key, kindSink, sinkName, sink)
		sink.Destination = "logging.googleapis.com/" + b.Name
		if id == defaultID {
			sink.Disabled = settings.DisableDefaultSink
			if err := s.applyDefaultSinkConfig(sink, getDefaultSinkConfig(settings)); err != nil {
				return err
			}
			view := &loggingpb.LogView{}
			builtin(key, kindView, name+"/views/"+id, view)
			view.Name = b.Name + "/views/" + id
			if err := save(kindView, view.Name, view); err != nil {
				return err
			}
		}
		if err := save(kindSink, sinkName, sink); err != nil {
			return err
		}
	}
	if err := save(kindDefaults, scopeName(key), marker); err != nil {
		return err
	}
	return tx.Commit()
}

func isBuiltinKind(kind string) bool {
	return kind == kindBucket || kind == kindSink || kind == kindView
}

func takeDefaultSinkMask(paths []string) ([]string, bool) {
	remaining := make([]string, 0, len(paths))
	var update bool
	for _, path := range paths {
		if path == "default_sink_config" || path == "defaultSinkConfig" {
			update = true
		} else {
			remaining = append(remaining, path)
		}
	}
	return remaining, update
}
