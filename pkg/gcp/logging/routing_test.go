package logging

import (
	"slices"
	"testing"

	"cloud.google.com/go/logging/apiv2/loggingpb"
)

func TestMatchingSinks(t *testing.T) {
	intercept := &loggingpb.LogSink{Name: "intercept", IncludeChildren: true, Filter: "error",
		Exclusions: []*loggingpb.LogExclusion{{Name: "health", Filter: "health"}}}
	setInterceptChildren(intercept, true)
	chain := []route{
		{parent: "organizations/1", sinks: []*loggingpb.LogSink{{Name: "organization", IncludeChildren: true}, {Name: "own-only"}}},
		{parent: "folders/2", sinks: []*loggingpb.LogSink{intercept, {Name: "folder", IncludeChildren: true}, {Name: "folder-own-only"}}},
		{parent: "folders/3", sinks: []*loggingpb.LogSink{{Name: "subfolder", IncludeChildren: true}}},
		{parent: "sample-project", sinks: []*loggingpb.LogSink{{Name: defaultID}, {Name: requiredID, Filter: "audit"}, {Name: "custom"}, {Name: "disabled", Disabled: true}},
			exclusions: []*loggingpb.LogExclusion{{Name: "no-health", Filter: "health"}}},
	}
	for _, tc := range []struct {
		name    string
		filters []string
		want    []string
	}{
		{"normal", nil, []string{"organization", "folder", "subfolder", defaultID, "custom"}},
		{"intercepted", []string{"error"}, []string{"organization", "intercept", "folder"}},
		{"required survives", []string{"error", "audit"}, []string{"organization", "intercept", "folder", requiredID}},
		{"exclusions", []string{"error", "health"}, []string{"organization", "folder", "subfolder", "custom"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got []string
			for _, routed := range matchingSinks(chain, func(query string) bool { return query == "" || slices.Contains(tc.filters, query) }) {
				got = append(got, routed.sink.Name)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("routed to %v, want %v", got, tc.want)
			}
		})
	}
}
