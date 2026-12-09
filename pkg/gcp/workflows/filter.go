package workflows

import (
	"strings"

	"cloud.google.com/go/workflows/apiv1/workflowspb"
	"cloud.google.com/go/workflows/executions/apiv1/executionspb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/6cclab/stackyard/pkg/gcp/secretmanager"
)

var workflowFilterSchema = secretmanager.Schema{
	Fields: map[string]secretmanager.Kind{
		"name": secretmanager.String, "state": secretmanager.String,
		"createTime": secretmanager.Timestamp, "create_time": secretmanager.Timestamp,
		"updateTime": secretmanager.Timestamp, "update_time": secretmanager.Timestamp,
	},
	Prefixes: map[string]secretmanager.Kind{"labels.": secretmanager.String},
}

var executionFilterSchema = secretmanager.Schema{
	Fields: map[string]secretmanager.Kind{
		"name": secretmanager.String, "state": secretmanager.String,
		"createTime": secretmanager.Timestamp, "create_time": secretmanager.Timestamp,
		"startTime": secretmanager.Timestamp, "start_time": secretmanager.Timestamp,
		"endTime": secretmanager.Timestamp, "end_time": secretmanager.Timestamp,
		"workflowRevisionId": secretmanager.String, "workflow_revision_id": secretmanager.String,
	},
	Prefixes: map[string]secretmanager.Kind{"labels.": secretmanager.String},
}

type filterFields struct {
	name, state, revision            string
	created, updated, started, ended *timestamppb.Timestamp
	labels                           map[string]string
}

func (r filterFields) Field(path string) (secretmanager.Value, bool) {
	if label, ok := strings.CutPrefix(path, "labels."); ok {
		val, exists := r.labels[label]
		return secretmanager.Value{S: val}, exists
	}
	var ts *timestamppb.Timestamp
	switch path {
	case "name":
		return secretmanager.Value{S: r.name}, true
	case "state":
		return secretmanager.Value{S: r.state}, true
	case "workflowRevisionId", "workflow_revision_id":
		return secretmanager.Value{S: r.revision}, r.revision != ""
	case "createTime", "create_time":
		ts = r.created
	case "updateTime", "update_time":
		ts = r.updated
	case "startTime", "start_time":
		ts = r.started
	case "endTime", "end_time":
		ts = r.ended
	}
	if ts == nil {
		return secretmanager.Value{}, false
	}
	return secretmanager.Value{Kind: secretmanager.Timestamp, T: ts.AsTime()}, true
}

func workflowFields(w *workflowspb.Workflow) filterFields {
	return filterFields{name: w.Name, state: w.State.String(), created: w.CreateTime, updated: w.UpdateTime, labels: w.Labels}
}

func executionFields(e *executionspb.Execution) filterFields {
	// Executions start immediately. The Go proto has no create_time field.
	return filterFields{name: e.Name, state: e.State.String(), revision: e.WorkflowRevisionId, created: e.StartTime, started: e.StartTime, ended: e.EndTime, labels: e.Labels}
}

func filterItems[T any](all []T, expression string, schema secretmanager.Schema, fields func(T) filterFields) ([]T, error) {
	filter, err := secretmanager.ParseFilter(expression, schema)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if filter == nil {
		return all, nil
	}
	out := all[:0]
	for _, item := range all {
		if filter.Match(fields(item)) {
			out = append(out, item)
		}
	}
	return out, nil
}
