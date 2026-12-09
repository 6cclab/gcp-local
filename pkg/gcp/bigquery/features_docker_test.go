package bigquery

import (
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	bq "cloud.google.com/go/bigquery"
	dt "cloud.google.com/go/bigquery/datatransfer/apiv1"
	tp "cloud.google.com/go/bigquery/datatransfer/apiv1/datatransferpb"
	storage "cloud.google.com/go/bigquery/storage/apiv1"
	pb "cloud.google.com/go/bigquery/storage/apiv1/storagepb"
	"cloud.google.com/go/bigquery/storage/managedwriter"
	"cloud.google.com/go/iam/apiv1/iampb"
	"github.com/apache/arrow-go/v18/arrow/ipc"
	googlebq "google.golang.org/api/bigquery/v2"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/gcp/iamcheck"
	"github.com/6cclab/stackyard/pkg/gcp/iampolicy"
)

const dockerProject = "shop-project"

type testTransport struct{ token string }

func (a testTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+a.token)
	return http.DefaultTransport.RoundTrip(r)
}

func featureServer(t *testing.T, now func() time.Time, enforce bool) (*Service, *httptest.Server) {
	t.Helper()
	if os.Getenv("STACKYARD_DOCKER_TESTS") != "1" {
		t.Skip("needs Docker: set STACKYARD_DOCKER_TESTS=1")
	}
	dir := t.TempDir()
	var nextID atomic.Int64
	service, err := Open(dir, Options{Runtime: &containers.Docker{}, Now: now, NewID: func() string { return "local-" + strconv.FormatInt(nextID.Add(1), 10) }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := service.Close(); err != nil {
			t.Error(err)
		}
	})
	var handler http.Handler = service
	if enforce {
		guard := iamcheck.New(iamcheck.Options{StateDir: dir, Tokens: iamcheck.NewTokens(nil, nil)})
		t.Cleanup(func() { guard.Close() })
		handler = guard.WrapBigQuery(service)
		db, err := service.projectDB(dockerProject)
		if err != nil {
			t.Fatal(err)
		}
		_, err = iampolicy.Set(db, "projects/"+dockerProject, &iampb.Policy{Bindings: []*iampb.Binding{
			{Role: "roles/bigquery.admin", Members: []string{"user:owner@example.com"}},
			{Role: "roles/bigquery.dataViewer", Members: []string{"user:ana@example.com", "user:ben@example.com"}},
			{Role: "roles/bigquery.jobUser", Members: []string{"user:ana@example.com", "user:ben@example.com"}},
		}}, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
	}
	server := httptest.NewUnstartedServer(handler)
	server.Config.Protocols = new(http.Protocols)
	server.Config.Protocols.SetHTTP1(true)
	server.Config.Protocols.SetUnencryptedHTTP2(true)
	server.Start()
	t.Cleanup(server.Close)
	return service, server
}

func featureClient(t *testing.T, server *httptest.Server, project, principal string) *bq.Client {
	t.Helper()
	opts := []option.ClientOption{option.WithEndpoint(server.URL + "/bigquery/v2/"), option.WithoutAuthentication()}
	if principal != "" {
		opts = append(opts, option.WithHTTPClient(&http.Client{Transport: testTransport{"gcp-local:user:" + principal}}))
	}
	client, err := bq.NewClient(t.Context(), project, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { client.Close() })
	return client
}

func grpcOptions(server *httptest.Server) []option.ClientOption {
	return []option.ClientOption{option.WithEndpoint(strings.TrimPrefix(server.URL, "http://")), option.WithoutAuthentication(), option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials()))}
}

func featureOrders(t *testing.T, client *bq.Client, orders ...order) *bq.Table {
	t.Helper()
	ctx := t.Context()
	dataset := client.Dataset("sales")
	if err := dataset.Create(ctx, nil); err != nil {
		t.Fatal(err)
	}
	schema, err := bq.InferSchema(order{})
	if err != nil {
		t.Fatal(err)
	}
	table := dataset.Table("orders")
	if err := table.Create(ctx, &bq.TableMetadata{Schema: schema}); err != nil {
		t.Fatal(err)
	}
	if len(orders) > 0 {
		if err := table.Inserter().Put(ctx, orders); err != nil {
			t.Fatal(err)
		}
	}
	return table
}

func queryValues(t *testing.T, client *bq.Client, query string) []string {
	t.Helper()
	rows, err := client.Query(query).Read(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for {
		var row []bq.Value
		err = rows.Next(&row)
		if errors.Is(err, iterator.Done) {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, fmt.Sprint(row))
	}
}

func TestDockerCrossProjectJoin(t *testing.T) {
	_, server := featureServer(t, nil, false)
	a := featureClient(t, server, dockerProject, "")
	b := featureClient(t, server, "other-project", "")
	featureOrders(t, a, order{1, "ana"}, order{2, "ben"})
	featureOrders(t, b, order{2, "beatriz"}, order{3, "cy"})
	query := "SELECT a.Customer,b.Customer FROM sales.orders a JOIN `other-project.sales.orders` b USING (ID)"
	if got := queryValues(t, a, query); fmt.Sprint(got) != "[[ben beatriz]]" {
		t.Fatalf("join returned %v", got)
	}
}

func TestDockerRowAccessPolicies(t *testing.T) {
	_, server := featureServer(t, nil, true)
	owner := featureClient(t, server, dockerProject, "owner@example.com")
	featureOrders(t, owner, order{1, "ana"}, order{2, "ben"}, order{3, "cy"})
	api, err := googlebq.NewService(t.Context(), option.WithEndpoint(server.URL+"/bigquery/v2/"), option.WithHTTPClient(&http.Client{Transport: testTransport{"gcp-local:user:owner@example.com"}}))
	if err != nil {
		t.Fatal(err)
	}
	routine := owner.Dataset("sales").Routine("echo_id")
	if err := routine.Create(t.Context(), &bq.RoutineMetadata{Type: "SCALAR_FUNCTION", Language: "SQL", Body: "id", Arguments: []*bq.RoutineArgument{{Name: "id", DataType: &bq.StandardSQLDataType{TypeKind: "INT64"}}}}); err != nil {
		t.Fatal(err)
	}
	routines := owner.Dataset("sales").Routines(t.Context())
	gotRoutine, err := routines.Next()
	if err != nil || gotRoutine.RoutineID != "echo_id" {
		t.Fatalf("routines.list: %v, %v", gotRoutine, err)
	}

	for _, p := range []struct {
		id, filter string
		grantees   []string
	}{
		{"ana", "ID = 1", []string{"user:ana@example.com"}},
		{"shared", "ID = 3", []string{"user:ana@example.com", "user:ben@example.com"}},
	} {
		_, err := api.RowAccessPolicies.Insert(dockerProject, "sales", "orders", &googlebq.RowAccessPolicy{
			RowAccessPolicyReference: &googlebq.RowAccessPolicyReference{ProjectId: dockerProject, DatasetId: "sales", TableId: "orders", PolicyId: p.id},
			Grantees:                 p.grantees, FilterPredicate: p.filter,
		}).Context(t.Context()).Do()
		if err != nil {
			t.Fatal(err)
		}
	}
	policies, err := api.RowAccessPolicies.List(dockerProject, "sales", "orders").Context(t.Context()).Do()
	if err != nil || len(policies.RowAccessPolicies) != 2 {
		t.Fatalf("policies.list: %v, %v", policies, err)
	}
	policy, err := api.RowAccessPolicies.GetIamPolicy(tableResource(dockerProject, "sales", "orders")+"/rowAccessPolicies/ana", &googlebq.GetIamPolicyRequest{}).Context(t.Context()).Do()
	if err != nil || len(policy.Bindings) != 1 || fmt.Sprint(policy.Bindings[0].Members) != "[user:ana@example.com]" {
		t.Fatalf("row policy IAM: %v, %v", policy, err)
	}
	query := "SELECT ID FROM sales.orders ORDER BY ID"
	for _, tc := range []struct{ principal, want string }{{"ana@example.com", "[[1] [3]]"}, {"ben@example.com", "[[3]]"}} {
		client := featureClient(t, server, dockerProject, tc.principal)
		if got := fmt.Sprint(queryValues(t, client, query)); got != tc.want {
			t.Errorf("%s saw %s, want %s", tc.principal, got, tc.want)
		}
	}
	if _, err := owner.Query(query).Read(t.Context()); err == nil || !strings.Contains(err.Error(), "get filtered data") {
		t.Fatalf("owner with no row policy got %v", err)
	}
}

func TestDockerStorageRead(t *testing.T) {
	_, server := featureServer(t, nil, false)
	client := featureClient(t, server, dockerProject, "")
	table := featureOrders(t, client, order{1, "ana"}, order{2, "ben"}, order{3, "cy"})
	ctx := t.Context()
	if err := client.EnableStorageReadClient(ctx, grpcOptions(server)...); err != nil {
		t.Fatal(err)
	}
	it := table.Read(ctx)
	if !it.IsAccelerated() {
		t.Fatal("Table.Read did not use the Storage Read client")
	}
	var row order
	if err := it.Next(&row); err != nil || row != (order{1, "ana"}) {
		t.Fatalf("accelerated row: %v (%v)", row, err)
	}

	if python := os.Getenv("GCP_LOCAL_BIGQUERY_PYTHON"); python != "" {
		t.Run("PythonDataFrame", func(t *testing.T) {
			script := `import sys
import grpc
from google.auth.credentials import AnonymousCredentials
from google.cloud import bigquery, bigquery_storage_v1
from google.cloud.bigquery_storage_v1.services.big_query_read.transports import BigQueryReadGrpcTransport

endpoint, project = sys.argv[1:]
with grpc.insecure_channel(endpoint) as channel:
    local_storage = bigquery_storage_v1.BigQueryReadClient(transport=BigQueryReadGrpcTransport(channel=channel))
    client = bigquery.Client(project=project, credentials=AnonymousCredentials(),
                             client_options={"api_endpoint": "http://" + endpoint})
    table = client.get_table(project + ".sales.orders")
    frame = client.list_rows(table).to_dataframe(bqstorage_client=local_storage)
    assert sorted(frame["ID"]) == [1, 2, 3], frame
    assert sorted(frame["Customer"]) == ["ana", "ben", "cy"], frame
`
			cmd := exec.CommandContext(t.Context(), python, "-c", script, strings.TrimPrefix(server.URL, "http://"), dockerProject)
			if output, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("Python to_dataframe: %v\n%s", err, output)
			}
		})
	}

	read, err := storage.NewBigQueryReadClient(ctx, grpcOptions(server)...)
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	for _, format := range []pb.DataFormat{pb.DataFormat_ARROW, pb.DataFormat_AVRO} {
		t.Run(format.String(), func(t *testing.T) {
			session, err := read.CreateReadSession(ctx, &pb.CreateReadSessionRequest{Parent: "projects/" + dockerProject, MaxStreamCount: 4, ReadSession: &pb.ReadSession{
				Table: tableResource(dockerProject, "sales", "orders"), DataFormat: format, ReadOptions: &pb.ReadSession_TableReadOptions{SelectedFields: []string{"ID"}, RowRestriction: "ID > 1"},
			}})
			if err != nil {
				t.Fatal(err)
			}
			split, err := read.SplitReadStream(ctx, &pb.SplitReadStreamRequest{Name: session.Streams[0].Name, Fraction: 0.5})
			if err != nil {
				t.Fatal(err)
			}
			for _, part := range []*pb.ReadStream{split.PrimaryStream, split.RemainderStream} {
				rr, err := read.ReadRows(ctx, &pb.ReadRowsRequest{ReadStream: part.GetName()})
				if err != nil {
					t.Fatal(err)
				}
				batch, err := rr.Recv()
				if err != nil || batch.GetRowCount() != 1 {
					t.Fatalf("split batch: %v", err)
				}
				if format == pb.DataFormat_ARROW {
					data := append(bytes.Clone(session.GetArrowSchema().SerializedSchema), batch.GetArrowRecordBatch().SerializedRecordBatch...)
					reader, err := ipc.NewReader(bytes.NewReader(data))
					if err != nil {
						t.Fatal(err)
					}
					defer reader.Release()
					if !reader.Next() || reader.RecordBatch().NumCols() != 1 || reader.RecordBatch().NumRows() != 1 {
						t.Fatal("unexpected Arrow record")
					}
				}
			}
		})
	}
}

func TestDockerStoragePendingStream(t *testing.T) {
	_, server := featureServer(t, nil, false)
	client := featureClient(t, server, dockerProject, "")
	featureOrders(t, client)
	ctx := t.Context()
	writer, err := managedwriter.NewClient(ctx, dockerProject, grpcOptions(server)...)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	schema := &descriptorpb.DescriptorProto{Name: proto.String("Order"), Field: []*descriptorpb.FieldDescriptorProto{
		{Name: proto.String("ID"), Number: proto.Int32(1), Type: descriptorpb.FieldDescriptorProto_TYPE_INT64.Enum()},
		{Name: proto.String("Customer"), Number: proto.Int32(2), Type: descriptorpb.FieldDescriptorProto_TYPE_STRING.Enum()},
	}}
	parent := tableResource(dockerProject, "sales", "orders")
	stream, err := writer.NewManagedStream(ctx, managedwriter.WithDestinationTable(parent), managedwriter.WithType(managedwriter.PendingStream), managedwriter.WithSchemaDescriptor(schema))
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	result, err := stream.AppendRows(ctx, [][]byte{{0x08, 0x07, 0x12, 0x03, 'a', 'n', 'a'}}, managedwriter.WithOffset(0))
	if err != nil {
		t.Fatal(err)
	}
	if offset, err := result.GetResult(ctx); err != nil || offset != 0 {
		t.Fatalf("append offset %d: %v", offset, err)
	}
	if got := queryValues(t, client, "SELECT COUNT(*) FROM sales.orders"); fmt.Sprint(got) != "[[0]]" {
		t.Fatalf("pending stream visible: %v", got)
	}
	if count, err := stream.Finalize(ctx); err != nil || count != 1 {
		t.Fatalf("finalize count %d: %v", count, err)
	}
	for i := 0; i < 2; i++ {
		commit, err := writer.BatchCommitWriteStreams(ctx, &pb.BatchCommitWriteStreamsRequest{Parent: parent, WriteStreams: []string{stream.StreamName()}})
		if err != nil || len(commit.GetStreamErrors()) != 0 {
			t.Fatalf("commit %v: %v", commit, err)
		}
	}
	if got := queryValues(t, client, "SELECT ID, Customer FROM sales.orders"); fmt.Sprint(got) != "[[7 ana]]" {
		t.Fatalf("committed rows: %v", got)
	}
	for _, tc := range []struct {
		typ       managedwriter.StreamType
		id        byte
		wantCount string
	}{
		{managedwriter.DefaultStream, 8, "[[2]]"}, {managedwriter.CommittedStream, 9, "[[3]]"}, {managedwriter.BufferedStream, 10, "[[4]]"},
	} {
		t.Run(string(tc.typ), func(t *testing.T) {
			stream, err := writer.NewManagedStream(ctx, managedwriter.WithDestinationTable(parent), managedwriter.WithType(tc.typ), managedwriter.WithSchemaDescriptor(schema))
			if err != nil {
				t.Fatal(err)
			}
			defer stream.Close()
			result, err := stream.AppendRows(ctx, [][]byte{{0x08, tc.id, 0x12, 0x03, 'b', 'e', 'n'}})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := result.GetResult(ctx); err != nil {
				t.Fatal(err)
			}
			if tc.typ == managedwriter.BufferedStream {
				if got := fmt.Sprint(queryValues(t, client, "SELECT COUNT(*) FROM sales.orders")); got != "[[3]]" {
					t.Fatalf("buffered rows visible before flush: %s", got)
				}
				if offset, err := stream.FlushRows(ctx, 0); err != nil || offset != 0 {
					t.Fatalf("flush rows: %d (%v)", offset, err)
				}
				if _, err := stream.FlushRows(ctx, 0); err != nil {
					t.Fatal(err)
				}
			}
			if got := fmt.Sprint(queryValues(t, client, "SELECT COUNT(*) FROM sales.orders")); got != tc.wantCount {
				t.Fatalf("row count %s, want %s", got, tc.wantCount)
			}
		})
	}

}

func TestDockerScheduledQuery(t *testing.T) {
	var clock atomic.Int64
	clock.Store(time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC).UnixNano())
	service, server := featureServer(t, func() time.Time { return time.Unix(0, clock.Load()) }, false)
	client := featureClient(t, server, dockerProject, "")
	featureOrders(t, client, order{1, "ana"})
	ctx := t.Context()
	transfer, err := dt.NewRESTClient(ctx, option.WithEndpoint(server.URL), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	defer transfer.Close()
	params, err := structpb.NewStruct(map[string]any{"query": "SELECT ID, Customer FROM sales.orders", "destination_table_name_template": "scheduled_{run_date}", "write_disposition": "WRITE_TRUNCATE"})
	if err != nil {
		t.Fatal(err)
	}
	conf, err := transfer.CreateTransferConfig(ctx, &tp.CreateTransferConfigRequest{Parent: "projects/" + dockerProject + "/locations/us", TransferConfig: &tp.TransferConfig{
		DisplayName: "Copy sales", DataSourceId: "scheduled_query", Schedule: "every 5 minutes", Params: params, Destination: &tp.TransferConfig_DestinationDatasetId{DestinationDatasetId: "sales"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		clock.Add(int64(5 * time.Minute))
		if err := service.Tick(ctx); err != nil {
			t.Fatal(err)
		}
		run, err := transfer.ListTransferRuns(ctx, &tp.ListTransferRunsRequest{Parent: conf.Name}).Next()
		if err != nil || run.GetState() != tp.TransferState_SUCCEEDED {
			t.Fatalf("scheduled run %v: %v", run, err)
		}
		if got := queryValues(t, client, "SELECT ID, Customer FROM sales.scheduled_20261204"); fmt.Sprint(got) != "[[1 ana]]" {
			t.Fatalf("scheduled query rows: %v", got)
		}
	}
}
