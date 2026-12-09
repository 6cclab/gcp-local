package bigquery

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	pb "cloud.google.com/go/bigquery/storage/apiv1/storagepb"
	"github.com/hamba/avro/v2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/6cclab/stackyard/pkg/gcp/bqsql"
)

type avroField struct {
	Name string `json:"name"`
	Type any    `json:"type"`
}

func avroRecord(name string, cols []column) map[string]any {
	fields := make([]avroField, 0, len(cols))
	for _, col := range cols {
		var typ any
		switch normalType(col.Type) {
		case "INTEGER":
			typ = "long"
		case "FLOAT":
			typ = "double"
		case "BOOLEAN":
			typ = "boolean"
		case "BYTES":
			typ = "bytes"
		case "DATE":
			typ = map[string]any{"type": "int", "logicalType": "date"}
		case "TIME":
			typ = map[string]any{"type": "long", "logicalType": "time-micros"}
		case "TIMESTAMP":
			typ = map[string]any{"type": "long", "logicalType": "timestamp-micros"}
		case "DATETIME":
			typ = map[string]any{"type": "string", "logicalType": "datetime"}
		case "JSON":
			typ = map[string]any{"type": "string", "sqlType": "JSON"}
		case "GEOGRAPHY":
			typ = map[string]any{"type": "string", "sqlType": "GEOGRAPHY"}
		case "NUMERIC":
			typ = map[string]any{"type": "bytes", "logicalType": "decimal", "precision": 38, "scale": 9}
		case "BIGNUMERIC":
			typ = map[string]any{"type": "bytes", "logicalType": "decimal", "precision": 77, "scale": 38}
		case "RECORD":
			typ = avroRecord(name+"_"+col.Name, col.Fields)
		default:
			typ = "string"
		}
		switch strings.ToUpper(col.Mode) {
		case "REPEATED":
			typ = map[string]any{"type": "array", "items": typ}
		case "REQUIRED":
		default:
			typ = []any{"null", typ}
		}
		fields = append(fields, avroField{Name: col.Name, Type: typ})
	}
	return map[string]any{"type": "record", "name": name, "fields": fields}
}

func avroRow(cols []column, row map[string]any) (map[string]any, error) {
	out := make(map[string]any, len(cols))
	for _, col := range cols {
		value, err := avroValue(col, row[col.Name])
		if err != nil {
			return nil, fmt.Errorf("%s: %w", col.Name, err)
		}
		out[col.Name] = value
	}
	return out, nil
}

func avroValue(col column, value any) (any, error) {
	if repeated(col) {
		col.Mode = ""
		items, _ := value.([]any)
		out := make([]any, 0, len(items))
		for _, item := range items {
			v, err := avroValue(col, item)
			if err != nil {
				return nil, err
			}
			out = append(out, v)
		}
		return out, nil
	}
	if value == nil {
		return nil, nil
	}
	str := fmt.Sprint(value)
	switch normalType(col.Type) {
	case "INTEGER":
		return strconv.ParseInt(str, 10, 64)
	case "FLOAT":
		return strconv.ParseFloat(str, 64)
	case "BOOLEAN":
		return strconv.ParseBool(str)
	case "BYTES":
		return base64.StdEncoding.DecodeString(str)
	case "NUMERIC", "BIGNUMERIC":
		n, ok := new(big.Rat).SetString(str)
		if !ok {
			return nil, fmt.Errorf("invalid decimal %q", str)
		}
		return n, nil
	case "TIMESTAMP":
		if seconds, err := strconv.ParseFloat(str, 64); err == nil {
			return time.UnixMicro(int64(math.Round(seconds * 1_000_000))).UTC(), nil
		}
		return time.Parse(time.RFC3339Nano, str)
	case "DATE":
		return time.Parse(time.DateOnly, str)
	case "TIME":
		t, err := time.Parse("15:04:05.999999", str)
		if err != nil {
			return nil, err
		}
		return time.Duration(t.Hour())*time.Hour + time.Duration(t.Minute())*time.Minute + time.Duration(t.Second())*time.Second + time.Duration(t.Nanosecond()), nil
	case "RECORD":
		row, ok := value.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("invalid record")
		}
		return avroRow(col.Fields, row)
	}
	return str, nil
}

// The upstream Avro writer puts the project ID in the Avro namespace, which
// fails for IDs containing hyphens. Encode Avro locally from the same SQL rows.
func (s *storageRead) readAvro(ctx context.Context, em *emulator, table bqsql.Table, options *pb.ReadSession_TableReadOptions, snapshot *readSnapshot) (*pb.AvroSchema, error) {
	_, path, err := tablePath(table.Project + "." + table.Dataset + "." + table.Name)
	if err != nil {
		return nil, err
	}
	em.writes.Lock()
	defer em.writes.Unlock()
	cols, err := s.service.schemaOf(ctx, em, path)
	if err != nil {
		return nil, storageError(err)
	}

	selected, err := storageSelectedColumns(cols, options.SelectedFields)
	if err != nil {
		return nil, err
	}
	projection := make([]string, len(selected))
	for i, col := range selected {
		projection[i] = bqsql.Quote(col.Name)
	}

	raw, err := json.Marshal(avroRecord("BigQueryRow", selected))
	if err != nil {
		return nil, err
	}
	schema, err := avro.ParseBytes(raw)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	avroSchema := &pb.AvroSchema{Schema: string(raw)}
	query := "SELECT " + strings.Join(projection, ",") + " FROM " + table.SQL()
	if options.RowRestriction != "" {
		query += " WHERE (" + options.RowRestriction + ")"
	}
	body, _ := json.Marshal(map[string]any{"query": query, "useLegacySql": false})
	queryPath := "/bigquery/v2/projects/" + table.Project + "/queries"
	res, err := s.service.forward(ctx, em, http.MethodPost, queryPath, "", "", body)
	for {
		if err != nil {
			return nil, err
		}
		if res.status >= 300 {
			return nil, status.Errorf(codes.InvalidArgument, "Storage Read query: %s", res.body)
		}
		var page struct {
			Rows         []struct{ F []cell }
			PageToken    string
			JobReference struct{ JobID, Location string }
		}
		if err := json.Unmarshal(res.body, &page); err != nil {
			return nil, err
		}
		for start := 0; start < len(page.Rows); start += 4096 {
			stop := min(start+4096, len(page.Rows))
			var buf bytes.Buffer
			encoder := avro.NewEncoderForSchema(schema, &buf)
			for _, record := range page.Rows[start:stop] {
				row, err := avroRow(selected, decodeRow(selected, record.F))
				if err != nil {
					return nil, err
				}
				if err := encoder.Encode(row); err != nil {
					return nil, err
				}
			}
			count := int64(stop - start)
			snapshot.count += count
			snapshot.batches = append(snapshot.batches, &pb.ReadRowsResponse{
				RowCount: count, Rows: &pb.ReadRowsResponse_AvroRows{AvroRows: &pb.AvroRows{SerializedBinaryRows: buf.Bytes(), RowCount: count}},
				Schema: &pb.ReadRowsResponse_AvroSchema{AvroSchema: avroSchema},
			})
		}
		if page.PageToken == "" {
			return avroSchema, nil
		}
		params := url.Values{"pageToken": {page.PageToken}, "location": {page.JobReference.Location}}
		res, err = s.service.forward(ctx, em, http.MethodGet, queryPath+"/"+url.PathEscape(page.JobReference.JobID), params.Encode(), "", nil)
	}
}

func storageSelectedColumns(cols []column, fields []string) ([]column, error) {
	if len(fields) == 0 {
		return cols, nil
	}
	var selected []column
	for _, col := range cols {
		for _, field := range fields {
			if strings.EqualFold(field, col.Name) {
				selected = append(selected, col)
				break
			}
		}
	}
	if len(selected) != len(fields) {
		return nil, status.Error(codes.InvalidArgument, "Storage Read requires selected fields to name distinct columns of the table.")
	}
	return selected, nil
}
