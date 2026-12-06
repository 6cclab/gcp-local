package bigtable

import (
	"context"
	"errors"
	"io"

	admin "cloud.google.com/go/bigtable/admin/apiv2/adminpb"
	pb "cloud.google.com/go/bigtable/apiv2/bigtablepb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

type dataServer struct {
	pb.UnimplementedBigtableServer
	s *Service
}

func registerDataProxy(g *grpc.Server, s *Service) {
	desc := pb.Bigtable_ServiceDesc
	desc.Methods, desc.Streams = nil, nil
	for _, m := range pb.Bigtable_ServiceDesc.Methods {
		switch m.MethodName {
		case "MutateRow", "CheckAndMutateRow", "ReadModifyWriteRow":
			desc.Methods = append(desc.Methods, m)
		}
	}
	for _, m := range pb.Bigtable_ServiceDesc.Streams {
		switch m.StreamName {
		case "ReadRows", "SampleRowKeys", "MutateRows", "GenerateInitialChangeStreamPartitions", "ReadChangeStream":
			desc.Streams = append(desc.Streams, m)
		}
	}
	g.RegisterService(&desc, &dataServer{s: s})
}

func (d *dataServer) client(ctx context.Context) (pb.BigtableClient, context.Context, error) {
	if _, err := d.s.wait(ctx); err != nil {
		return nil, ctx, status.Error(codes.Unavailable, err.Error())
	}
	return pb.NewBigtableClient(d.s.conn), metadata.NewOutgoingContext(ctx, passable(nil, ctx)), nil
}

func (d *dataServer) resolve(table, view string) (string, subset, error) {
	if view == "" {
		return table, subset{}, nil
	}
	parent, err := resourceParent(view, "authorizedViews")
	if err != nil {
		return "", subset{}, err
	}
	if table != "" {
		return "", subset{}, status.Error(codes.InvalidArgument, "Specify either table_name or authorized_view_name.")
	}
	spec := &admin.AuthorizedView{}
	if err := d.s.getDefinition(view, "authorizedViews", spec); err != nil {
		return "", subset{}, err
	}
	return parent, subset{spec.GetSubsetView()}, nil
}

func forwardStream[T any](server grpc.ServerStream, client interface {
	grpc.ClientStream
	Recv() (*T, error)
}, send func(*T) error) error {
	defer func() { server.SetTrailer(passable(client.Trailer(), nil)) }()
	if headers, err := client.Header(); err == nil {
		if err := server.SendHeader(passable(headers, nil)); err != nil {
			return err
		}
	}
	for {
		response, err := client.Recv()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := send(response); err != nil {
			return err
		}
	}
}

func (d *dataServer) ReadRows(r *pb.ReadRowsRequest, stream pb.Bigtable_ReadRowsServer) error {
	if r.GetAuthorizedViewName() != "" {
		table, view, err := d.resolve(r.GetTableName(), r.GetAuthorizedViewName())
		if err != nil {
			return err
		}
		rows, err := view.rows(r.GetRows())
		if err != nil {
			return err
		}
		if len(rows.RowKeys) == 0 && len(rows.RowRanges) == 0 {
			return nil
		}
		r.TableName, r.AuthorizedViewName = table, ""
		r.Rows, r.Filter = rows, view.filter(r.Filter)
	}
	client, ctx, err := d.client(stream.Context())
	if err != nil {
		return err
	}
	read, err := client.ReadRows(ctx, r)
	if err != nil {
		return err
	}
	return forwardStream(stream, read, stream.Send)
}

func (d *dataServer) SampleRowKeys(r *pb.SampleRowKeysRequest, stream pb.Bigtable_SampleRowKeysServer) error {
	if r.GetAuthorizedViewName() != "" {
		_, view, err := d.resolve(r.GetTableName(), r.GetAuthorizedViewName())
		if err != nil {
			return err
		}
		if r.GetRowRange() != nil && !view.coversRange(r.RowRange) {
			return deniedView()
		}
		// A single partition covers the view without revealing underlying table
		// keys or byte offsets. ReadRows limits the partition to the view.
		return stream.Send(&pb.SampleRowKeysResponse{})
	}
	client, ctx, err := d.client(stream.Context())
	if err != nil {
		return err
	}
	samples, err := client.SampleRowKeys(ctx, r)
	if err != nil {
		return err
	}
	return forwardStream(stream, samples, stream.Send)
}

func (d *dataServer) MutateRow(ctx context.Context, r *pb.MutateRowRequest) (*pb.MutateRowResponse, error) {
	table, view, err := d.resolve(r.GetTableName(), r.GetAuthorizedViewName())
	if err != nil {
		return nil, err
	}
	if r.AuthorizedViewName != "" {
		if err := view.mutations(r.RowKey, r.Mutations); err != nil {
			return nil, err
		}
	}
	r.TableName, r.AuthorizedViewName = table, ""
	client, ctx, err := d.client(ctx)
	if err != nil {
		return nil, err
	}
	unlock := d.s.lockWrite(table)
	defer unlock()
	result, err := client.MutateRow(ctx, r)
	if err != nil {
		return nil, err
	}
	return result, d.s.recordChange(table, r.RowKey, r.Mutations)
}

func (d *dataServer) MutateRows(r *pb.MutateRowsRequest, stream pb.Bigtable_MutateRowsServer) error {
	table, view, err := d.resolve(r.GetTableName(), r.GetAuthorizedViewName())
	if err != nil {
		return err
	}
	if r.AuthorizedViewName != "" {
		for _, entry := range r.Entries {
			if err := view.mutations(entry.GetRowKey(), entry.GetMutations()); err != nil {
				return err
			}
		}
	}
	r.TableName, r.AuthorizedViewName = table, ""
	client, ctx, err := d.client(stream.Context())
	if err != nil {
		return err
	}
	unlock := d.s.lockWrite(table)
	defer unlock()
	results, err := client.MutateRows(ctx, r)
	if err != nil {
		return err
	}
	return forwardStream(stream, results, func(result *pb.MutateRowsResponse) error {
		for _, entry := range result.Entries {
			if entry.GetStatus().GetCode() != 0 || entry.Index < 0 || entry.Index >= int64(len(r.Entries)) {
				continue
			}
			written := r.Entries[entry.Index]
			if err := d.s.recordChange(table, written.RowKey, written.Mutations); err != nil {
				return err
			}
		}
		return stream.Send(result)
	})
}

func (d *dataServer) CheckAndMutateRow(ctx context.Context, r *pb.CheckAndMutateRowRequest) (*pb.CheckAndMutateRowResponse, error) {
	table, view, err := d.resolve(r.GetTableName(), r.GetAuthorizedViewName())
	if err != nil {
		return nil, err
	}
	if r.AuthorizedViewName != "" {
		if err := view.mutations(r.RowKey, r.TrueMutations); err != nil {
			return nil, err
		}
		if err := view.mutations(r.RowKey, r.FalseMutations); err != nil {
			return nil, err
		}
		r.PredicateFilter = view.filter(r.PredicateFilter)
	}
	r.TableName, r.AuthorizedViewName = table, ""
	client, ctx, err := d.client(ctx)
	if err != nil {
		return nil, err
	}
	unlock := d.s.lockWrite(table)
	defer unlock()
	result, err := client.CheckAndMutateRow(ctx, r)
	if err != nil {
		return nil, err
	}
	mutations := r.FalseMutations
	if result.PredicateMatched {
		mutations = r.TrueMutations
	}
	return result, d.s.recordChange(table, r.RowKey, mutations)
}

func (d *dataServer) ReadModifyWriteRow(ctx context.Context, r *pb.ReadModifyWriteRowRequest) (*pb.ReadModifyWriteRowResponse, error) {
	table, view, err := d.resolve(r.GetTableName(), r.GetAuthorizedViewName())
	if err != nil {
		return nil, err
	}
	if r.AuthorizedViewName != "" {
		if !view.row(r.RowKey) {
			return nil, deniedView()
		}
		for _, rule := range r.Rules {
			if !view.column(rule.GetFamilyName(), rule.GetColumnQualifier()) {
				return nil, deniedView()
			}
		}
	}
	r.TableName, r.AuthorizedViewName = table, ""
	client, ctx, err := d.client(ctx)
	if err != nil {
		return nil, err
	}
	unlock := d.s.lockWrite(table)
	defer unlock()
	result, err := client.ReadModifyWriteRow(ctx, r)
	if err != nil {
		return nil, err
	}
	var mutations []*pb.Mutation
	for _, family := range result.GetRow().GetFamilies() {
		for _, column := range family.Columns {
			for _, cell := range column.Cells {
				mutations = append(mutations, &pb.Mutation{Mutation: &pb.Mutation_SetCell_{SetCell: &pb.Mutation_SetCell{
					FamilyName: family.Name, ColumnQualifier: column.Qualifier, TimestampMicros: cell.TimestampMicros, Value: cell.Value,
				}}})
			}
		}
	}
	return result, d.s.recordChange(table, r.RowKey, mutations)
}

func (s *Service) lockWrite(table string) func() {
	s.writeMu.Lock()
	instance, _, err := parseChild(table, "tables")
	if err == nil {
		s.writeTo(instance.String())
	}
	return func() {
		if err == nil {
			s.writeTo(instance.String())
		}
		s.writeMu.Unlock()
	}
}
