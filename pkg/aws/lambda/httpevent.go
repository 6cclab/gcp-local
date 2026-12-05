package lambda

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"mime"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// HTTPEventContext supplies routing and request metadata for an HTTP payload
// format 2.0 event.
type HTTPEventContext struct {
	RawPath, RouteKey, Stage, AccountID, DomainName, DomainPrefix, APIID, RequestID string
	Time                                                                            time.Time
	PathParameters, StageVariables                                                  map[string]string
	Authorizer                                                                      map[string]any
}

// BuildHTTPEvent returns an HTTP payload format 2.0 event without consuming the
// request body. RawPath may be supplied by the router after removing a prefix.
func BuildHTTPEvent(r *http.Request, body []byte, meta HTTPEventContext) json.RawMessage {
	rawPath := meta.RawPath
	if rawPath == "" {
		rawPath = r.URL.EscapedPath()
	}
	if rawPath == "" {
		rawPath = "/"
	}
	headers := map[string]string{}
	if r.Host != "" {
		headers["host"] = r.Host
	}
	var cookies []string
	for _, key := range slices.Sorted(maps.Keys(r.Header)) {
		values := r.Header[key]
		name := strings.ToLower(key)
		if name == "cookie" {
			for _, value := range values {
				for cookie := range strings.SplitSeq(value, ";") {
					if cookie = strings.TrimSpace(cookie); cookie != "" {
						cookies = append(cookies, cookie)
					}
				}
			}
			continue
		}
		joined := strings.Join(values, ",")
		if previous, exists := headers[name]; exists && name != "host" {
			joined = previous + "," + joined
		}
		headers[name] = joined
	}
	sourceIP, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		sourceIP = r.RemoteAddr
	}
	event := doc{
		"version": "2.0", "routeKey": meta.RouteKey, "rawPath": rawPath,
		"rawQueryString": r.URL.RawQuery, "headers": headers, "isBase64Encoded": false,
		"requestContext": doc{
			"routeKey": meta.RouteKey, "stage": meta.Stage, "domainName": meta.DomainName,
			"domainPrefix": meta.DomainPrefix, "accountId": meta.AccountID, "apiId": meta.APIID,
			"requestId": meta.RequestID, "time": meta.Time.UTC().Format("02/Jan/2006:15:04:05 -0700"),
			"timeEpoch": meta.Time.UnixMilli(),
			"http":      doc{"method": r.Method, "path": rawPath, "protocol": r.Proto, "sourceIp": sourceIP, "userAgent": r.UserAgent()},
		},
	}
	if len(meta.PathParameters) > 0 {
		event["pathParameters"] = meta.PathParameters
	}
	if len(meta.StageVariables) > 0 {
		event["stageVariables"] = meta.StageVariables
	}
	if len(meta.Authorizer) > 0 {
		event["requestContext"].(doc)["authorizer"] = meta.Authorizer
	}

	if len(cookies) > 0 {
		event["cookies"] = cookies
	}
	if query := r.URL.Query(); len(query) > 0 {
		params := make(map[string]string, len(query))
		for key, values := range query {
			params[key] = strings.Join(values, ",")
		}
		event["queryStringParameters"] = params
	}
	if len(body) > 0 {
		encoding := r.Header.Get("Content-Encoding")
		if (encoding == "" || strings.EqualFold(encoding, "identity")) && isTextBody(r.Header.Get("Content-Type"), body) {
			event["body"] = string(body)
		} else {
			event["body"], event["isBase64Encoded"] = base64.StdEncoding.EncodeToString(body), true
		}
	}
	encoded, _ := json.Marshal(event)
	return encoded
}

func isTextBody(contentType string, body []byte) bool {
	mediaType, _, _ := mime.ParseMediaType(contentType)
	return utf8.Valid(body) && (mediaType == "" || strings.HasPrefix(mediaType, "text/") ||
		mediaType == "application/json" || mediaType == "application/xml" ||
		mediaType == "application/x-www-form-urlencoded" || mediaType == "application/javascript" ||
		strings.HasSuffix(mediaType, "+json") || strings.HasSuffix(mediaType, "+xml"))
}

// MapHTTPResponse decodes an HTTP payload format 2.0 response. A valid JSON
// value without statusCode is sent as an ordinary JSON response.
func MapHTTPResponse(payload json.RawMessage) (int, http.Header, []byte, error) {
	header := make(http.Header)
	if !json.Valid(payload) {
		return 0, nil, nil, fmt.Errorf("Lambda returned invalid JSON")
	}
	var result map[string]json.RawMessage
	if json.Unmarshal(payload, &result) != nil || result["statusCode"] == nil {
		header.Set("Content-Type", "application/json")
		return http.StatusOK, header, payload, nil
	}

	var response struct {
		StatusCode      int               `json:"statusCode"`
		Headers         map[string]string `json:"headers"`
		Cookies         []string          `json:"cookies"`
		Body            string            `json:"body"`
		IsBase64Encoded bool              `json:"isBase64Encoded"`
	}
	if err := json.Unmarshal(payload, &response); err != nil {
		return 0, nil, nil, err
	}
	if response.StatusCode < 200 || response.StatusCode > 599 {
		return 0, nil, nil, fmt.Errorf("invalid Lambda response statusCode %d", response.StatusCode)
	}
	for key, value := range response.Headers {
		header.Add(key, value)
	}
	for _, cookie := range response.Cookies {
		header.Add("Set-Cookie", cookie)
	}
	body := []byte(response.Body)
	if response.IsBase64Encoded {
		var err error
		body, err = base64.StdEncoding.DecodeString(response.Body)
		if err != nil {
			return 0, nil, nil, err
		}
	}
	return response.StatusCode, header, body, nil
}
