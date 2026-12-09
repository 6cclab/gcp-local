package lro

import (
	"context"

	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"google.golang.org/genproto/googleapis/api/annotations"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/6cclab/stackyard/pkg/gcp/rest"
)

// RegisterRegionalREST adds the Operations bindings supplied by regional APIs'
// service configs. The Operations proto itself only annotates /v1/operations.
func (st *Store) RegisterRegionalREST(h *rest.Handler, cancel bool) error {
	const name = "/v1/{name=projects/*/locations/*/operations/*}"
	methods := longrunningpb.File_google_longrunning_operations_proto.Services().ByName("Operations").Methods()
	if err := h.AddRule(methods.ByName("GetOperation"), &annotations.HttpRule{Pattern: &annotations.HttpRule_Get{Get: name}}, st); err != nil {
		return err
	}
	if err := h.AddRule(methods.ByName("ListOperations"), &annotations.HttpRule{Pattern: &annotations.HttpRule_Get{Get: "/v1/{name=projects/*/locations/*}/operations"}}, st); err != nil {
		return err
	}
	finished := finishedOperations{st}
	if err := h.AddRule(methods.ByName("DeleteOperation"), &annotations.HttpRule{Pattern: &annotations.HttpRule_Delete{Delete: name}}, finished); err != nil {
		return err
	}
	if cancel {
		return h.AddRule(methods.ByName("CancelOperation"), &annotations.HttpRule{Pattern: &annotations.HttpRule_Post{Post: name + ":cancel"}, Body: "*"}, finished)
	}
	return nil
}

// These APIs finish every operation in the request that creates it.
type finishedOperations struct{ *Store }

func (st finishedOperations) DeleteOperation(_ context.Context, r *longrunningpb.DeleteOperationRequest) (*emptypb.Empty, error) {
	st.Lock.Lock()
	defer st.Lock.Unlock()
	db, err := st.projectDB(r.GetName(), 6)
	if err != nil {
		return nil, err
	}
	_, err = db.Exec(`DELETE FROM `+st.Table+` WHERE name = ?`, r.GetName())
	return &emptypb.Empty{}, err
}

func (st finishedOperations) CancelOperation(ctx context.Context, r *longrunningpb.CancelOperationRequest) (*emptypb.Empty, error) {
	op, err := st.GetOperation(ctx, &longrunningpb.GetOperationRequest{Name: r.GetName()})
	if err != nil {
		return nil, err
	}
	if !op.GetDone() {
		return nil, status.Error(codes.FailedPrecondition, "The operation has not finished.")
	}
	return &emptypb.Empty{}, nil
}
