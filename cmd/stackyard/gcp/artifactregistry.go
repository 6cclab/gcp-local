package gcp

import (
	"context"
	"net/http"
	"strings"

	"cloud.google.com/go/logging/apiv2/loggingpb"
	"cloud.google.com/go/secretmanager/apiv1/secretmanagerpb"
	"google.golang.org/genproto/googleapis/api/monitoredres"
	"google.golang.org/genproto/googleapis/cloud/audit"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/6cclab/stackyard/pkg/gcp/artifactregistry"
	"github.com/6cclab/stackyard/pkg/gcp/logging"
	"github.com/6cclab/stackyard/pkg/gcp/secretmanager"
)

func registryConnections(e *enforcement, store artifactregistry.ObjectSource, secrets *secretmanager.Service, logs logging.Writer) artifactregistry.Connections {
	c := artifactregistry.Connections{Storage: store}
	if secrets != nil {
		c.Secret = func(ctx context.Context, member, version string) ([]byte, error) {
			if e.on && !e.guard.Allowed(member, "secretmanager.versions.access", version) {
				return nil, status.Errorf(codes.PermissionDenied, "%s needs secretmanager.versions.access on %s.", member, version)
			}
			res, err := secrets.AccessSecretVersion(ctx, &secretmanagerpb.AccessSecretVersionRequest{Name: version})
			return res.GetPayload().GetData(), err
		}
	}
	if e.on {
		c.StorageAccess = e.guard.CheckArtifactImportSource
		c.Authorize = func(r *http.Request, permission, resource string) (int, error) {
			if user, token, ok := r.BasicAuth(); ok && user == "oauth2accesstoken" {
				r = r.Clone(r.Context())
				r.Header.Set("Authorization", "Bearer "+token)
			}
			if resource == "" {
				p, err := e.guard.Principal(r)
				if err != nil {
					return http.StatusUnauthorized, err
				}
				if p.Anonymous() {
					return http.StatusUnauthorized, status.Error(codes.Unauthenticated, "Docker registry credentials are required.")
				}
				return http.StatusOK, nil
			}
			if err := e.guard.CheckHTTP(r, permission, resource, []string{"repositories"}); err != nil {
				code, _ := err.HTTPStatus()
				return code, err
			}
			return http.StatusOK, nil
		}
	}
	if logs != nil {
		c.CleanupAudit = func(events []artifactregistry.CleanupEvent) {
			first := events[0]
			project := strings.SplitN(first.Version, "/", 3)[1]
			const service = "artifactregistry.googleapis.com"
			const method = "google.devtools.artifactregistry.v1.ArtifactRegistry.BatchDeleteVersions"
			repository, _, _ := strings.Cut(first.Version, "/packages/")
			parent := repository + "/packages/-"
			names := make([]any, 0, len(events))
			for _, event := range events {
				names = append(names, event.Version)
			}
			request, _ := structpb.NewStruct(map[string]any{
				"@type":  "type.googleapis.com/google.devtools.artifactregistry.v1.BatchDeleteVersionsRequest",
				"parent": parent, "names": names, "validateOnly": first.DryRun,
			})
			payload, _ := anypb.New(&audit.AuditLog{
				ServiceName: service, MethodName: method, ResourceName: parent, Request: request,
			})
			ts := timestamppb.New(first.Time)
			logs.Write(&loggingpb.LogEntry{
				LogName: "projects/" + project + "/logs/cloudaudit.googleapis.com%2Fdata_access",
				Resource: &monitoredres.MonitoredResource{Type: "audited_resource",
					Labels: map[string]string{"project_id": project, "service": service, "method": method}},
				Timestamp: ts, ReceiveTimestamp: ts, Payload: &loggingpb.LogEntry_ProtoPayload{ProtoPayload: payload},
			})
		}
	}
	return c
}
