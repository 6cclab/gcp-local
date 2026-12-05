package firehose

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	httpDestination   = "HttpEndpointDestinationDescription"
	splunkDestination = "SplunkDestinationDescription"
)

type endpointRequest struct {
	RequestID string           `json:"requestId"`
	Timestamp int64            `json:"timestamp"`
	Records   []endpointRecord `json:"records"`
}

type endpointRecord struct {
	Data []byte `json:"data"`
}

var endpointClient = &http.Client{
	Timeout:       30 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func httpEndpointRequest(ctx context.Context, arn string, batch *deliveryBatch) (*http.Request, error) {
	cfg := batch.Dest.Config
	endpoint, _ := cfg["EndpointConfiguration"].(object)
	settings, _ := cfg["RequestConfiguration"].(object)
	payload := endpointRequest{RequestID: batch.ID, Timestamp: batch.RequestTime}
	for _, record := range batch.Records {
		payload.Records = append(payload.Records, endpointRecord{record.Data})
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	gzipped := str(settings, "ContentEncoding") == "GZIP"
	if gzipped {
		body = gzipBody(body)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, str(endpoint, "Url"), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Amz-Firehose-Protocol-Version", "1.0")
	req.Header.Set("X-Amz-Firehose-Request-Id", batch.ID)
	req.Header.Set("X-Amz-Firehose-Source-Arn", arn)
	if key := str(endpoint, "AccessKey"); key != "" {
		req.Header.Set("X-Amz-Firehose-Access-Key", key)
	}
	if gzipped {
		req.Header.Set("Content-Encoding", "gzip")
	}
	if attrs, ok := settings["CommonAttributes"].([]any); ok && len(attrs) > 0 {
		values := make(map[string]string, len(attrs))
		for _, attr := range attrs {
			a, _ := attr.(object)
			values[str(a, "AttributeName")] = str(a, "AttributeValue")
		}
		header, err := json.Marshal(object{"commonAttributes": values})
		if err != nil {
			return nil, err
		}
		req.Header.Set("X-Amz-Firehose-Common-Attributes", string(header))
	}
	return req, nil
}

func splunkRequest(ctx context.Context, batch *deliveryBatch) (*http.Request, error) {
	cfg := batch.Dest.Config
	u, err := url.Parse(str(cfg, "HECEndpoint"))
	if err != nil {
		return nil, err
	}
	kind := "event"
	if str(cfg, "HECEndpointType") == "Raw" {
		kind = "raw"
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/services/collector/" + kind
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(joinRecords(batch.Records)))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Splunk "+str(cfg, "HECToken"))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Splunk-Request-Channel", batch.ID)
	if kind == "raw" {
		req.Header.Set("Content-Type", "text/plain")
	}
	return req, nil
}

// ackTimeout is HECAcknowledgmentTimeoutInSeconds, 180 seconds by default.
func ackTimeout(cfg object) time.Duration {
	if seconds, ok := cfg["HECAcknowledgmentTimeoutInSeconds"].(float64); ok && seconds > 0 {
		return time.Duration(seconds) * time.Second
	}
	return 180 * time.Second
}

// pollSplunkAck asks the HEC whether the batch's ack id is indexed, on the
// batch's channel.
func pollSplunkAck(ctx context.Context, batch *deliveryBatch) (bool, error) {
	cfg := batch.Dest.Config
	u, err := url.Parse(str(cfg, "HECEndpoint"))
	if err != nil {
		return false, err
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/services/collector/ack"
	u.RawQuery = url.Values{"channel": {batch.ID}}.Encode()
	body, err := json.Marshal(object{"acks": []int64{*batch.AckID}})
	if err != nil {
		return false, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(body))
	if err != nil {
		return false, err
	}
	req.Header.Set("Authorization", "Splunk "+str(cfg, "HECToken"))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Splunk-Request-Channel", batch.ID)
	resp, err := endpointClient.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return false, err
	}
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("Splunk HEC acknowledgment check returned HTTP %d", resp.StatusCode)
	}
	var response struct {
		Acks map[string]bool `json:"acks"`
	}
	if err := json.Unmarshal(data, &response); err != nil {
		return false, err
	}
	return response.Acks[strconv.FormatInt(*batch.AckID, 10)], nil
}

func verifyEndpointResponse(status int, body []byte, id string) error {
	if status != http.StatusOK {
		return fmt.Errorf("endpoint returned HTTP %d", status)
	}
	var response struct {
		RequestID string `json:"requestId"`
		Timestamp *int64 `json:"timestamp"`
	}
	if err := json.Unmarshal(body, &response); err != nil || response.RequestID != id || response.Timestamp == nil {
		return fmt.Errorf("endpoint response must contain the matching requestId and an integer timestamp")
	}
	return nil
}

func sendEndpoint(ctx context.Context, arn string, batch *deliveryBatch) error {
	var req *http.Request
	var err error
	if batch.Dest.Key == httpDestination {
		req, err = httpEndpointRequest(ctx, arn, batch)
	} else {
		req, err = splunkRequest(ctx, batch)
	}
	if err != nil {
		return err
	}
	resp, err := endpointClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	const maxResponse = 1 << 20
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil {
		return err
	}
	if len(body) > maxResponse {
		return fmt.Errorf("endpoint response exceeds %d bytes", maxResponse)
	}
	if batch.Dest.Key == httpDestination {
		return verifyEndpointResponse(resp.StatusCode, body, batch.ID)
	}
	var hec struct {
		Code  *int   `json:"code"`
		AckID *int64 `json:"ackId"`
	}
	if resp.StatusCode != http.StatusOK || json.Unmarshal(body, &hec) != nil || hec.Code == nil || *hec.Code != 0 {
		return fmt.Errorf("Splunk HEC rejected the batch (HTTP %d)", resp.StatusCode)
	}
	// A HEC token with indexer acknowledgment on answers with an ack id; the
	// batch isn't delivered until it is acked.
	batch.AckID = hec.AckID
	return nil
}

func gzipBody(body []byte) []byte {
	var compressed bytes.Buffer
	w := gzip.NewWriter(&compressed)
	// Writes and Close cannot fail for a bytes.Buffer.
	w.Write(body)
	w.Close()
	return compressed.Bytes()
}
