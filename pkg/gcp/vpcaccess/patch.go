package vpcaccess

import (
	"context"
	"database/sql"

	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	pb "cloud.google.com/go/vpcaccess/apiv1/vpcaccesspb"
	"google.golang.org/genproto/googleapis/api/annotations"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	"github.com/6cclab/stackyard/pkg/gcp/rest"
)

// The pinned Go protos predate the v1 PATCH method. Supply just its request
// and method descriptors so PATCH uses the same transcoder as the other RPCs.
var patchFile = patchDescriptor()

func patchDescriptor() descriptorpb.FileDescriptorProto {
	connector := (&pb.Connector{}).ProtoReflect().Descriptor()
	mask := (&fieldmaskpb.FieldMask{}).ProtoReflect().Descriptor()
	operation := (&longrunningpb.Operation{}).ProtoReflect().Descriptor()
	messageField := func(name string, number int32, typeName string) *descriptorpb.FieldDescriptorProto {
		return &descriptorpb.FieldDescriptorProto{
			Name: proto.String(name), Number: proto.Int32(number),
			Type: descriptorpb.FieldDescriptorProto_TYPE_MESSAGE.Enum(), TypeName: proto.String(typeName),
		}
	}
	return descriptorpb.FileDescriptorProto{
		Name: proto.String("gcplocal/vpcaccess/v1/patch.proto"), Package: proto.String("gcplocal.vpcaccess.v1"), Syntax: proto.String("proto3"),
		Dependency: []string{connector.ParentFile().Path(), mask.ParentFile().Path(), operation.ParentFile().Path()},
		MessageType: []*descriptorpb.DescriptorProto{{
			Name: proto.String("UpdateConnectorRequest"),
			Field: []*descriptorpb.FieldDescriptorProto{
				messageField("connector", 1, "."+string(connector.FullName())),
				messageField("update_mask", 2, "."+string(mask.FullName())),
			},
		}},
		Service: []*descriptorpb.ServiceDescriptorProto{{
			Name: proto.String("ConnectorPatch"),
			Method: []*descriptorpb.MethodDescriptorProto{{
				Name: proto.String("UpdateConnector"), InputType: proto.String(".gcplocal.vpcaccess.v1.UpdateConnectorRequest"),
				OutputType: proto.String("." + string(operation.FullName())),
			}},
		}},
	}
}

func init() {
	file, err := protodesc.NewFile(&patchFile, protoregistry.GlobalFiles)
	if err != nil {
		panic(err)
	}
	if err := protoregistry.GlobalFiles.RegisterFile(file); err != nil {
		panic(err)
	}
	if err := protoregistry.GlobalTypes.RegisterMessage(dynamicpb.NewMessageType(file.Messages().Get(0))); err != nil {
		panic(err)
	}
}

func (s *Service) registerPatch(h *rest.Handler) error {
	file, err := protoregistry.GlobalFiles.FindFileByPath(patchFile.GetName())
	if err != nil {
		return err
	}
	method := file.Services().Get(0).Methods().Get(0)
	return h.AddRule(method, &annotations.HttpRule{
		Pattern: &annotations.HttpRule_Patch{Patch: "/v1/{connector.name=projects/*/locations/*/connectors/*}"},
		Body:    "connector",
	}, s)
}

func (s *Service) UpdateConnector(_ context.Context, r *dynamicpb.Message) (*longrunningpb.Operation, error) {
	fields := r.Descriptor().Fields()
	input := &pb.Connector{}
	proto.Merge(input, r.Get(fields.ByName("connector")).Message().Interface())
	mask := &fieldmaskpb.FieldMask{}
	proto.Merge(mask, r.Get(fields.ByName("update_mask")).Message().Interface())
	project, parent, name, err := s.name(input.Name)
	if err != nil {
		return nil, err
	}
	paths := mask.GetPaths()
	if len(paths) == 0 || len(paths) == 1 && paths[0] == "*" {
		paths = []string{"machine_type", "min_instances", "max_instances", "min_throughput", "max_throughput"}
	}
	return s.mutate(project, parent, name, "UpdateConnector", func(tx *sql.Tx) (proto.Message, error) {
		c, err := readConnector(tx, name)
		if err != nil {
			return nil, err
		}
		changed := map[string]bool{}
		for _, path := range paths {
			switch path {
			case "machine_type", "min_instances", "max_instances", "min_throughput", "max_throughput":
				changed[path] = true
			default:
				return nil, status.Errorf(codes.InvalidArgument, "Field %s can't be updated.", path)
			}
		}
		if changed["min_instances"] != changed["min_throughput"] {
			c.MinInstances, c.MinThroughput = 0, 0
		}
		if changed["max_instances"] != changed["max_throughput"] {
			c.MaxInstances, c.MaxThroughput = 0, 0
		}
		if err := rest.ApplyMask(c, input, paths); err != nil {
			return nil, err
		}
		if err := connectorDefaults(c, project); err != nil {
			return nil, err
		}
		spec, err := proto.Marshal(c)
		if err != nil {
			return nil, err
		}
		_, err = tx.Exec(`UPDATE vpcaccess_connectors SET spec = ? WHERE name = ?`, spec, name)
		return c, err
	})
}
