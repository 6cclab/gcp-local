package firehose

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/parquet-go/parquet-go"
	"github.com/parquet-go/parquet-go/compress/gzip"
	"github.com/parquet-go/parquet-go/compress/snappy"
)

// Column types of an inferred schema.
const (
	colBool   = "boolean"
	colInt    = "bigint"
	colDouble = "double"
	colString = "string"
)

// Column is one column of the schema Firehose converts records to.
type Column struct {
	Name string
	Type string
}

// formatConversion is a destination's DataFormatConversionConfiguration.
type formatConversion struct {
	enabled         bool
	output          string // "Parquet" or "Orc"
	compression     string
	lowerCase       bool
	columnToJSONKey map[string]string
}

func conversionOf(dest destRec) formatConversion {
	cfg, _ := dest.Config["DataFormatConversionConfiguration"].(object)
	if dest.Key != "ExtendedS3DestinationDescription" || cfg["Enabled"] != true {
		return formatConversion{}
	}
	out := formatConversion{enabled: true, lowerCase: true}
	input, _ := cfg["InputFormatConfiguration"].(object)
	deserializer, _ := input["Deserializer"].(object)
	if open, ok := deserializer["OpenXJsonSerDe"].(object); ok {
		if v, ok := open["CaseInsensitive"].(bool); ok {
			out.lowerCase = v
		}
		if mapping, ok := open["ColumnToJsonKeyMappings"].(object); ok {
			out.columnToJSONKey = map[string]string{}
			for column, key := range mapping {
				out.columnToJSONKey[column], _ = key.(string)
			}
		}
	}
	output, _ := cfg["OutputFormatConfiguration"].(object)
	serializer, _ := output["Serializer"].(object)
	if parquetCfg, ok := serializer["ParquetSerDe"].(object); ok {
		out.output, out.compression = "Parquet", str(parquetCfg, "Compression")
		if out.compression == "" {
			out.compression = "SNAPPY"
		}
	} else if orcCfg, ok := serializer["OrcSerDe"].(object); ok {
		out.output, out.compression = "Orc", str(orcCfg, "Compression")
	}
	return out
}

func (f formatConversion) extension() string {
	if f.output == "Orc" {
		return ".orc"
	}
	return ".parquet"
}

// parseJSONRecords reads the JSON objects of one record: Firehose accepts
// several, concatenated or on separate lines.
func parseJSONRecords(data []byte) ([]map[string]any, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var rows []map[string]any
	for decoder.More() {
		var row map[string]any
		if err := decoder.Decode(&row); err != nil {
			return nil, fmt.Errorf("the record isn't a JSON object: %w", err)
		}
		if row == nil {
			return nil, fmt.Errorf("the record isn't a JSON object")
		}
		rows = append(rows, row)
	}
	if len(rows) == 0 {
		return nil, fmt.Errorf("the record has no JSON object")
	}
	return rows, nil
}

// InferSchema derives columns from JSON rows, as aws-local has no Glue to
// read a table from: a column per key, typed from its values. Values that
// disagree, and nested objects and arrays, become strings (nested ones as
// JSON text).
func InferSchema(rows []map[string]any) []Column {
	types := map[string]string{}
	for _, row := range rows {
		for name, value := range row {
			t := valueType(value)
			switch {
			case t == "":
			case types[name] == "":
				types[name] = t
			case types[name] == t:
			case types[name] == colInt && t == colDouble, types[name] == colDouble && t == colInt:
				types[name] = colDouble
			default:
				types[name] = colString
			}
		}
	}
	columns := make([]Column, 0, len(types))
	for name, t := range types {
		columns = append(columns, Column{name, t})
	}
	sort.Slice(columns, func(i, j int) bool { return columns[i].Name < columns[j].Name })
	return columns
}

func valueType(v any) string {
	switch v := v.(type) {
	case nil:
		return ""
	case bool:
		return colBool
	case json.Number:
		if _, err := v.Int64(); err == nil {
			return colInt
		}
		return colDouble
	}
	return colString
}

func cellOf(column Column, v any) any {
	if v == nil {
		return nil
	}
	switch column.Type {
	case colBool:
		b, _ := v.(bool)
		return b
	case colInt:
		n, _ := v.(json.Number).Int64()
		return n
	case colDouble:
		if n, ok := v.(json.Number); ok {
			f, _ := n.Float64()
			return f
		}
	}
	switch v := v.(type) {
	case string:
		return v
	case json.Number:
		return v.String()
	}
	encoded, _ := json.Marshal(v)
	return string(encoded)
}

// convertRecords writes the records of a batch as one Parquet file. A record
// that isn't JSON is returned in failed, to go to the format-conversion-failed
// prefix.
func convertRecords(f formatConversion, records []bufferedRecord) (body []byte, failed []failedRecord, err error) {
	if f.output != "Parquet" {
		return nil, nil, fmt.Errorf("aws-local can't write %s files; use ParquetSerDe.", strings.ToUpper(f.output))
	}
	var rows []map[string]any
	for _, record := range records {
		parsed, parseErr := parseJSONRecords(record.Data)
		if parseErr != nil {
			failed = append(failed, failedRecord{Attempts: 1, Arrival: record.Arrival, Code: "DataFormatConversion.ParseError", Message: parseErr.Error(), Data: record.Data})
			continue
		}
		for _, row := range parsed {
			rows = append(rows, f.normalize(row))
		}
	}
	if len(rows) == 0 {
		return nil, failed, nil
	}
	columns := InferSchema(rows)
	group := parquet.Group{}
	for _, column := range columns {
		var node parquet.Node
		switch column.Type {
		case colBool:
			node = parquet.Leaf(parquet.BooleanType)
		case colInt:
			node = parquet.Leaf(parquet.Int64Type)
		case colDouble:
			node = parquet.Leaf(parquet.DoubleType)
		default:
			node = parquet.String()
		}
		group[column.Name] = parquet.Optional(node)
	}
	options := []parquet.WriterOption{parquet.NewSchema("firehose", group)}
	switch f.compression {
	case "SNAPPY":
		options = append(options, parquet.Compression(&snappy.Codec{}))
	case "GZIP":
		options = append(options, parquet.Compression(&gzip.Codec{}))
	}
	var out bytes.Buffer
	writer := parquet.NewGenericWriter[map[string]any](&out, options...)
	cells := make([]map[string]any, len(rows))
	for i, row := range rows {
		cell := make(map[string]any, len(columns))
		for _, column := range columns {
			if v := cellOf(column, row[column.Name]); v != nil {
				cell[column.Name] = v
			}
		}
		cells[i] = cell
	}
	if _, err := writer.Write(cells); err != nil {
		return nil, nil, err
	}
	if err := writer.Close(); err != nil {
		return nil, nil, err
	}
	return out.Bytes(), failed, nil
}

// normalize applies the OpenX SerDe's key handling: ColumnToJsonKeyMappings
// rename a JSON key to a column, and keys are lower-cased unless
// CaseInsensitive is false.
func (f formatConversion) normalize(row map[string]any) map[string]any {
	out := make(map[string]any, len(row))
	byKey := map[string]string{}
	for column, key := range f.columnToJSONKey {
		byKey[key] = column
	}
	for key, value := range row {
		if column, ok := byKey[key]; ok {
			key = column
		} else if f.lowerCase {
			key = strings.ToLower(key)
		}
		out[key] = value
	}
	return out
}
