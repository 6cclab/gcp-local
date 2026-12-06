package logging

import (
	"fmt"
	"google.golang.org/genproto/googleapis/api/monitoredres"
	ltype "google.golang.org/genproto/googleapis/logging/type"
	"google.golang.org/protobuf/types/known/timestamppb"
	"slices"
	"time"

	"cloud.google.com/go/logging/apiv2/loggingpb"
	"google.golang.org/protobuf/types/known/structpb"
)

type route struct {
	parent     string
	sinks      []*loggingpb.LogSink
	exclusions []*loggingpb.LogExclusion
}

type routedSink struct {
	parent    string
	sink      *loggingpb.LogSink
	forwarded bool
}

func (s *Service) routesLocked(source string) ([]route, error) {
	var keys []string
	if s.opts.Ancestors != nil {
		for _, ancestor := range s.opts.Ancestors(scopeName(source)) {
			if key, err := parseScope(ancestor); err == nil {
				keys = append(keys, key)
			}
		}
	}
	slices.Reverse(keys)
	keys = append(keys, source)
	routes := make([]route, 0, len(keys))
	for _, key := range keys {
		rt, err := s.routeLocked(key)
		if err != nil {
			return nil, err
		}
		routes = append(routes, rt)
	}
	return routes, nil
}

func (s *Service) routeLocked(key string) (route, error) {
	sinks, err := listLocked(s, key, kindSink, scopeName(key)+"/sinks/", func() *loggingpb.LogSink { return &loggingpb.LogSink{} })
	if err != nil {
		return route{}, err
	}
	exclusions, err := listLocked(s, key, kindExclusion, scopeName(key)+"/exclusions/", func() *loggingpb.LogExclusion { return &loggingpb.LogExclusion{} })
	return route{key, sinks, exclusions}, err
}

// matchingSinks walks the hierarchy from the organization to the source.
func matchingSinks(chain []route, matches func(string) bool) []routedSink {
	var out []routedSink
	intercepted := false
	excluded := func(xs []*loggingpb.LogExclusion) bool {
		return slices.ContainsFunc(xs, func(x *loggingpb.LogExclusion) bool {
			return !x.Disabled && x.Filter != "" && matches(x.Filter)
		})
	}
	for i, rt := range chain {
		source := i == len(chain)-1
		intercepts := false
		for _, sink := range rt.sinks {
			if (!source && !sink.IncludeChildren) || (intercepted && !(source && sink.Name == requiredID)) ||
				sink.Disabled || !matches(sink.Filter) || excluded(sink.Exclusions) ||
				(sink.Name == defaultID && excluded(rt.exclusions)) {
				continue
			}
			out = append(out, routedSink{parent: rt.parent, sink: sink})
			intercepts = intercepts || interceptChildren(sink)
		}
		intercepted = intercepted || intercepts
	}
	return out
}

func (s *Service) authorize(member string, d destination) error {
	if s.opts.AuthorizeSink == nil {
		return nil
	}
	switch d.kind {
	case "bucket":
		return s.opts.AuthorizeSink(member, "logging.buckets.write", d.name)
	case "project":
		return s.opts.AuthorizeSink(member, "logging.logEntries.route", d.name)
	case "pubsub":
		return s.opts.AuthorizeSink(member, "pubsub.topics.publish", d.name)
	case "storage":
		return s.opts.AuthorizeSink(member, "storage.objects.create", "projects/_/buckets/"+d.name)
	case "bigquery":
		return s.opts.AuthorizeSink(member, "bigquery.tables.updateData", d.name)
	}
	return fmt.Errorf("unknown sink destination %q", d.kind)
}

func (s *Service) recordSinkError(rt routedSink, err error) {
	if err == nil || rt.sink == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recordSinkErrorLocked(rt, err)
}

// Record failures in the source's _Default bucket directly so they cannot
// trigger another failed delivery through the same sink.
func (s *Service) recordSinkErrorLocked(rt routedSink, err error) {
	now := s.opts.Now()
	payload, _ := structpb.NewStruct(map[string]any{
		"sink": sinkKey(rt.parent, rt.sink.Name), "destination": rt.sink.Destination,
		"error": err.Error(),
	})
	entry := sinkErrorEntry(rt.parent, now, payload)
	defaults := &loggingpb.LogSink{}
	if ok, _ := s.getLocked(rt.parent, kindSink, sinkKey(rt.parent, defaultID), defaults); ok {
		dest, err := parseDestination(defaults.Destination)
		if err == nil && dest.kind == "bucket" {
			_ = s.storeLocked(dest.name, entry)
		}
	}
}

func (s *Service) SetRouting(ancestors func(string) []string, authorize func(string, string, string) error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.opts.Ancestors, s.opts.AuthorizeSink = ancestors, authorize
}

func (s *Service) SetKeys(keys KeyChecker) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.opts.Keys = keys
}

func sinkErrorEntry(parent string, now time.Time, payload *structpb.Struct) *loggingpb.LogEntry {
	ts := timestamppb.New(now)
	return &loggingpb.LogEntry{
		LogName:   logName(parent, "logging.googleapis.com/sink_error"),
		Timestamp: ts, ReceiveTimestamp: ts, InsertId: randomID(),
		Severity: ltype.LogSeverity_ERROR,
		Resource: &monitoredres.MonitoredResource{Type: "global"},
		Payload:  &loggingpb.LogEntry_JsonPayload{JsonPayload: payload},
	}
}
