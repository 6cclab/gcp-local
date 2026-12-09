package logging

import (
	"context"
	"net/http"
	"strings"
	"time"

	"cloud.google.com/go/logging/apiv2/loggingpb"
	"github.com/google/uuid"
	"google.golang.org/genproto/googleapis/api/monitoredres"
	"google.golang.org/genproto/googleapis/cloud/audit"
	logtype "google.golang.org/genproto/googleapis/logging/type"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/iamcheck"
	"github.com/6cclab/stackyard/pkg/gcp/rest"
)

// Audit attaches Admin Activity logging to REST and unary gRPC handlers.
type Audit struct {
	StateDir string
	Logs     Writer
	Now      func() time.Time
	Tokens   *iamcheck.Tokens
	OnEntry  func(context.Context, string, *loggingpb.LogEntry)
}

func (a Audit) Wrap(next http.Handler) http.Handler {
	if a.Logs == nil && a.OnEntry == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		observer := rest.Observer(func(ctx context.Context, method string, in, out proto.Message, err error) {
			service, resource, ok := iamcheck.AdminActivity(method, in, out)
			if !ok {
				return
			}
			project, ok := gcplocal.ResolveProject(a.StateDir, strings.SplitN(resource, "/", 3)[1])
			if !ok {
				return
			}
			log := &audit.AuditLog{ServiceName: service, MethodName: method, ResourceName: resource}
			if a.Tokens != nil {
				if principal, err := a.Tokens.Resolve(iamcheck.BearerToken(r)); err == nil && !principal.Anonymous() {
					_, email, _ := strings.Cut(principal.Member, ":")
					if email != "" {
						log.AuthenticationInfo = &audit.AuthenticationInfo{PrincipalEmail: email}
					}
				}
			}
			if err != nil {
				log.Status = status.Convert(err).Proto()
			}
			payload, _ := anypb.New(log)
			now := time.Now
			if a.Now != nil {
				now = a.Now
			}
			ts := timestamppb.New(now())
			entry := &loggingpb.LogEntry{
				Severity: logtype.LogSeverity_NOTICE, ReceiveTimestamp: ts,
				LogName:   "projects/" + project + "/logs/cloudaudit.googleapis.com%2Factivity",
				Resource:  &monitoredres.MonitoredResource{Type: "audited_resource", Labels: map[string]string{"project_id": project, "service": service, "method": method}},
				Timestamp: ts, InsertId: uuid.NewString(), Payload: &loggingpb.LogEntry_ProtoPayload{ProtoPayload: payload},
			}
			if a.Logs != nil {
				a.Logs.Write(entry)
			}
			if a.OnEntry != nil {
				a.OnEntry(ctx, project, entry)
			}
		})
		next.ServeHTTP(w, r.WithContext(rest.WithObserver(r.Context(), observer)))
	})
}
