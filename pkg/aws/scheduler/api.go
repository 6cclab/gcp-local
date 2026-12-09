// Package scheduler implements Amazon EventBridge Scheduler.
package scheduler

import (
	"encoding/json"
	"net/http"
	"strconv"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

type empty struct{}

type window struct {
	Mode                   string
	MaximumWindowInMinutes int `json:",omitempty"`
}

type retryPolicy struct {
	MaximumEventAgeInSeconds *int `json:",omitempty"`
	MaximumRetryAttempts     *int `json:",omitempty"`
}

func (p *retryPolicy) limits() (maxRetries, maxAge int) {
	maxRetries, maxAge = 185, 86400
	if p == nil {
		return maxRetries, maxAge
	}
	if p.MaximumRetryAttempts != nil {
		maxRetries = *p.MaximumRetryAttempts
	}
	if p.MaximumEventAgeInSeconds != nil {
		maxAge = *p.MaximumEventAgeInSeconds
	}
	return maxRetries, maxAge
}

type target struct {
	Arn                         string
	RoleArn                     string
	Input                       *string                              `json:",omitempty"`
	RetryPolicy                 *retryPolicy                         `json:",omitempty"`
	DeadLetterConfig            *struct{ Arn string }                `json:",omitempty"`
	SqsParameters               *struct{ MessageGroupId string }     `json:",omitempty"`
	KinesisParameters           *struct{ PartitionKey string }       `json:",omitempty"`
	EventBridgeParameters       *struct{ DetailType, Source string } `json:",omitempty"`
	EcsParameters               map[string]any                       `json:",omitempty"`
	SageMakerPipelineParameters map[string]any                       `json:",omitempty"`
}

type schedule struct {
	Name                       string
	GroupName                  string `json:",omitempty"`
	ScheduleExpression         string
	ScheduleExpressionTimezone string         `json:",omitempty"`
	State                      string         `json:",omitempty"`
	Description                string         `json:",omitempty"`
	KmsKeyArn                  string         `json:",omitempty"`
	ActionAfterCompletion      string         `json:",omitempty"`
	StartDate                  *protocol.Time `json:",omitempty"`
	EndDate                    *protocol.Time `json:",omitempty"`
	FlexibleTimeWindow         *window
	Target                     *target
}

type putInput struct {
	schedule
	ClientToken string `json:",omitempty"`
}

type scheduleKey struct {
	Name        string
	GroupName   string `json:",omitempty"`
	ClientToken string `json:",omitempty"`
}

type scheduleOutput struct {
	ScheduleArn string
}

type scheduleView struct {
	schedule
	Arn                  string
	CreationDate         protocol.Time
	LastModificationDate protocol.Time
}

type listInput struct {
	NamePrefix string `json:",omitempty"`
	GroupName  string `json:",omitempty"`
	State      string `json:",omitempty"`
	NextToken  string `json:",omitempty"`
	MaxResults int    `json:",omitempty"`
}

type scheduleSummary struct {
	Arn, Name, GroupName, State        string
	CreationDate, LastModificationDate protocol.Time
	Target                             struct{ Arn string }
}

type listSchedulesOutput struct {
	Schedules []scheduleSummary
	NextToken string `json:",omitempty"`
}

type tag struct{ Key, Value string }

type groupInput struct {
	GroupName   string `json:",omitempty"`
	Name        string
	ClientToken string `json:",omitempty"`
	Tags        []tag  `json:",omitempty"`
}

type groupView struct {
	Arn, Name, State                   string
	CreationDate, LastModificationDate protocol.Time
}

type groupOutput struct{ ScheduleGroupArn string }

type listGroupsOutput struct {
	ScheduleGroups []groupView
	NextToken      string `json:",omitempty"`
}

type tagInput struct {
	ResourceArn string
	Tags        []tag    `json:",omitempty"`
	TagKeys     []string `json:",omitempty"`
}

type tagOutput struct{ Tags []tag }

func (s *Service) register() {
	protocol.Register(s.table, "CreateSchedule", s.createSchedule)
	protocol.Register(s.table, "UpdateSchedule", s.updateSchedule)
	protocol.Register(s.table, "GetSchedule", s.getSchedule)
	protocol.Register(s.table, "DeleteSchedule", s.deleteSchedule)
	protocol.Register(s.table, "ListSchedules", s.listSchedules)
	protocol.Register(s.table, "CreateScheduleGroup", s.createGroup)
	protocol.Register(s.table, "GetScheduleGroup", s.getGroup)
	protocol.Register(s.table, "DeleteScheduleGroup", s.deleteGroup)
	protocol.Register(s.table, "ListScheduleGroups", s.listGroups)
	protocol.Register(s.table, "TagResource", s.tagResource)
	protocol.Register(s.table, "UntagResource", s.untagResource)
	protocol.Register(s.table, "ListTagsForResource", s.listTags)
}

func (s *Service) Handler() http.Handler {
	mux := http.NewServeMux()
	for _, route := range []struct {
		pattern, operation, label string
	}{
		{"POST /schedules/{Name}", "CreateSchedule", "Name"},
		{"PUT /schedules/{Name}", "UpdateSchedule", "Name"},
		{"GET /schedules/{Name}", "GetSchedule", "Name"},
		{"DELETE /schedules/{Name}", "DeleteSchedule", "Name"},
		{"GET /schedules", "ListSchedules", ""},
		{"POST /schedule-groups/{Name}", "CreateScheduleGroup", "Name"},
		{"GET /schedule-groups/{Name}", "GetScheduleGroup", "Name"},
		{"DELETE /schedule-groups/{Name}", "DeleteScheduleGroup", "Name"},
		{"GET /schedule-groups", "ListScheduleGroups", ""},
		{"POST /tags/{ResourceArn}", "TagResource", "ResourceArn"},
		{"DELETE /tags/{ResourceArn}", "UntagResource", "ResourceArn"},
		{"GET /tags/{ResourceArn}", "ListTagsForResource", "ResourceArn"},
	} {
		mux.HandleFunc(route.pattern, func(w http.ResponseWriter, r *http.Request) {
			writeError := func(err error) { protocol.WriteJSONError(w, "application/json", protocol.AsError(err)) }
			fields := map[string]any{}
			if r.ContentLength != 0 {
				if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&fields); err != nil {
					writeError(invalid("Invalid request body: %v", err))
					return
				}
				if fields == nil {
					fields = map[string]any{}
				}
			}
			if route.label != "" {
				fields[route.label] = r.PathValue(route.label)
			}
			query := r.URL.Query()
			for key, field := range map[string]string{
				"groupName": "GroupName", "ScheduleGroup": "GroupName", "NamePrefix": "NamePrefix",
				"NextToken": "NextToken", "State": "State", "clientToken": "ClientToken",
			} {
				if query.Has(key) {
					fields[field] = query.Get(key)
				}
			}
			if query.Has("TagKeys") {
				fields["TagKeys"] = query["TagKeys"]
			}
			if query.Has("MaxResults") {
				n, err := strconv.Atoi(query.Get("MaxResults"))
				if err != nil || n < 1 {
					writeError(invalid("Invalid MaxResults"))
					return
				}
				fields["MaxResults"] = n
			}
			body, err := json.Marshal(fields)
			if err != nil {
				writeError(err)
				return
			}
			out, err := s.table.CallJSON(r.Context(), route.operation, body)
			if err != nil {
				writeError(err)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-Amzn-RequestId", protocol.RequestID())
			w.Write(out)
		})
	}
	return mux
}
