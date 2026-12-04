package spanner

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	sppb "cloud.google.com/go/spanner/apiv1/spannerpb"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
)

func TestRowsFileRoundTrip(t *testing.T) {
	var buf bytes.Buffer
	w := newRowsWriter(&buf)
	w.Table("orders", []string{"id", "note", "tags"}, []*sppb.Type{
		{Code: sppb.TypeCode_INT64}, {Code: sppb.TypeCode_STRING},
		{Code: sppb.TypeCode_ARRAY, ArrayElementType: &sppb.Type{Code: sppb.TypeCode_STRING}},
	})
	w.Row([]*structpb.Value{structpb.NewStringValue("9223372036854775807"), structpb.NewNullValue(),
		structpb.NewListValue(&structpb.ListValue{Values: []*structpb.Value{structpb.NewStringValue("a"), structpb.NewNullValue()}})})
	w.Table("lines", []string{"n"}, []*sppb.Type{{Code: sppb.TypeCode_BOOL}})
	w.Row([]*structpb.Value{structpb.NewBoolValue(true)})
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	var tables []string
	var types [][]*sppb.Type
	var rows [][]*structpb.Value
	err := readRows(&buf, func(name string, _ []string, ty []*sppb.Type) error {
		tables = append(tables, name)
		types = append(types, ty)
		return nil
	}, func(v []*structpb.Value) error { rows = append(rows, v); return nil })
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(tables, []string{"orders", "lines"}) || len(rows) != 2 {
		t.Fatalf("tables %v, rows %v", tables, rows)
	}
	if !proto.Equal(types[0][2], &sppb.Type{Code: sppb.TypeCode_ARRAY, ArrayElementType: &sppb.Type{Code: sppb.TypeCode_STRING}}) {
		t.Errorf("array type: %v", types[0][2])
	}
	// INT64 stays a string (no float rounding), and NULL stays NULL (not a missing value).
	if rows[0][0].GetStringValue() != "9223372036854775807" {
		t.Errorf("int64: %v", rows[0][0])
	}
	if _, ok := rows[0][1].GetKind().(*structpb.Value_NullValue); !ok {
		t.Errorf("null column read as %v", rows[0][1])
	}
	if l := rows[0][2].GetListValue().GetValues(); len(l) != 2 || l[0].GetStringValue() != "a" {
		t.Errorf("array: %v", rows[0][2])
	} else if _, ok := l[1].GetKind().(*structpb.Value_NullValue); !ok {
		t.Errorf("NULL element read as %v", l[1])
	}
}

func TestReadRowsRejectsDamagedFiles(t *testing.T) {
	for name, in := range map[string]string{
		"row before a table":    `["1"]` + "\n",
		"columns without types": `{"table":"t","columns":["a","b"],"types":[{"code":"INT64"}]}` + "\n",
		"not JSON":              "garbage\n",
	} {
		err := readRows(strings.NewReader(in), func(string, []string, []*sppb.Type) error { return nil }, func([]*structpb.Value) error { return nil })
		if err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestTableOrder(t *testing.T) {
	for _, c := range []struct {
		name     string
		ddl      []string
		postgres bool
		want     []string
	}{
		{"declaration order without dependencies", []string{
			"CREATE TABLE b (id INT64) PRIMARY KEY (id)", "CREATE TABLE a (id INT64) PRIMARY KEY (id)",
			"CREATE INDEX i ON a (id)"}, false, []string{"b", "a"}},
		{"a child declared before its parent comes after it", []string{
			"CREATE TABLE lines (id INT64, o INT64, n INT64) PRIMARY KEY (id, o, n), INTERLEAVE IN PARENT orders ON DELETE CASCADE",
			"CREATE TABLE orders (id INT64, o INT64) PRIMARY KEY (id, o), INTERLEAVE IN PARENT customers",
			"CREATE TABLE customers (id INT64) PRIMARY KEY (id)"}, false, []string{"customers", "orders", "lines"}},
		{"INTERLEAVE IN (without PARENT) needs nothing", []string{
			"CREATE TABLE a (id INT64) PRIMARY KEY (id), INTERLEAVE IN b", "CREATE TABLE b (id INT64) PRIMARY KEY (id)"}, false, []string{"a", "b"}},
		{"a foreign key in the table", []string{
			"CREATE TABLE refunds (id INT64, buyer INT64, CONSTRAINT fk FOREIGN KEY (buyer) REFERENCES customers (id)) PRIMARY KEY (id)",
			"CREATE TABLE customers (id INT64) PRIMARY KEY (id)"}, false, []string{"customers", "refunds"}},
		{"a foreign key added later", []string{
			"CREATE TABLE refunds (id INT64, buyer INT64) PRIMARY KEY (id)",
			"CREATE TABLE customers (id INT64) PRIMARY KEY (id)",
			"ALTER TABLE refunds ADD CONSTRAINT fk FOREIGN KEY (buyer) REFERENCES customers (id)"}, false, []string{"customers", "refunds"}},
		{"names in backticks, any case", []string{
			"CREATE TABLE `Child` (id INT64) PRIMARY KEY (id), INTERLEAVE IN PARENT `parent`",
			"CREATE TABLE Parent (id INT64) PRIMARY KEY (id)"}, false, []string{"Parent", "Child"}},
		{"a table that points at itself", []string{
			"CREATE TABLE tree (id INT64, up INT64, FOREIGN KEY (up) REFERENCES tree (id)) PRIMARY KEY (id)"}, false, []string{"tree"}},
		{"a cycle keeps declaration order", []string{
			"CREATE TABLE a (id INT64, b INT64, FOREIGN KEY (b) REFERENCES b (id)) PRIMARY KEY (id)",
			"CREATE TABLE b (id INT64, a INT64, FOREIGN KEY (a) REFERENCES a (id)) PRIMARY KEY (id)",
			"CREATE TABLE c (id INT64, a INT64, FOREIGN KEY (a) REFERENCES a (id)) PRIMARY KEY (id)"}, false, []string{"a", "b", "c"}},
		{"PostgreSQL: unquoted names are lower case", []string{
			"CREATE TABLE Books (id bigint, no bigint, PRIMARY KEY (id, no)) INTERLEAVE IN PARENT Authors ON DELETE CASCADE",
			"CREATE TABLE Authors (id bigint PRIMARY KEY)"}, true, []string{"authors", "books"}},
		{"PostgreSQL: quoted names keep their case, public. is dropped", []string{
			`CREATE TABLE public."Child" (id bigint PRIMARY KEY, p bigint REFERENCES public.parent (id))`,
			`CREATE TABLE public.parent (id bigint PRIMARY KEY)`}, true, []string{"parent", "Child"}},
		{"views and other statements are not tables", []string{
			"CREATE VIEW v SQL SECURITY INVOKER AS SELECT 1", "CREATE TABLE t (id INT64) PRIMARY KEY (id)", "CREATE SEQUENCE s OPTIONS (sequence_kind='bit_reversed_positive')"}, false, []string{"t"}},
	} {
		if got := tableOrder(c.ddl, c.postgres); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

// encodeBegin frames a BeginTransactionRequest as gRPC sends it.
func encodeBegin(t *testing.T, opts *sppb.TransactionOptions) []byte {
	t.Helper()
	msg, err := proto.Marshal(&sppb.BeginTransactionRequest{Options: opts})
	if err != nil {
		t.Fatal(err)
	}
	return append([]byte{0, 0, 0, 0, byte(len(msg))}, msg...)
}

func grpcRequest(method string, body []byte, header map[string]string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/google.spanner.v1.Spanner/"+method, bytes.NewReader(body))
	r.ProtoMajor = 2
	r.Header.Set("Content-Type", "application/grpc")
	for k, v := range header {
		r.Header.Set(k, v)
	}
	return r
}

func TestDataWrite(t *testing.T) {
	const db = "projects/p/instances/i/databases/d"
	prefix := map[string]string{"google-cloud-resource-prefix": db}
	pdml := encodeBegin(t, &sppb.TransactionOptions{Mode: &sppb.TransactionOptions_PartitionedDml_{PartitionedDml: &sppb.TransactionOptions_PartitionedDml{}}})
	rw := encodeBegin(t, &sppb.TransactionOptions{Mode: &sppb.TransactionOptions_ReadWrite_{ReadWrite: &sppb.TransactionOptions_ReadWrite{}}})
	ro := encodeBegin(t, &sppb.TransactionOptions{Mode: &sppb.TransactionOptions_ReadOnly_{ReadOnly: &sppb.TransactionOptions_ReadOnly{}}})

	for _, c := range []struct {
		name      string
		req       *http.Request
		db        string
		wantWrite bool
	}{
		{"commit", grpcRequest("Commit", nil, prefix), db, true},
		{"batch write", grpcRequest("BatchWrite", nil, prefix), db, true},
		{"commit, database from the request params", grpcRequest("Commit", nil, map[string]string{"x-goog-request-params": "session=projects%2Fp%2Finstances%2Fi%2Fdatabases%2Fd%2Fsessions%2Fs1"}), db, true},
		{"commit that names no database", grpcRequest("Commit", nil, nil), "", true},
		{"partitioned DML begins", grpcRequest("BeginTransaction", pdml, prefix), db, true},
		{"read-write begin", grpcRequest("BeginTransaction", rw, prefix), "", false},
		{"read-only begin", grpcRequest("BeginTransaction", ro, prefix), "", false},
		{"query", grpcRequest("ExecuteStreamingSql", nil, prefix), "", false},
		{"read", grpcRequest("StreamingRead", nil, prefix), "", false},
		{"rollback", grpcRequest("Rollback", nil, prefix), "", false},
		{"create session", grpcRequest("BatchCreateSessions", nil, prefix), "", false},
		{"another service", httptest.NewRequest(http.MethodPost, "/google.spanner.admin.database.v1.DatabaseAdmin/Commit", nil), "", false},
		{"REST commit", httptest.NewRequest(http.MethodPost, "/v1/"+db+"/sessions/s1:commit", strings.NewReader("{}")), db, true},
		{"REST batch write", httptest.NewRequest(http.MethodPost, "/v1/"+db+"/sessions/s1:batchWrite", strings.NewReader("{}")), db, true},
		{"REST partitioned DML begins", httptest.NewRequest(http.MethodPost, "/v1/"+db+"/sessions/s1:beginTransaction", strings.NewReader(`{"options":{"partitionedDml":{}}}`)), db, true},
		{"REST read-write begin", httptest.NewRequest(http.MethodPost, "/v1/"+db+"/sessions/s1:beginTransaction", strings.NewReader(`{"options":{"readWrite":{}}}`)), "", false},
		{"REST query", httptest.NewRequest(http.MethodPost, "/v1/"+db+"/sessions/s1:executeSql", strings.NewReader("{}")), "", false},
		{"REST get", httptest.NewRequest(http.MethodGet, "/v1/"+db+"/sessions/s1", nil), "", false},
	} {
		body, _ := io.ReadAll(c.req.Body)
		c.req.Body = io.NopCloser(bytes.NewReader(body))
		gotDB, gotWrite := dataWrite(c.req)
		if gotWrite != c.wantWrite || gotDB != c.db {
			t.Errorf("%s: got (%q, %v), want (%q, %v)", c.name, gotDB, gotWrite, c.db, c.wantWrite)
		}
		// The proxy still sees the whole body after it was read ahead.
		if rest, _ := io.ReadAll(c.req.Body); !bytes.Equal(rest, body) {
			t.Errorf("%s: body after dataWrite is %d bytes, want %d", c.name, len(rest), len(body))
		}
	}
}

func TestRowsPath(t *testing.T) {
	s := &Service{stateDir: "/state"}
	if p, ok := s.rowsPath("projects/my-project/instances/main/databases/shop"); !ok || p != "/state/projects/my-project/spanner/main.shop.rows" {
		t.Errorf("path %q %v", p, ok)
	}
	for _, bad := range []string{"", "projects/p/instances/i", "projects/p/instances/../databases/d", "projects/p/instances/i/databases/..", "projects/p/instances/i/databases/d/sessions/s", "folders/p/instances/i/databases/d"} {
		if p, ok := s.rowsPath(bad); ok {
			t.Errorf("%q gave %q", bad, p)
		}
	}
}
