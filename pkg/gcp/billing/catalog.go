package billing

import (
	"context"
	"strings"

	pb "cloud.google.com/go/billing/apiv1/billingpb"
	"google.golang.org/genproto/googleapis/type/money"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/6cclab/stackyard/pkg/gcp/billing/meter"
)

type skuPrice struct {
	description, group, unit string
	usd                      float64
}

var prices = map[string]skuPrice{
	meter.ComputeCPU:      {"General purpose instance core", "CPU", "h", .031611},
	meter.ComputeRAM:      {"General purpose instance memory", "RAM", "GiBy.h", .004237},
	meter.StorageStandard: {"Standard Storage", "Standard", "GiBy.mo", .020},
	meter.StorageNearline: {"Nearline Storage", "Nearline", "GiBy.mo", .010},
	meter.StorageColdline: {"Coldline Storage", "Coldline", "GiBy.mo", .004},
	meter.StorageArchive:  {"Archive Storage", "Archive", "GiBy.mo", .0012},
	meter.RunCPU:          {"Cloud Run CPU", "CPU", "s", .000024},
	meter.RunRAM:          {"Cloud Run memory", "RAM", "GiBy.s", .0000025},
	meter.SQLInstance:     {"Cloud SQL instance", "SQL", "h", .0413},
}

var catalog = []struct {
	id, displayName string
	skus            []string
}{
	{meter.RunService, "Cloud Run", []string{meter.RunCPU, meter.RunRAM}},
	{meter.ComputeService, "Compute Engine", []string{meter.ComputeCPU, meter.ComputeRAM}},
	{meter.StorageService, "Cloud Storage", []string{meter.StorageStandard, meter.StorageNearline, meter.StorageColdline, meter.StorageArchive}},
	{meter.SQLService, "Cloud SQL", []string{meter.SQLInstance}},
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
		for _, id := range service.skus {
			sku := prices[id]
			name := parent + "/skus/" + id
			if name <= req.GetPageToken() {
				continue
			}
			if len(out.Skus) == size {
				out.NextPageToken = out.Skus[size-1].Name
				break
			}
			out.Skus = append(out.Skus, &pb.Sku{
				Name: name, SkuId: id, Description: sku.description,
				Category:       &pb.Category{ServiceDisplayName: service.displayName, ResourceGroup: sku.group, UsageType: "OnDemand"},
				ServiceRegions: []string{"global"},
				PricingInfo: []*pb.PricingInfo{{PricingExpression: &pb.PricingExpression{
					UsageUnit: sku.unit, UsageUnitDescription: sku.unit, DisplayQuantity: 1,
					TieredRates: []*pb.PricingExpression_TierRate{{UnitPrice: &money.Money{CurrencyCode: currency, Nanos: int32(sku.usd*1e9 + 0.5)}}},
				}}},
			})
		}
		return out, nil
	}
	if !strings.HasPrefix(req.GetParent(), "services/") {
		return nil, status.Error(codes.InvalidArgument, "Request contains an invalid argument.")
	}
	return nil, status.Errorf(codes.NotFound, "Service %s not found.", req.GetParent())
}

func serviceDescription(id string) string {
	for _, item := range catalog {
		if item.id == id {
			return item.displayName
		}
	}
	return id
}
