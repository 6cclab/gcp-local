package workflows

import (
	"encoding/json"
	"io"
	"net/http"
	"regexp"

	"cloud.google.com/go/workflows/apiv1/workflowspb"
	"cloud.google.com/go/workflows/executions/apiv1/executionspb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
)

var executionCreatePath = regexp.MustCompile(`^/v1/(projects/[^/]+/locations/[^/]+/workflows/[^/]+)/executions$`)

// The public Go execution proto predates the REST history-level field.
func (s *Service) createExecutionREST(w http.ResponseWriter, r *http.Request, parent string) {
	const maxExecutionBody = 1 << 20
	b, err := io.ReadAll(io.LimitReader(r.Body, maxExecutionBody+1))
	if err != nil || len(b) > maxExecutionBody {
		writeStatus(w, status.Error(codes.InvalidArgument, "Couldn't read the execution request."))
		return
	}
	level := workflowspb.ExecutionHistoryLevel_EXECUTION_HISTORY_LEVEL_UNSPECIFIED
	if len(b) > 0 {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(b, &fields); err != nil || fields == nil {
			writeStatus(w, status.Error(codes.InvalidArgument, "The execution request must be a JSON object."))
			return
		}
		for _, key := range []string{"executionHistoryLevel", "execution_history_level"} {
			raw, ok := fields[key]
			if !ok {
				continue
			}
			var options workflowspb.Workflow
			if err := protojson.Unmarshal(append(append([]byte(`{"executionHistoryLevel":`), raw...), '}'), &options); err != nil {
				writeStatus(w, status.Error(codes.InvalidArgument, "Invalid execution history level."))
				return
			}
			level = options.ExecutionHistoryLevel
			if _, ok := workflowspb.ExecutionHistoryLevel_name[int32(level)]; !ok {
				writeStatus(w, status.Error(codes.InvalidArgument, "Invalid execution history level."))
				return
			}
			delete(fields, key)
			b, _ = json.Marshal(fields)
		}
	} else {
		b = []byte("{}")
	}
	ex := &executionspb.Execution{}
	if err := protojson.Unmarshal(b, ex); err != nil {
		writeStatus(w, status.Error(codes.InvalidArgument, err.Error()))
		return
	}
	ex, err = s.createExecution(r.Context(), &executionspb.CreateExecutionRequest{Parent: parent, Execution: ex}, level)
	if err != nil {
		writeStatus(w, err)
		return
	}
	data, err := protojson.Marshal(ex)
	if err != nil {
		writeStatus(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=UTF-8")
	w.Write(data)
}
