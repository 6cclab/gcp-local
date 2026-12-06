package sfn

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/parquet-go/parquet-go"
)

// The readers below turn the bytes of an S3 object into the items of a
// distributed Map state.

func csvDelimiter(name string) rune {
	switch name {
	case "PIPE":
		return '|'
	case "SEMICOLON":
		return ';'
	case "SPACE":
		return ' '
	case "TAB":
		return '\t'
	}
	return ','
}

// parseCSV reads a delimited file. Every value is a string. A row with fewer
// fields than the header gets empty strings, and extra fields are dropped.
func parseCSV(body []byte, delimiter, headerLocation string, headers []string) ([]any, error) {
	reader := csv.NewReader(bytes.NewReader(body))
	reader.Comma = csvDelimiter(delimiter)
	reader.FieldsPerRecord = -1
	reader.LazyQuotes = true
	reader.ReuseRecord = false
	rows, err := reader.ReadAll()
	if err != nil {
		return nil, fmt.Errorf("The CSV could not be parsed: %v", err)
	}
	if headerLocation != "GIVEN" {
		if len(rows) == 0 {
			return []any{}, nil
		}
		headers, rows = slices.Clone(rows[0]), rows[1:]
	}
	if len(headers) == 0 {
		return nil, fmt.Errorf("The CSV has no header. Set CSVHeaderLocation to FIRST_ROW or GIVEN.")
	}
	items := make([]any, 0, len(rows))
	for _, row := range rows {
		if len(row) == 1 && row[0] == "" {
			continue
		}
		item := make(map[string]any, len(headers))
		for i, name := range headers {
			if i < len(row) {
				item[name] = row[i]
			} else {
				item[name] = ""
			}
		}
		items = append(items, item)
	}
	return items, nil
}

// parseJSONL reads one JSON value per line, skipping blank lines.
func parseJSONL(body []byte) ([]any, error) {
	items := []any{}
	scanner := bufio.NewScanner(bytes.NewReader(body))
	scanner.Buffer(nil, 8<<20)
	for line := 1; scanner.Scan(); line++ {
		text := bytes.TrimSpace(scanner.Bytes())
		if len(text) == 0 {
			continue
		}
		var item any
		if err := json.Unmarshal(text, &item); err != nil {
			return nil, fmt.Errorf("Line %d of the JSON Lines file is not valid JSON: %v", line, err)
		}
		items = append(items, item)
	}
	return items, scanner.Err()
}

// parseJSONItems reads a JSON file whose array, or object, holds the items.
// An object's members become {"Key": ..., "Value": ...} items. The pointer
// (RFC 6901) selects a nested array or object.
func parseJSONItems(body []byte, pointer string) ([]any, error) {
	var value any
	if err := json.Unmarshal(body, &value); err != nil {
		return nil, fmt.Errorf("The JSON file is not valid JSON: %v", err)
	}
	if pointer != "" {
		for _, part := range strings.Split(strings.TrimPrefix(pointer, "/"), "/") {
			part = strings.ReplaceAll(strings.ReplaceAll(part, "~1", "/"), "~0", "~")
			switch node := value.(type) {
			case map[string]any:
				child, ok := node[part]
				if !ok {
					return nil, fmt.Errorf("ItemsPointer %q does not match anything in the JSON file", pointer)
				}
				value = child
			case []any:
				index, err := strconv.Atoi(part)
				if err != nil || index < 0 || index >= len(node) {
					return nil, fmt.Errorf("ItemsPointer %q does not match anything in the JSON file", pointer)
				}
				value = node[index]
			default:
				return nil, fmt.Errorf("ItemsPointer %q does not match anything in the JSON file", pointer)
			}
		}
	}
	switch node := value.(type) {
	case []any:
		return node, nil
	case map[string]any:
		items := make([]any, 0, len(node))
		for _, key := range slices.Sorted(mapKeys(node)) {
			items = append(items, map[string]any{"Key": key, "Value": node[key]})
		}
		return items, nil
	}
	return nil, fmt.Errorf("The JSON file must contain an array or an object")
}

func mapKeys(m map[string]any) func(func(string) bool) {
	return func(yield func(string) bool) {
		for key := range m {
			if !yield(key) {
				return
			}
		}
	}
}

// parseParquet reads every row of a Parquet file as a JSON object. Text
// columns become strings, numbers become JSON numbers, and timestamps become
// RFC 3339 strings.
func parseParquet(body []byte) ([]any, error) {
	file, err := parquet.OpenFile(bytes.NewReader(body), int64(len(body)))
	if err != nil {
		return nil, fmt.Errorf("The Parquet file could not be read: %v", err)
	}
	reader := parquet.NewGenericReader[map[string]any](file, file.Schema())
	defer reader.Close()
	rows := make([]map[string]any, file.NumRows())
	for i := range rows {
		rows[i] = map[string]any{}
	}
	n, err := reader.Read(rows)
	if err != nil && err != io.EOF {
		return nil, fmt.Errorf("The Parquet file could not be read: %v", err)
	}
	items := make([]any, n)
	for i, row := range rows[:n] {
		items[i] = jsonValue(row)
	}
	return items, nil
}

// jsonValue converts a decoded Parquet value to the types a JSON document
// decodes to.
func jsonValue(value any) any {
	switch v := value.(type) {
	case nil, bool, string, float64:
		return v
	case []byte:
		return string(v)
	case time.Time:
		return v.UTC().Format(time.RFC3339Nano)
	case map[string]any:
		out := make(map[string]any, len(v))
		for key, child := range v {
			out[key] = jsonValue(child)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, child := range v {
			out[i] = jsonValue(child)
		}
		return out
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return fmt.Sprint(value)
	}
	var out any
	if json.Unmarshal(raw, &out) != nil {
		return fmt.Sprint(value)
	}
	return out
}

// athenaFile is one data file named by an Athena manifest.
type athenaFile struct{ Bucket, Key string }

// parseAthenaManifest reads an Athena manifest: the S3 URIs of the data
// files, one s3://bucket/key per line.

func parseAthenaManifest(body []byte) ([]athenaFile, error) {
	var files []athenaFile
	for number, line := range strings.Split(string(body), "\n") {
		line = strings.Trim(strings.TrimSpace(line), `"`)
		if line == "" {
			continue
		}
		rest, ok := strings.CutPrefix(line, "s3://")
		bucket, key, hasKey := strings.Cut(rest, "/")
		if !ok || !hasKey || bucket == "" || key == "" {
			return nil, fmt.Errorf("Line %d of the Athena manifest is not an s3://bucket/key URI: %s", number+1, line)
		}
		files = append(files, athenaFile{bucket, key})
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("The Athena manifest lists no data files")
	}
	return files, nil
}

// decompress unpacks a gzip object; other bytes pass through.
func decompress(key string, body []byte) ([]byte, error) {
	if !(strings.HasSuffix(key, ".gz") || bytes.HasPrefix(body, []byte{0x1f, 0x8b})) {
		return body, nil
	}
	reader, err := gzip.NewReader(bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("The object %s is not valid gzip: %v", key, err)
	}
	defer reader.Close()
	return io.ReadAll(reader)
}

// inventoryManifest is the part of an S3 Inventory manifest.json the reader
// needs: the column names and the data files.
type inventoryManifest struct {
	Bucket string
	Schema []string
	Files  []string
}

func parseInventoryManifest(body []byte) (*inventoryManifest, error) {
	var raw struct {
		DestinationBucket string `json:"destinationBucket"`
		FileSchema        string `json:"fileSchema"`
		Files             []struct {
			Key string `json:"key"`
		} `json:"files"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("The manifest is not valid JSON: %v", err)
	}
	manifest := &inventoryManifest{Bucket: strings.TrimPrefix(raw.DestinationBucket, "arn:aws:s3:::")}
	for _, column := range strings.Split(raw.FileSchema, ",") {
		if column = strings.TrimSpace(column); column != "" {
			manifest.Schema = append(manifest.Schema, column)
		}
	}
	for _, file := range raw.Files {
		manifest.Files = append(manifest.Files, file.Key)
	}
	if len(manifest.Schema) == 0 || manifest.Bucket == "" {
		return nil, fmt.Errorf("The manifest has no fileSchema or destinationBucket")
	}
	return manifest, nil
}

// batchItems groups items into the inputs of the child workflows: each is
// {"BatchInput": ..., "Items": [...]}, with at most maxItems items (0 for no
// limit) and at most maxBytes bytes of JSON.
func batchItems(items []any, maxItems, maxBytes int, batchInput any) ([]any, error) {
	size := func(items []any) (int, error) {
		input := map[string]any{"Items": items}
		if batchInput != nil {
			input["BatchInput"] = batchInput
		}
		raw, err := json.Marshal(input)
		return len(raw), err
	}
	base, err := size([]any{})
	if err != nil {
		return nil, err
	}
	var batches []any
	var current []any
	used := base
	flush := func() {
		if len(current) > 0 {
			batch := map[string]any{"Items": current}
			if batchInput != nil {
				batch["BatchInput"] = batchInput
			}
			batches = append(batches, batch)
			current, used = nil, base
		}
	}
	for _, item := range items {
		raw, err := json.Marshal(item)
		if err != nil {
			return nil, err
		}
		cost := len(raw)
		if len(current) > 0 {
			cost++ // the comma
		}
		if maxBytes > 0 && base+len(raw) > maxBytes {
			return nil, fmt.Errorf("An item is too large for MaxInputBytesPerBatch (%d bytes)", maxBytes)
		}
		if len(current) > 0 && (maxItems > 0 && len(current) >= maxItems || maxBytes > 0 && used+cost > maxBytes) {
			flush()
			cost = len(raw)
		}
		current = append(current, item)
		used += cost
	}
	flush()
	return batches, nil
}
