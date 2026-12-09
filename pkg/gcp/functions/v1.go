package functions

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	fnv1 "cloud.google.com/go/functions/apiv1/functionspb"
	"cloud.google.com/go/functions/apiv2/functionspb"
	"cloud.google.com/go/iam/apiv1/iampb"
	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/6cclab/stackyard/pkg/gcp/rest"
)

type functionsV1 struct {
	fnv1.UnimplementedCloudFunctionsServiceServer
	s *Service
}

func (v functionsV1) CreateFunction(ctx context.Context, r *fnv1.CreateFunctionRequest) (*longrunningpb.Operation, error) {
	id, ok := strings.CutPrefix(r.GetFunction().GetName(), r.GetLocation()+"/functions/")
	if !ok {
		return nil, status.Error(codes.InvalidArgument, "Function name must match the location.")
	}
	f, err := v.toV2(r.GetFunction())
	if err != nil {
		return nil, err
	}
	op, err := v.s.CreateFunction(ctx, &functionspb.CreateFunctionRequest{Parent: r.Location, FunctionId: id, Function: f})
	return v.operation(op, err)
}

func (v functionsV1) UpdateFunction(ctx context.Context, r *fnv1.UpdateFunctionRequest) (*longrunningpb.Operation, error) {
	old, err := v.GetFunction(ctx, &fnv1.GetFunctionRequest{Name: r.GetFunction().GetName()})
	if err != nil {
		return nil, err
	}
	in := r.GetFunction()
	if paths := r.GetUpdateMask().GetPaths(); len(paths) > 0 {
		if err := rest.ApplyMask(old, in, paths, "status", "version_id", "update_time"); err != nil {
			return nil, err
		}
		in = old
	}
	f, err := v.toV2(in)
	if err != nil {
		return nil, err
	}
	op, err := v.s.UpdateFunction(ctx, &functionspb.UpdateFunctionRequest{Function: f})
	return v.operation(op, err)
}

func (v functionsV1) GetFunction(ctx context.Context, r *fnv1.GetFunctionRequest) (*fnv1.CloudFunction, error) {
	f, err := v.s.GetFunction(ctx, &functionspb.GetFunctionRequest{Name: r.Name})
	if err != nil {
		return nil, err
	}
	if f.Environment != functionspb.Environment_GEN_1 {
		return nil, status.Error(codes.NotFound, "Function not found.")
	}
	return fromV2(f), nil
}

func (v functionsV1) ListFunctions(ctx context.Context, r *fnv1.ListFunctionsRequest) (*fnv1.ListFunctionsResponse, error) {
	list, err := v.s.ListFunctions(ctx, &functionspb.ListFunctionsRequest{Parent: r.Parent, Filter: "environment=GEN_1", PageSize: r.PageSize, PageToken: r.PageToken})
	if err != nil {
		return nil, err
	}
	out := &fnv1.ListFunctionsResponse{NextPageToken: list.NextPageToken}
	for _, f := range list.Functions {
		out.Functions = append(out.Functions, fromV2(f))
	}
	return out, nil
}

func (v functionsV1) DeleteFunction(ctx context.Context, r *fnv1.DeleteFunctionRequest) (*longrunningpb.Operation, error) {
	if _, err := v.GetFunction(ctx, &fnv1.GetFunctionRequest{Name: r.Name}); err != nil {
		return nil, err
	}
	op, err := v.s.DeleteFunction(ctx, &functionspb.DeleteFunctionRequest{Name: r.Name})
	return v.operation(op, err)
}

func (v functionsV1) GenerateUploadUrl(ctx context.Context, r *fnv1.GenerateUploadUrlRequest) (*fnv1.GenerateUploadUrlResponse, error) {
	out, err := v.s.GenerateUploadUrl(ctx, &functionspb.GenerateUploadUrlRequest{Parent: r.Parent})
	if err != nil {
		return nil, err
	}
	return &fnv1.GenerateUploadUrlResponse{UploadUrl: out.UploadUrl}, nil
}

func (v functionsV1) GetIamPolicy(ctx context.Context, r *iampb.GetIamPolicyRequest) (*iampb.Policy, error) {
	if _, err := v.GetFunction(ctx, &fnv1.GetFunctionRequest{Name: r.Resource}); err != nil {
		return nil, err
	}
	return v.s.GetIamPolicy(ctx, r)
}

func (v functionsV1) SetIamPolicy(ctx context.Context, r *iampb.SetIamPolicyRequest) (*iampb.Policy, error) {
	if _, err := v.GetFunction(ctx, &fnv1.GetFunctionRequest{Name: r.Resource}); err != nil {
		return nil, err
	}
	return v.s.SetIamPolicy(ctx, r)
}

func (v functionsV1) TestIamPermissions(ctx context.Context, r *iampb.TestIamPermissionsRequest) (*iampb.TestIamPermissionsResponse, error) {
	if _, err := v.GetFunction(ctx, &fnv1.GetFunctionRequest{Name: r.Resource}); err != nil {
		return nil, err
	}
	return v.s.TestIamPermissions(ctx, r)
}

func (v functionsV1) GetOperation(ctx context.Context, r *longrunningpb.GetOperationRequest) (*longrunningpb.Operation, error) {
	op, err := v.s.GetOperation(ctx, r)
	return v.operation(op, err)
}

func (v functionsV1) operation(op *longrunningpb.Operation, err error) (*longrunningpb.Operation, error) {
	if err != nil {
		return nil, err
	}
	var md functionspb.OperationMetadata
	if op.GetMetadata().UnmarshalTo(&md) != nil || md.ApiVersion != "v1" {
		return nil, status.Error(codes.NotFound, "Operation not found.")
	}
	meta := &fnv1.OperationMetadataV1{Target: md.Target, UpdateTime: md.CreateTime}
	if md.EndTime != nil {
		meta.UpdateTime = md.EndTime
	}
	switch md.Verb {
	case "create":
		meta.Type = fnv1.OperationType_CREATE_FUNCTION
	case "update":
		meta.Type = fnv1.OperationType_UPDATE_FUNCTION
	case "delete":
		meta.Type = fnv1.OperationType_DELETE_FUNCTION
	}
	op.Metadata, _ = anypb.New(meta)
	var f functionspb.Function
	if op.GetResponse() != nil && op.GetResponse().UnmarshalTo(&f) == nil {
		res := fromV2(&f)
		meta.VersionId = res.VersionId
		meta.BuildName = res.BuildName
		op.Metadata, _ = anypb.New(meta)
		response, _ := anypb.New(res)
		op.Result = &longrunningpb.Operation_Response{Response: response}
	}
	return op, nil
}

func (v functionsV1) toV2(in *fnv1.CloudFunction) (*functionspb.Function, error) {
	n, err := parseFunctionName(in.GetName())
	if err != nil {
		return nil, err
	}
	entry := in.EntryPoint
	if entry == "" {
		entry = n.ID
	}
	serviceAccount := in.ServiceAccountEmail
	if serviceAccount == "" {
		serviceAccount = n.Project + "@appspot.gserviceaccount.com"
	}
	env := in.GetEnvironmentVariables()
	if v.s.opts.RuntimeConfig != nil {
		config, err := v.s.opts.RuntimeConfig(n.Project)
		if err != nil {
			return nil, err
		}
		if len(config) > 0 {
			cloned := map[string]string{}
			for k, value := range env {
				cloned[k] = value
			}
			encoded, err := json.Marshal(config)
			if err != nil {
				return nil, err
			}
			cloned["CLOUD_RUNTIME_CONFIG"] = string(encoded)
			env = cloned
		}
	}
	archive := in.GetSourceArchiveUrl()
	if upload := in.GetSourceUploadUrl(); upload != "" {
		u, err := url.Parse(upload)
		base, baseErr := url.Parse(v.s.opts.StorageURL)
		if err != nil || baseErr != nil || u.Host != base.Host || u.Scheme != base.Scheme {
			return nil, status.Error(codes.InvalidArgument, "Use a source upload URL generated by gcp-local.")
		}
		archive = "gs://" + strings.TrimPrefix(u.Path, "/")
	}
	archive, ok := strings.CutPrefix(archive, "gs://")
	bucket, object, hasObject := strings.Cut(archive, "/")
	if !ok || !hasObject {
		return nil, status.Error(codes.InvalidArgument, "The function needs a Cloud Storage source archive.")
	}
	f := &functionspb.Function{
		Name: in.Name, Description: in.Description, Labels: in.Labels, Environment: functionspb.Environment_GEN_1,
		BuildConfig: &functionspb.BuildConfig{
			Runtime: in.Runtime, EntryPoint: entry, EnvironmentVariables: in.BuildEnvironmentVariables, DockerRepository: in.DockerRepository,
			ServiceAccount: in.BuildServiceAccount, WorkerPool: in.BuildWorkerPool,
			Source: &functionspb.Source{Source: &functionspb.Source_StorageSource{StorageSource: &functionspb.StorageSource{Bucket: bucket, Object: object}}},
		},
		ServiceConfig: &functionspb.ServiceConfig{
			ServiceAccountEmail: serviceAccount, EnvironmentVariables: env, TimeoutSeconds: int32(in.Timeout.GetSeconds()),
			MaxInstanceCount: in.MaxInstances, MinInstanceCount: in.MinInstances, MaxInstanceRequestConcurrency: 1,
			IngressSettings: functionspb.ServiceConfig_IngressSettings(in.IngressSettings), VpcConnector: in.VpcConnector,
			VpcConnectorEgressSettings: functionspb.ServiceConfig_VpcConnectorEgressSettings(in.VpcConnectorEgressSettings),
		},
	}
	if in.AvailableMemoryMb != 0 {
		f.ServiceConfig.AvailableMemory = fmt.Sprintf("%dM", in.AvailableMemoryMb)
	}
	for _, secret := range in.SecretEnvironmentVariables {
		f.ServiceConfig.SecretEnvironmentVariables = append(f.ServiceConfig.SecretEnvironmentVariables, &functionspb.SecretEnvVar{Key: secret.Key, ProjectId: secret.ProjectId, Secret: secret.Secret, Version: secret.Version})
	}
	if in.GetEventTrigger() != nil {
		f.EventTrigger, err = v1Trigger(in.GetEventTrigger())
	}
	return f, err
}

func fromV2(f *functionspb.Function) *fnv1.CloudFunction {
	b, s := f.GetBuildConfig(), f.GetServiceConfig()
	memory, _ := strconv.ParseInt(strings.TrimSuffix(s.GetAvailableMemory(), "M"), 10, 32)
	revision := strings.Split(s.GetRevision(), "-")
	var version int64
	if len(revision) >= 3 {
		version, _ = strconv.ParseInt(revision[len(revision)-2], 10, 64)
	}
	src := b.GetSource().GetStorageSource()
	env := map[string]string{}
	for k, value := range s.GetEnvironmentVariables() {
		if k != "CLOUD_RUNTIME_CONFIG" {
			env[k] = value
		}
	}
	out := &fnv1.CloudFunction{
		Name: f.Name, Description: f.Description, Labels: f.Labels, UpdateTime: f.UpdateTime,
		EntryPoint: b.GetEntryPoint(), Runtime: b.GetRuntime(), BuildEnvironmentVariables: b.GetEnvironmentVariables(),
		BuildName: b.GetBuild(), DockerRepository: b.GetDockerRepository(), BuildServiceAccount: b.GetServiceAccount(), BuildWorkerPool: b.GetWorkerPool(),
		SourceCode:          &fnv1.CloudFunction_SourceArchiveUrl{SourceArchiveUrl: "gs://" + src.GetBucket() + "/" + src.GetObject()},
		ServiceAccountEmail: s.GetServiceAccountEmail(), EnvironmentVariables: env, Timeout: &durationpb.Duration{Seconds: int64(s.GetTimeoutSeconds())},
		AvailableMemoryMb: int32(memory), MaxInstances: s.GetMaxInstanceCount(), MinInstances: s.GetMinInstanceCount(), VersionId: version,
		IngressSettings: fnv1.CloudFunction_IngressSettings(s.GetIngressSettings()), VpcConnector: s.GetVpcConnector(),
		VpcConnectorEgressSettings: fnv1.CloudFunction_VpcConnectorEgressSettings(s.GetVpcConnectorEgressSettings()),
	}
	switch f.State {
	case functionspb.Function_ACTIVE:
		out.Status = fnv1.CloudFunctionStatus_ACTIVE
	case functionspb.Function_DEPLOYING:
		out.Status = fnv1.CloudFunctionStatus_DEPLOY_IN_PROGRESS
	case functionspb.Function_DELETING:
		out.Status = fnv1.CloudFunctionStatus_DELETE_IN_PROGRESS
	default:
		out.Status = fnv1.CloudFunctionStatus_OFFLINE
	}
	for _, secret := range s.GetSecretEnvironmentVariables() {
		out.SecretEnvironmentVariables = append(out.SecretEnvironmentVariables, &fnv1.SecretEnvVar{Key: secret.Key, ProjectId: secret.ProjectId, Secret: secret.Secret, Version: secret.Version})
	}
	if e := f.GetEventTrigger(); e != nil {
		out.Trigger = &fnv1.CloudFunction_EventTrigger{EventTrigger: legacyTrigger(f, e)}
	} else {
		out.Trigger = &fnv1.CloudFunction_HttpsTrigger{HttpsTrigger: &fnv1.HttpsTrigger{Url: f.Url}}
	}
	return out
}

var legacyEventTypes = map[string]string{
	"google.pubsub.topic.publish":                          "google.cloud.pubsub.topic.v1.messagePublished",
	"google.storage.object.finalize":                       "google.cloud.storage.object.v1.finalized",
	"google.storage.object.delete":                         "google.cloud.storage.object.v1.deleted",
	"google.storage.object.archive":                        "google.cloud.storage.object.v1.archived",
	"google.storage.object.metadataUpdate":                 "google.cloud.storage.object.v1.metadataUpdated",
	"providers/cloud.firestore/eventTypes/document.create": "google.cloud.firestore.document.v1.created",
	"providers/cloud.firestore/eventTypes/document.update": "google.cloud.firestore.document.v1.updated",
	"providers/cloud.firestore/eventTypes/document.delete": "google.cloud.firestore.document.v1.deleted",
	"providers/cloud.firestore/eventTypes/document.write":  "google.cloud.firestore.document.v1.written",
}

func v1Trigger(in *fnv1.EventTrigger) (*functionspb.EventTrigger, error) {
	typeName := in.EventType
	switch typeName {
	case "providers/cloud.pubsub/eventTypes/topic.publish":
		typeName = "google.pubsub.topic.publish"
	case "providers/cloud.storage/eventTypes/object.change":
		typeName = "google.storage.object.finalize"
	}
	t := &functionspb.EventTrigger{EventType: legacyEventTypes[typeName]}
	switch {
	case typeName == "google.pubsub.topic.publish":
		t.PubsubTopic = in.Resource
	case strings.HasPrefix(typeName, "google.storage.object."):
		_, bucket, _ := strings.Cut(in.Resource, "/buckets/")
		if bucket == "" {
			bucket = in.Resource
		}
		t.EventFilters = []*functionspb.EventFilter{{Attribute: "bucket", Value: bucket}}
	case strings.HasPrefix(typeName, "providers/cloud.firestore/"):
		parent, document, ok := strings.Cut(in.Resource, "/documents/")
		_, db, _ := strings.Cut(parent, "/databases/")
		if !ok || db == "" {
			return nil, status.Error(codes.InvalidArgument, "Invalid Firestore event resource.")
		}
		t.EventFilters = []*functionspb.EventFilter{{Attribute: "database", Value: db}, {Attribute: "document", Value: document, Operator: "match-path-pattern"}}
	}
	if t.EventType == "" {
		return nil, status.Errorf(codes.Unimplemented, "Event type %s is not supported.", in.EventType)
	}
	if in.GetFailurePolicy().GetRetry() != nil {
		t.RetryPolicy = functionspb.EventTrigger_RETRY_POLICY_RETRY
	}
	return t, nil
}

func legacyTrigger(f *functionspb.Function, in *functionspb.EventTrigger) *fnv1.EventTrigger {
	out := &fnv1.EventTrigger{}
	for name, modern := range legacyEventTypes {
		if in.EventType == modern {
			out.EventType = name
			break
		}
	}
	switch {
	case in.EventType == pubsubEvent:
		out.Resource = in.PubsubTopic
		out.Service = "pubsub.googleapis.com"
	case triggerBucket(in) != "":
		out.Resource = "projects/_/buckets/" + triggerBucket(in)
		out.Service = "storage.googleapis.com"
	default:
		t, _ := firestoreTrigger(in)
		n, _ := parseFunctionName(f.Name)
		out.Resource = "projects/" + n.Project + "/databases/" + t.Database + "/documents/" + t.Document
		out.Service = "firestore.googleapis.com"
	}
	if in.RetryPolicy == functionspb.EventTrigger_RETRY_POLICY_RETRY {
		out.FailurePolicy = &fnv1.FailurePolicy{Action: &fnv1.FailurePolicy_Retry_{Retry: &fnv1.FailurePolicy_Retry{}}}
	}
	return out
}
