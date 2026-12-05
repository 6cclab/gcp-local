package billing

import (
	"context"
	"strings"

	pb "cloud.google.com/go/billing/apiv1/billingpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var catalog = []struct {
	id, displayName string
	skus            []struct{ id, description, group string }
}{
	{"6F81-5844-456A", "Compute Engine", []struct{ id, description, group string }{
		{"0000-0000-0001", "General purpose instance core", "CPU"},
		{"0000-0000-0002", "General purpose instance memory", "RAM"},
	}},
	{"95FF-2EF5-5EA1", "Cloud Storage", []struct{ id, description, group string }{
		{"0000-0000-0003", "Standard Storage", "Standard"},
		{"0000-0000-0004", "Nearline Storage", "Nearline"},
	}},
}

func (s *Service) ListServices(_ context.Context, req *pb.ListServicesRequest) (*pb.ListServicesResponse, error) {
	size, err := pageSize(req.GetPageSize())
	if err != nil {
		return nil, err
	}
	out := &pb.ListServicesResponse{}
	for _, service := range catalog {
		name := "services/" + service.id
		if name <= req.GetPageToken() {
			continue
		}
		if len(out.Services) == size {
			out.NextPageToken = out.Services[size-1].Name
			break
		}
		out.Services = append(out.Services, &pb.Service{Name: name, ServiceId: service.id, DisplayName: service.displayName})
	}
	return out, nil
}

func (s *Service) ListSkus(_ context.Context, req *pb.ListSkusRequest) (*pb.ListSkusResponse, error) {
	size, err := pageSize(req.GetPageSize())
	if err != nil {
		return nil, err
	}
	for _, service := range catalog {
		parent := "services/" + service.id
		if parent != req.GetParent() {
			continue
		}
		out := &pb.ListSkusResponse{}
		for _, sku := range service.skus {
			name := parent + "/skus/" + sku.id
			if name <= req.GetPageToken() {
				continue
			}
			if len(out.Skus) == size {
				out.NextPageToken = out.Skus[size-1].Name
				break
			}
			out.Skus = append(out.Skus, &pb.Sku{
				Name: name, SkuId: sku.id, Description: sku.description,
				Category:       &pb.Category{ServiceDisplayName: service.displayName, ResourceGroup: sku.group, UsageType: "OnDemand"},
				ServiceRegions: []string{"global"},
			})
		}
		return out, nil
	}
	if !strings.HasPrefix(req.GetParent(), "services/") {
		return nil, status.Error(codes.InvalidArgument, "Request contains an invalid argument.")
	}
	return nil, status.Errorf(codes.NotFound, "Service %s not found.", req.GetParent())
}
