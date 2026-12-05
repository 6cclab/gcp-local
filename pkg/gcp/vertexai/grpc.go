package vertexai

import (
	"context"
	"encoding/json"
	"maps"
	"path"
	"slices"

	pb "cloud.google.com/go/aiplatform/apiv1/aiplatformpb"
	beta "cloud.google.com/go/aiplatform/apiv1beta1/aiplatformpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

type grpcV1 struct {
	pb.UnimplementedPredictionServiceServer
	pb.UnimplementedLlmUtilityServiceServer
	pb.UnimplementedModelGardenServiceServer
	service *Service
}

type grpcBeta struct {
	beta.UnimplementedPredictionServiceServer
	beta.UnimplementedLlmUtilityServiceServer
	beta.UnimplementedModelGardenServiceServer
	service *Service
}

func grpcRequest(msg proto.Message) (object, error) {
	var request object
	data, err := protojson.Marshal(msg)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if err := json.Unmarshal(data, &request); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	return request, nil
}

func grpcResponse(value object, msg proto.Message) error {
	data, err := json.Marshal(value)
	if err != nil {
		return status.Error(codes.Internal, err.Error())
	}
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(data, msg); err != nil {
		return status.Error(codes.Internal, err.Error())
	}
	return nil
}

func grpcError(err *apiError) error {
	if err == nil {
		return nil
	}
	code := codes.InvalidArgument
	switch err.code {
	case 404:
		code = codes.NotFound
	case 503:
		code = codes.Unavailable
	}
	return status.Error(code, err.message)
}

func grpcUnary[T proto.Message](ctx context.Context, s *Service, action, model string, input proto.Message, output T) (T, error) {
	var zero T
	request, err := grpcRequest(input)
	if err != nil {
		return zero, err
	}
	value, failure := s.unary(ctx, "v1beta1", path.Base(model), action, request)
	if failure != nil {
		return zero, grpcError(failure)
	}
	if err := grpcResponse(value, output); err != nil {
		return zero, err
	}
	return output, nil
}

func grpcStream[T proto.Message](ctx context.Context, s *Service, model string, input proto.Message, newResponse func() T, send func(T) error) error {
	req, err := grpcRequest(input)
	if err != nil {
		return err
	}
	if err := validateContents(req, true); err != nil {
		return grpcError(err)
	}
	model = path.Base(model)
	meta := s.metadata(model, req)
	return grpcError(s.generate(ctx, model, req, true, func(chunk completion) error {
		response := newResponse()
		if err := grpcResponse(vertexResponse("v1beta1", meta, chunk), response); err != nil {
			return err
		}
		return send(response)
	}))
}

func (g *grpcV1) GenerateContent(ctx context.Context, req *pb.GenerateContentRequest) (*pb.GenerateContentResponse, error) {
	return grpcUnary(ctx, g.service, "generateContent", req.GetModel(), req, &pb.GenerateContentResponse{})
}

func (g *grpcV1) Predict(ctx context.Context, req *pb.PredictRequest) (*pb.PredictResponse, error) {
	return grpcUnary(ctx, g.service, "predict", req.GetEndpoint(), req, &pb.PredictResponse{})
}

func (g *grpcV1) CountTokens(ctx context.Context, req *pb.CountTokensRequest) (*pb.CountTokensResponse, error) {
	return grpcUnary(ctx, g.service, "countTokens", req.GetModel(), req, &pb.CountTokensResponse{})
}

func (g *grpcV1) ComputeTokens(ctx context.Context, req *pb.ComputeTokensRequest) (*pb.ComputeTokensResponse, error) {
	return grpcUnary(ctx, g.service, "computeTokens", req.GetModel(), req, &pb.ComputeTokensResponse{})
}

func (g *grpcV1) StreamGenerateContent(req *pb.GenerateContentRequest, stream pb.PredictionService_StreamGenerateContentServer) error {
	return grpcStream(stream.Context(), g.service, req.GetModel(), req, func() *pb.GenerateContentResponse {
		return &pb.GenerateContentResponse{}
	}, stream.Send)
}

func (g *grpcBeta) GenerateContent(ctx context.Context, req *beta.GenerateContentRequest) (*beta.GenerateContentResponse, error) {
	return grpcUnary(ctx, g.service, "generateContent", req.GetModel(), req, &beta.GenerateContentResponse{})
}

func (g *grpcBeta) Predict(ctx context.Context, req *beta.PredictRequest) (*beta.PredictResponse, error) {
	return grpcUnary(ctx, g.service, "predict", req.GetEndpoint(), req, &beta.PredictResponse{})
}

func (g *grpcBeta) CountTokens(ctx context.Context, req *beta.CountTokensRequest) (*beta.CountTokensResponse, error) {
	return grpcUnary(ctx, g.service, "countTokens", req.GetModel(), req, &beta.CountTokensResponse{})
}

func (g *grpcBeta) ComputeTokens(ctx context.Context, req *beta.ComputeTokensRequest) (*beta.ComputeTokensResponse, error) {
	return grpcUnary(ctx, g.service, "computeTokens", req.GetModel(), req, &beta.ComputeTokensResponse{})
}

func (g *grpcBeta) StreamGenerateContent(req *beta.GenerateContentRequest, stream beta.PredictionService_StreamGenerateContentServer) error {
	return grpcStream(stream.Context(), g.service, req.GetModel(), req, func() *beta.GenerateContentResponse {
		return &beta.GenerateContentResponse{}
	}, stream.Send)
}

func (g *grpcV1) GetPublisherModel(_ context.Context, req *pb.GetPublisherModelRequest) (*pb.PublisherModel, error) {
	name, err := g.service.publisherModel(path.Base(req.GetName()))
	if err != nil {
		return nil, grpcError(err)
	}
	return &pb.PublisherModel{Name: name}, nil
}

func (g *grpcBeta) GetPublisherModel(_ context.Context, req *beta.GetPublisherModelRequest) (*beta.PublisherModel, error) {
	name, err := g.service.publisherModel(path.Base(req.GetName()))
	if err != nil {
		return nil, grpcError(err)
	}
	return &beta.PublisherModel{Name: name}, nil
}

func (g *grpcBeta) ListPublisherModels(_ context.Context, req *beta.ListPublisherModelsRequest) (*beta.ListPublisherModelsResponse, error) {
	if req.GetParent() != "publishers/google" {
		return nil, status.Error(codes.NotFound, "Publisher was not found.")
	}
	res := &beta.ListPublisherModelsResponse{}
	for _, name := range slices.Sorted(maps.Keys(g.service.config.Models)) {
		res.PublisherModels = append(res.PublisherModels, &beta.PublisherModel{Name: publisherName(name)})
	}
	return res, nil
}
