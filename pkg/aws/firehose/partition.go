package firehose

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/itchyny/gojq"
)

// Partition key namespaces of a Firehose prefix.
const (
	queryKeyNamespace  = "partitionKeyFromQuery"
	lambdaKeyNamespace = "partitionKeyFromLambda"
)

var partitionExpr = regexp.MustCompile(`!\{(partitionKeyFromQuery|partitionKeyFromLambda):([^}]*)\}`)

// PartitionKeyName is how a key is held on a record: "namespace:name", as it
// is written in a prefix.
func PartitionKeyName(namespace, name string) string { return namespace + ":" + name }

// ExtractPartitionKeys runs a MetadataExtraction JQ query over one JSON
// record. The query builds an object, like {customer_id: .customer_id}, and
// each of its fields becomes a partition key. A field that is null, missing or
// not a scalar fails the record, as in AWS.
func ExtractPartitionKeys(query string, data []byte) (map[string]string, error) {
	parsed, err := gojq.Parse(query)
	if err != nil {
		return nil, fmt.Errorf("the JQ query isn't valid: %w", err)
	}
	var input any
	if err := json.Unmarshal(data, &input); err != nil {
		return nil, fmt.Errorf("the record isn't valid JSON: %w", err)
	}
	next, ok := parsed.Run(input).Next()
	if !ok {
		return nil, fmt.Errorf("the JQ query returned no value")
	}
	if err, isErr := next.(error); isErr {
		return nil, err
	}
	fields, ok := next.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("the JQ query must return an object of partition keys")
	}
	keys := make(map[string]string, len(fields))
	for name, value := range fields {
		switch v := value.(type) {
		case string:
			if v == "" {
				return nil, fmt.Errorf("partition key %q is empty", name)
			}
			keys[name] = v
		case int:
			keys[name] = strconv.Itoa(v)
		case float64:
			keys[name] = strconv.FormatFloat(v, 'f', -1, 64)
		case bool:
			keys[name] = strconv.FormatBool(v)
		default:
			return nil, fmt.Errorf("partition key %q is null or isn't a string, number or boolean", name)
		}
	}
	return keys, nil
}

// ExpandPartitionKeys replaces !{partitionKeyFromQuery:k} and
// !{partitionKeyFromLambda:k} in a prefix with the record's keys, which are
// named like PartitionKeyName. Other expressions stay for the time expansion.
func ExpandPartitionKeys(prefix string, keys map[string]string) (string, error) {
	var missing string
	out := partitionExpr.ReplaceAllStringFunc(prefix, func(m string) string {
		parts := partitionExpr.FindStringSubmatch(m)
		value, ok := keys[PartitionKeyName(parts[1], parts[2])]
		if !ok && missing == "" {
			missing = parts[1] + ":" + parts[2]
		}
		return value
	})
	if missing != "" {
		return "", fmt.Errorf("the record has no value for partition key %s", missing)
	}
	return out, nil
}

// Deaggregate splits one record into the records it holds. kind is "JSON"
// (concatenated JSON documents) or "DELIMITED" (split at delimiter).
func Deaggregate(kind, delimiter string, data []byte) ([][]byte, error) {
	switch kind {
	case "JSON":
		decoder := json.NewDecoder(bytes.NewReader(data))
		var out [][]byte
		for decoder.More() {
			var raw json.RawMessage
			if err := decoder.Decode(&raw); err != nil {
				return nil, fmt.Errorf("the record isn't concatenated JSON: %w", err)
			}
			out = append(out, raw)
		}
		return out, nil
	case "DELIMITED":
		if delimiter == "" {
			return nil, fmt.Errorf("a delimited record needs a delimiter")
		}
		var out [][]byte
		for _, part := range bytes.Split(data, []byte(delimiter)) {
			if len(part) > 0 {
				out = append(out, part)
			}
		}
		return out, nil
	}
	return nil, fmt.Errorf("unknown SubRecordType %q", kind)
}

// processing is a destination's processors other than Lambda.
type processing struct {
	query      string // MetadataExtractionQuery
	deaggKind  string // SubRecordType, "" when off
	deaggDelim string
	appendDelm string
	appendOn   bool
}

func processingOf(dest destRec) processing {
	var out processing
	cfg, _ := dest.Config["ProcessingConfiguration"].(object)
	if cfg["Enabled"] != true {
		return out
	}
	processors, _ := cfg["Processors"].([]any)
	for _, value := range processors {
		p, _ := value.(object)
		params := map[string]string{}
		list, _ := p["Parameters"].([]any)
		for _, v := range list {
			param, _ := v.(object)
			params[str(param, "ParameterName")] = str(param, "ParameterValue")
		}
		switch str(p, "Type") {
		case "MetadataExtraction":
			out.query = params["MetadataExtractionQuery"]
		case "RecordDeAggregation":
			out.deaggKind, out.deaggDelim = params["SubRecordType"], params["Delimiter"]
		case "AppendDelimiterToRecord":
			out.appendOn = true
			out.appendDelm = params["Delimiter"]
			if out.appendDelm == "" {
				out.appendDelm = "\n"
			}
		}
	}
	return out
}

// dynamicPartitioning reports whether a destination has dynamic partitioning
// on, and so writes one object per partition.
func (d destRec) dynamicPartitioning() bool {
	cfg, _ := d.Config["DynamicPartitioningConfiguration"].(object)
	return d.Key == "ExtendedS3DestinationDescription" && cfg["Enabled"] == true
}

// splitRecords turns aggregated records into their sub-records, with new
// record ids.
func (p processing) splitRecords(records []bufferedRecord) ([]bufferedRecord, []failedRecord) {
	if p.deaggKind == "" {
		return records, nil
	}
	var out []bufferedRecord
	var failed []failedRecord
	for _, record := range records {
		parts, err := Deaggregate(p.deaggKind, unescapeDelimiter(p.deaggDelim), record.Data)
		if err != nil {
			failed = append(failed, failedRecord{Attempts: 1, Arrival: record.Arrival, Code: "DynamicPartitioning.DeAggregationFailed", Message: err.Error(), Data: record.Data})
			continue
		}
		for _, part := range parts {
			out = append(out, bufferedRecord{ID: recordID(), Arrival: record.Arrival, Data: part})
		}
	}
	return out, failed
}

func unescapeDelimiter(s string) string {
	return strings.NewReplacer(`\n`, "\n", `\t`, "\t", `\r`, "\r").Replace(s)
}

// partition works out each record's partition prefix from its JQ and Lambda
// keys, and appends the delimiter. A record that can't be partitioned moves
// to batch.Failed.
func (s *Service) partition(batch *deliveryBatch) {
	p := processingOf(batch.Dest)
	prefix := str(batch.Dest.s3Config(), "Prefix")
	now := s.now().UnixMilli()
	kept := batch.Records[:0:0]
	for _, record := range batch.Records {
		fail := func(code string, err error) {
			batch.Failed = append(batch.Failed, failedRecord{Attempts: 1, Arrival: record.Arrival, Ended: now, Code: code, Message: err.Error(), Data: record.Data})
		}
		keys := map[string]string{}
		for k, v := range record.PartitionKeys {
			keys[k] = v
		}
		if p.query != "" {
			extracted, err := ExtractPartitionKeys(p.query, record.Data)
			if err != nil {
				fail("DynamicPartitioning.MetadataExtractionFailed", err)
				continue
			}
			for k, v := range extracted {
				keys[PartitionKeyName(queryKeyNamespace, k)] = v
			}
		}
		expanded, err := ExpandPartitionKeys(prefix, keys)
		if err != nil {
			fail("DynamicPartitioning.MissingPartitionKey", err)
			continue
		}
		record.Partition = expanded
		if p.appendOn {
			record.Data = append(append([]byte{}, record.Data...), unescapeDelimiter(p.appendDelm)...)
		}
		kept = append(kept, record)
	}
	batch.Records = kept
}

// partitionGroups groups records by partition prefix, in order of first use.
func partitionGroups(records []bufferedRecord) (prefixes []string, groups map[string][]bufferedRecord) {
	groups = map[string][]bufferedRecord{}
	for _, record := range records {
		if _, ok := groups[record.Partition]; !ok {
			prefixes = append(prefixes, record.Partition)
		}
		groups[record.Partition] = append(groups[record.Partition], record)
	}
	return prefixes, groups
}
