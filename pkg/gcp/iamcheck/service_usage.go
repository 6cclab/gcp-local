package iamcheck

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"strings"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/rest"
)

func (g *Guard) checkService(ctx context.Context, fullMethod string, in proto.Message) error {
	if g.opts.ServiceEnabled == nil || in == nil {
		return nil
	}
	service, _, _ := splitMethod(fullMethod)
	a := apiFor(service)
	name := ""
	if a != nil {
		name = a.prefix
	}
	switch {
	case strings.HasPrefix(service, "google.cloud.workflows.executions."):
		name = "workflowexecutions"
	case strings.HasPrefix(service, "google.firestore."):
		name = "firestore"
	case strings.HasPrefix(service, "google.datastore."):
		name = "datastore"
	case strings.HasPrefix(service, "google.spanner."):
		name = "spanner"
	case strings.HasPrefix(service, "google.bigtable."):
		name = "bigtable"
	case strings.HasPrefix(service, "google.cloud.certificatemanager."):
		name = "certificatemanager"
	case strings.HasPrefix(service, "google.api.apikeys."):
		name = "apikeys"
	case strings.HasPrefix(service, "google.cloud.memorystore."):
		name = "memorystore"
	case strings.HasPrefix(service, "google.cloud.osconfig."):
		name = "osconfig"
	case strings.HasPrefix(service, "google.cloud.datastream."):
		name = "datastream"
	case strings.HasPrefix(service, "google.cloud.vpcaccess."):
		name = "vpcaccess"
	case strings.HasPrefix(service, "google.cloud.networkconnectivity."):
		name = "networkconnectivity"
	case strings.HasPrefix(service, "google.cloud.billing."):
		name = "cloudbilling"
	case strings.HasPrefix(service, "google.cloud.sql.") || strings.HasPrefix(service, "google.cloud.sqladmin."):
		name = "sqladmin"
	case service == "google.iam.v1.IAMPolicy":
		name, _ = ctx.Value(apiHintKey{}).(string)
	}
	if name == "" {
		name, _ = ctx.Value(apiHintKey{}).(string)
	}
	if name == "" || name == "serviceusage" {
		return nil
	}
	resource := resourceName(in)
	if a != nil && a.compute {
		resource = computeResource(in)
	}
	if name == "storage" && g.opts.Bucket != nil {
		if path, ok := strings.CutPrefix(resource, "projects/_/buckets/"); ok {
			bucket, _, _ := strings.Cut(path, "/")
			project, _, _ := g.opts.Bucket(bucket)
			resource = "projects/" + project
		}
	}
	return g.checkServiceResource(name, resource)
}

func (g *Guard) checkServiceResource(name, resource string) error {
	if g.opts.ServiceEnabled == nil {
		return nil
	}
	parts := strings.SplitN(resource, "/", 3)
	if len(parts) < 2 || parts[0] != "projects" || parts[1] == "_" || parts[1] == "-" || parts[1] == "" {
		return nil
	}
	project, ok := g.projectID(parts[1])
	if !ok {
		return nil
	}
	api := name + ".googleapis.com"
	enabled, err := g.opts.ServiceEnabled(project, api)
	if err != nil {
		return status.Error(codes.Internal, "Could not read the project's service state.")
	}
	if enabled {
		return nil
	}
	number := gcplocal.ProjectNumber(project)
	url := "https://console.developers.google.com/apis/api/" + api + "/overview?project=" + number
	message := fmt.Sprintf("%s has not been used in project %s before or it is disabled. Enable it by visiting %s then retry. If you enabled this API recently, wait a few minutes for the action to propagate to our systems and retry.", api, number, url)
	st, err := status.New(codes.PermissionDenied, message).WithDetails(&errdetails.ErrorInfo{
		Reason: "SERVICE_DISABLED", Domain: "googleapis.com",
		Metadata: map[string]string{"service": api, "consumer": "projects/" + number, "activationUrl": url, "containerInfo": number},
	})
	if err != nil {
		return status.Error(codes.PermissionDenied, message)
	}
	return st.Err()
}

func writeRequestStatus(w http.ResponseWriter, err error, grpc bool) {
	if denied, ok := err.(*Error); ok {
		writeDenied(w, denied, grpc)
		return
	}
	if !grpc {
		rest.WriteError(w, err)
		return
	}
	st := status.Convert(err)
	h := w.Header()
	h.Set("Content-Type", "application/grpc")
	h.Set("Grpc-Status", fmt.Sprint(int(st.Code())))
	h.Set("Grpc-Message", encodeGRPCMessage(st.Message()))
	if data, err := proto.Marshal(st.Proto()); err == nil {
		h.Set("Grpc-Status-Details-Bin", base64.RawStdEncoding.EncodeToString(data))
	}
	w.WriteHeader(http.StatusOK)
}

// WrapServiceUsageOnly guards the request's project when API enablement is
// configured independently of IAM for this handler.
func (g *Guard) WrapServiceUsageOnly(next http.Handler, service string, pathProject bool) http.Handler {
	if g.opts.ServiceEnabled == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if pathProject {
			_, tail, ok := strings.Cut("/"+strings.TrimPrefix(r.URL.Path, "/"), "/projects/")
			if ok {
				project, _, _ := strings.Cut(tail, "/")
				if err := g.checkServiceResource(service, "projects/"+project); err != nil {
					rest.WriteError(w, err)
					return
				}
			}
		}
		ctx := context.WithValue(r.Context(), apiHintKey{}, service)
		ctx = rest.WithAuthorizer(ctx, usageAuthorizer{g})
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

type usageAuthorizer struct{ guard *Guard }

func (a usageAuthorizer) Authorize(ctx context.Context, fullMethod string, in proto.Message) error {
	return a.guard.checkService(ctx, fullMethod, in)
}
