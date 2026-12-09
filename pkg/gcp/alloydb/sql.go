package alloydb

import (
	"context"
	"io"
	"net"
	"net/url"
	"strconv"
	"strings"

	"cloud.google.com/go/alloydb/apiv1/alloydbpb"
	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"github.com/jackc/pgx/v5"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/6cclab/stackyard/pkg/gcp/iamcheck"
	"github.com/6cclab/stackyard/pkg/gcp/postgres"
)

func (s *Service) ExecuteSql(ctx context.Context, r *alloydbpb.ExecuteSqlRequest) (*alloydbpb.ExecuteSqlResponse, error) {
	if r.GetUser() == "" || r.GetUser() == localAdmin || r.GetDatabase() == "" || r.GetSqlStatement() == "" {
		return nil, status.Error(codes.InvalidArgument, "Provide a database, database user and SQL statement.")
	}
	info, err := s.GetConnectionInfo(ctx, &alloydbpb.GetConnectionInfoRequest{Parent: r.GetInstance()})
	if err != nil {
		return nil, err
	}
	dsn := url.URL{Scheme: "postgres", Host: info.GetIpAddress(), Path: "/" + r.GetDatabase(), User: url.UserPassword(r.GetUser(), r.GetPassword()), RawQuery: "sslmode=disable"}
	config, err := pgx.ParseConfig(dsn.String())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "Invalid database connection options.")
	}
	if _, password := r.GetUserCredential().(*alloydbpb.ExecuteSqlRequest_Password); !password {
		member := iamcheck.PrincipalFrom(ctx).Member
		n, id, err := parseChild(r.GetInstance(), "instances")
		if err != nil {
			return nil, err
		}
		if !s.iamLogin(r.GetUser(), member, r.GetInstance()) || !s.isIAM(ctx, n, r.GetUser()) {
			return nil, status.Error(codes.PermissionDenied, "AlloyDB IAM authentication failed.")
		}
		s.mu.Lock()
		inst, err := s.loadInstanceLocked(n, id)
		rn := s.runs[n.String()]
		if inst.GetInstanceType() == alloydbpb.Instance_READ_POOL {
			rn = s.runs[r.GetInstance()]
		}
		s.mu.Unlock()
		if err != nil || !rn.isReady() {
			return nil, status.Error(codes.FailedPrecondition, "The instance is unavailable.")
		}
		addr := rn.addr
		if inst.GetInstanceType() == alloydbpb.Instance_READ_POOL {
			addr = rn.poolAddress()
		}
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, status.Error(codes.FailedPrecondition, "The instance is unavailable.")
		}
		portNum, _ := strconv.ParseUint(port, 10, 16)
		config.Host, config.Port = host, uint16(portNum)
		config.Password = s.iamPassword(r.GetUser())
	}
	conn, err := pgx.ConnectConfig(ctx, config)
	if err != nil {
		return nil, status.Error(codes.PermissionDenied, "The database rejected the connection.")
	}
	defer conn.Close(ctx)
	if r.GetValidateOnly() {
		if _, err := conn.PgConn().Prepare(ctx, "", r.GetSqlStatement(), nil); err != nil {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
		return &alloydbpb.ExecuteSqlResponse{}, nil
	}
	out := &alloydbpb.ExecuteSqlResponse{}
	reader := conn.PgConn().Exec(ctx, r.GetSqlStatement())
	for reader.NextResult() {
		result := reader.ResultReader().Read()
		if result.Err != nil {
			return nil, status.Error(codes.InvalidArgument, result.Err.Error())
		}
		item := &alloydbpb.SqlResult{}
		for _, field := range result.FieldDescriptions {
			typ := strconv.FormatUint(uint64(field.DataTypeOID), 10)
			if dataType, ok := conn.TypeMap().TypeForOID(field.DataTypeOID); ok {
				typ = strings.ToUpper(dataType.Name)
			}
			item.Columns = append(item.Columns, &alloydbpb.SqlResultColumn{Name: field.Name, Type: typ})
		}
		for _, values := range result.Rows {
			row := &alloydbpb.SqlResultRow{}
			for _, value := range values {
				item := &alloydbpb.SqlResultValue{}
				if value == nil {
					item.NullValue = proto.Bool(true)
				} else {
					item.Value = proto.String(string(value))
				}
				row.Values = append(row.Values, item)
			}
			item.Rows = append(item.Rows, row)
		}
		out.SqlResults = append(out.SqlResults, item)
	}
	if err := reader.Close(); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	return out, nil
}

func (s *Service) dataOperation(name, verb string, response proto.Message, work func(context.Context, clusterName) error) (*longrunningpb.Operation, error) {
	n, err := parseCluster(name)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ctx.Err() != nil {
		return nil, status.Error(codes.Unavailable, "gcp-local is stopping.")
	}
	if _, err := s.loadClusterLocked(n); err != nil {
		return nil, err
	}
	if !s.runs[n.String()].isReady() {
		return nil, status.Error(codes.FailedPrecondition, "The cluster has no ready instance.")
	}
	db, err := s.db(n.Project)
	if err != nil {
		return nil, err
	}
	op, err := s.newOpLocked(db, n, name, verb)
	if err != nil {
		return nil, err
	}
	pending := proto.Clone(op).(*longrunningpb.Operation)
	s.wg.Go(func() {
		s.topology.Lock()
		err := work(s.ctx, n)
		s.topology.Unlock()
		s.mu.Lock()
		defer s.mu.Unlock()
		if err != nil {
			s.FinishLocked(db, pending, nil, status.New(codes.FailedPrecondition, err.Error()))
		} else {
			s.FinishLocked(db, pending, response, nil)
		}
	})
	return op, nil
}

func csvOptions(delimiter, quote, escape string) (string, error) {
	options := "FORMAT csv"
	for _, pair := range [][2]string{{"DELIMITER", delimiter}, {"QUOTE", quote}, {"ESCAPE", escape}} {
		if pair[1] == "" {
			continue
		}
		value, err := strconv.ParseUint(pair[1], 16, 7)
		if err != nil || value == 0 || value == '\n' || value == '\r' {
			return "", status.Errorf(codes.InvalidArgument, "Invalid CSV %s %q.", pair[0], pair[1])
		}
		options += ", " + pair[0] + " " + quoteLiteral(string(rune(value)))
	}
	return options, nil
}

func (s *Service) ExportCluster(_ context.Context, r *alloydbpb.ExportClusterRequest) (*longrunningpb.Operation, error) {
	store := s.opts.Storage
	if store == nil {
		return nil, status.Error(codes.FailedPrecondition, "Enable local Cloud Storage to export AlloyDB data.")
	}
	uri := r.GetGcsDestination().GetUri()
	bucket, object, ok := postgres.ObjectPath(uri)
	if !ok || r.GetDatabase() == "" {
		return nil, status.Error(codes.InvalidArgument, "Provide a database and a destination in gs://BUCKET/OBJECT.")
	}
	database := postgres.Database(r.GetDatabase())
	args := postgres.DumpCommand(localAdmin, r.GetDatabase())
	contentType := "application/sql"
	if csv := r.GetCsvExportOptions(); csv != nil {
		options, err := csvOptions(csv.GetFieldDelimiter(), csv.GetQuoteCharacter(), csv.GetEscapeCharacter())
		if err != nil {
			return nil, err
		}
		args = postgres.Command(localAdmin, "psql", "-X", "-q", "-v", "ON_ERROR_STOP=1", "-d", database, "-c", "COPY ("+csv.GetSelectQuery()+") TO STDOUT WITH ("+options+")")
		contentType = "text/csv"
	} else if sql := r.GetSqlExportOptions(); sql != nil {
		for _, table := range sql.GetTables() {
			args = append(args, "--table="+table)
		}
		for _, flag := range []struct {
			on   bool
			name string
		}{
			{sql.GetSchemaOnly(), "--schema-only"},
			{sql.GetCleanTargetObjects(), "--clean"},
			{sql.GetIfExistTargetObjects(), "--if-exists"},
		} {
			if flag.on {
				args = append(args, flag.name)
			}
		}
	}
	response := &alloydbpb.ExportClusterResponse{Destination: &alloydbpb.ExportClusterResponse_GcsDestination{GcsDestination: &alloydbpb.GcsDestination{Uri: uri}}}
	return s.dataOperation(r.GetName(), "export", response, func(ctx context.Context, n clusterName) error {
		return postgres.ExportObject(store, s.stateDir, bucket, object, contentType, func(out io.Writer) error {
			return postgres.Exec(ctx, s.opts.Runtime, s.containerName(n), nil, out, args...)
		})
	})
}

func (s *Service) ImportCluster(_ context.Context, r *alloydbpb.ImportClusterRequest) (*longrunningpb.Operation, error) {
	store := s.opts.Storage
	if store == nil {
		return nil, status.Error(codes.FailedPrecondition, "Enable local Cloud Storage to import AlloyDB data.")
	}
	bucket, object, ok := postgres.ObjectPath(r.GetGcsUri())
	if !ok {
		return nil, status.Error(codes.InvalidArgument, "Provide a source in gs://BUCKET/OBJECT.")
	}
	database := r.GetDatabase()
	if database == "" {
		database = "postgres"
	}
	args := postgres.Command(localAdmin, "psql", "-X", "-q", "-v", "ON_ERROR_STOP=1", "-d", postgres.Database(database))
	user := r.GetUser()
	if user == "" {
		user = initialUserDefault
	}
	if user == localAdmin {
		return nil, status.Error(codes.InvalidArgument, "The internal database user is reserved.")
	}
	if csv := r.GetCsvImportOptions(); csv != nil {
		options, err := csvOptions(csv.GetFieldDelimiter(), csv.GetQuoteCharacter(), csv.GetEscapeCharacter())
		if err != nil {
			return nil, err
		}
		parts := strings.Split(csv.GetTable(), ".")
		for i := range parts {
			parts[i] = quoteIdent(parts[i])
		}
		table := strings.Join(parts, ".")
		if len(csv.GetColumns()) > 0 {
			columns := make([]string, 0, len(csv.GetColumns()))
			for _, col := range csv.GetColumns() {
				columns = append(columns, quoteIdent(col))
			}
			table += " (" + strings.Join(columns, ", ") + ")"
		}
		args = append(args, "-c", "SET ROLE "+quoteIdent(user), "-c", "COPY "+table+" FROM STDIN WITH ("+options+")")
	}
	isCSV := r.GetCsvImportOptions() != nil
	return s.dataOperation(r.GetName(), "import", &alloydbpb.ImportClusterResponse{}, func(ctx context.Context, n clusterName) error {
		return postgres.ImportObject(store, bucket, object, func(in io.Reader) error {
			if !isCSV {
				in = io.MultiReader(strings.NewReader("SET ROLE "+quoteIdent(user)+";\n"), in)
			}
			return postgres.Exec(ctx, s.opts.Runtime, s.containerName(n), in, io.Discard, args...)
		})
	})
}
