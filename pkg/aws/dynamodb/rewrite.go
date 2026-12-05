package dynamodb

import (
	"bytes"
	"encoding/json"
	"hash/crc32"
	"strconv"
	"strings"
)

// DynamoDB Local keeps one database per access key and region, and names
// every table in its ARNs with its own account and region. The proxy signs
// with the caller's account as the access key (DynamoDB Local reads the key
// and doesn't check the signature), so each account and region gets its own
// tables, and swaps ARNs between DynamoDB Local's form and the caller's on
// the way in and out.

// localARN is how DynamoDB Local starts every ARN it returns.
const localARN = "arn:aws:dynamodb:ddblocal:000000000000:"

func callerARN(account, region string) string {
	return "arn:aws:dynamodb:" + region + ":" + account + ":"
}

// toLocal rewrites the caller's DynamoDB ARNs in a request body to DynamoDB
// Local's.
func toLocal(body []byte, account, region string) []byte {
	return bytes.ReplaceAll(body, []byte(callerARN(account, region)), []byte(localARN))
}

// fromLocal rewrites DynamoDB Local's ARNs in a response body to the
// caller's.
func fromLocal(body []byte, account, region string) []byte {
	return bytes.ReplaceAll(body, []byte(localARN), []byte(callerARN(account, region)))
}

// authorization is the SigV4 header DynamoDB Local reads the access key and
// region from.
func authorization(account, region, date string) string {
	return "AWS4-HMAC-SHA256 Credential=" + account + "/" + date + "/" + region +
		"/dynamodb/aws4_request, SignedHeaders=host;x-amz-date, Signature=0"
}

// crc is the x-amz-crc32 header the SDKs check a response body against.
func crc(body []byte) string {
	return strconv.FormatUint(uint64(crc32.ChecksumIEEE(body)), 10)
}

// localError reads a DynamoDB error body ({"__type": "ns#Code", "message"}).
// DynamoDB Local spells the message key either way.
func localError(body []byte) (code, message string) {
	var e struct {
		Type    string `json:"__type"`
		Message string `json:"Message"`
		Lower   string `json:"message"`
	}
	json.Unmarshal(body, &e)
	code = e.Type
	if i := strings.LastIndexByte(code, '#'); i >= 0 {
		code = code[i+1:]
	}
	message = e.Message
	if message == "" {
		message = e.Lower
	}
	return code, message
}

// tableFromARN returns the table an ARN names in the caller's account and
// region ("arn:aws:dynamodb:REGION:ACCOUNT:table/NAME").
func tableFromARN(arn, account, region string) (string, bool) {
	rest, ok := strings.CutPrefix(arn, callerARN(account, region)+"table/")
	if !ok || rest == "" || strings.Contains(rest, "/") {
		return "", false
	}
	return rest, true
}

// warmThroughput is what AWS reports for a new table or index. DynamoDB
// Local reports none, and the AWS provider waits for it to be ACTIVE.
var warmThroughput = json.RawMessage(`{"ReadUnitsPerSecond":12000,"WriteUnitsPerSecond":4000,"Status":"ACTIVE"}`)

// withWarmThroughput adds warmThroughput to the table description in a
// CreateTable, DescribeTable, UpdateTable or DeleteTable response ("Table"
// or "TableDescription") and to its global secondary indexes, where
// missing. Anything it can't read is returned unchanged.
func withWarmThroughput(body []byte) []byte {
	var resp map[string]json.RawMessage
	if json.Unmarshal(body, &resp) != nil {
		return body
	}
	changed := false
	for _, key := range []string{"Table", "TableDescription"} {
		raw, ok := resp[key]
		if !ok {
			continue
		}
		var table map[string]json.RawMessage
		if json.Unmarshal(raw, &table) != nil {
			return body
		}
		if _, ok := table["WarmThroughput"]; !ok {
			table["WarmThroughput"] = warmThroughput
		}
		if raw, ok := table["GlobalSecondaryIndexes"]; ok {
			var indexes []map[string]json.RawMessage
			if json.Unmarshal(raw, &indexes) != nil {
				return body
			}
			for _, ix := range indexes {
				if _, ok := ix["WarmThroughput"]; !ok {
					ix["WarmThroughput"] = warmThroughput
				}
			}
			table["GlobalSecondaryIndexes"], _ = json.Marshal(indexes)
		}
		resp[key], _ = json.Marshal(table)
		changed = true
	}
	if !changed {
		return body
	}
	out, err := json.Marshal(resp)
	if err != nil {
		return body
	}
	return out
}

// withoutField returns a JSON object without one top-level field, and that
// field's value.
func withoutField(body []byte, field string) ([]byte, json.RawMessage, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(body, &m); err != nil {
		return nil, nil, err
	}
	v, ok := m[field]
	if !ok {
		return body, nil, nil
	}
	delete(m, field)
	out, err := json.Marshal(m)
	return out, v, err
}
