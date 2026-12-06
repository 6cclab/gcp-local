package pubsub

import (
	"context"
	"net/http"

	"cloud.google.com/go/iam/apiv1/iampb"
	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	"google.golang.org/genproto/googleapis/api/annotations"
	"google.golang.org/grpc"

	"gcp-local/pkg/gcp/rest"
)

// Handler serves the Pub/Sub API on one port: gRPC for the client libraries
// (PUBSUB_EMULATOR_HOST) and REST under /v1/ for tools like Terraform. The
// HTTP server must accept unencrypted HTTP/2.
func (s *Service) Handler() (http.Handler, error) {
	g := grpc.NewServer()
	pubsubpb.RegisterPublisherServer(g, s)
	pubsubpb.RegisterSubscriberServer(g, s)
	pubsubpb.RegisterSchemaServiceServer(g, s)
	iampb.RegisterIAMPolicyServer(g, s)

	r := &rest.Handler{}
	services := pubsubpb.File_google_pubsub_v1_pubsub_proto.Services()
	if err := r.Register(services.ByName("Publisher"), s); err != nil {
		return nil, err
	}
	if err := r.Register(services.ByName("Subscriber"), s); err != nil {
		return nil, err
	}
	if err := r.Register(pubsubpb.File_google_pubsub_v1_schema_proto.Services().ByName("SchemaService"), s); err != nil {
		return nil, err
	}
	iamPolicy := iampb.File_google_iam_v1_iam_policy_proto.Services().ByName("IAMPolicy")
	if err := r.Register(iamPolicy, s); err != nil {
		return nil, err
	}
	// Pub/Sub's service config also serves getIamPolicy with GET (Terraform
	// uses it); the IAMPolicy proto only annotates POST.
	getRule := &annotations.HttpRule{
		Pattern: &annotations.HttpRule_Get{Get: "/v1/{resource=projects/*/topics/*}:getIamPolicy"},
		AdditionalBindings: []*annotations.HttpRule{
			{Pattern: &annotations.HttpRule_Get{Get: "/v1/{resource=projects/*/subscriptions/*}:getIamPolicy"}},
			{Pattern: &annotations.HttpRule_Get{Get: "/v1/{resource=projects/*/schemas/*}:getIamPolicy"}},
			{Pattern: &annotations.HttpRule_Get{Get: "/v1/{resource=projects/*/snapshots/*}:getIamPolicy"}},
		},
	}
	if err := r.AddRule(iamPolicy.Methods().ByName("GetIamPolicy"), getRule, s); err != nil {
		return nil, err
	}
	mux := rest.Mux(g, r)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mux.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), endpointHostKey{}, r.Host)))
	}), nil
}
