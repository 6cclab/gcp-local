package bigtable

import (
	"context"
	"strings"
	"time"

	"cloud.google.com/go/bigtable/admin/apiv2/adminpb"
	"cloud.google.com/go/bigtable/apiv2/bigtablepb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// WritePubSubRow writes a Pub/Sub export directly through the emulator
// connection and records the instance for the same persistence as RPC writes.
func (s *Service) WritePubSubRow(ctx context.Context, table, profile, key string, published time.Time, data []byte, metadata map[string]string) error {
	instance, _, ok := strings.Cut(table, "/tables/")
	if !ok {
		return status.Error(codes.InvalidArgument, "Invalid Bigtable table name.")
	}
	if profile != "" && profile != "default" {
		p, err := s.GetAppProfile(ctx, &adminpb.GetAppProfileRequest{Name: instance + "/appProfiles/" + profile})
		if err != nil {
			return err
		}
		if p.GetSingleClusterRouting() == nil {
			return status.Error(codes.FailedPrecondition, "The Bigtable app profile must use single-cluster routing.")
		}
	}
	if _, err := s.wait(ctx); err != nil {
		return err
	}
	timestamp := published.Truncate(time.Millisecond).UnixMicro()
	cell := func(family, column string, value []byte) *bigtablepb.Mutation {
		return &bigtablepb.Mutation{Mutation: &bigtablepb.Mutation_SetCell_{SetCell: &bigtablepb.Mutation_SetCell{
			FamilyName: family, ColumnQualifier: []byte(column), TimestampMicros: timestamp, Value: value,
		}}}
	}
	mutations := []*bigtablepb.Mutation{cell("data", "", data)}
	for column, value := range metadata {
		mutations = append(mutations, cell("pubsub_metadata", column, []byte(value)))
	}
	_, err := bigtablepb.NewBigtableClient(s.conn).MutateRow(ctx, &bigtablepb.MutateRowRequest{
		TableName: table, AppProfileId: profile, RowKey: []byte(key), Mutations: mutations,
	})
	if err == nil {
		s.writeTo(instance)
	}
	return err
}
