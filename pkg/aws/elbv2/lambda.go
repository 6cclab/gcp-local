package elbv2

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
)

const lambdaLimit = 1024 * 1024

func (s *Service) authorizeLambda(ctx context.Context, source, arn string) error {
	if s.opts.Targets == nil {
		return nil
	}
	return s.opts.Targets.Authorize(ctx, arn, awslocal.Message{Source: source})
}

type lambdaResponse struct {
	StatusCode        int                 `json:"statusCode"`
	Headers           map[string]string   `json:"headers"`
	MultiValueHeaders map[string][]string `json:"multiValueHeaders"`
	Body              string              `json:"body"`
	IsBase64Encoded   bool                `json:"isBase64Encoded"`
}

func lastValues(values map[string][]string) map[string]string {
	out := make(map[string]string, len(values))
	for key, v := range values {
		if len(v) > 0 {
			out[key] = v[len(v)-1]
		}
	}
	return out
}

func (s *Service) invokeLambda(r *http.Request, g *resource, arn string) (*lambdaResponse, error) {
	if err := s.authorizeLambda(r.Context(), g.ARN, arn); err != nil {
		return nil, err
	}
	if s.opts.Lambda == nil {
		return nil, errors.New("Lambda is disabled")
	}
	var body []byte
	if r.Body != nil {
		var err error
		body, err = io.ReadAll(io.LimitReader(r.Body, lambdaLimit+1))
		if err != nil {
			return nil, err
		}
	}
	if len(body) > lambdaLimit {
		return nil, errBodyTooLarge
	}
	content, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	text := content == "" || strings.HasPrefix(content, "text/") || content == "application/json" || content == "application/javascript" || content == "application/xml" || content == "application/x-www-form-urlencoded"
	encoded := r.Header.Get("Content-Encoding") != "" || !text || !utf8.Valid(body)
	payload := string(body)
	if encoded {
		payload = base64.StdEncoding.EncodeToString(body)
	}
	headers := make(map[string][]string, len(r.Header)+4)
	for name, v := range r.Header {
		headers[strings.ToLower(name)] = v
	}
	headers["host"] = []string{r.Host}
	proto := "http"
	if r.TLS != nil {
		proto = "https"
	}
	headers["x-forwarded-proto"] = []string{proto}
	remote, _, _ := net.SplitHostPort(r.RemoteAddr)
	if remote != "" {
		chain := strings.Join(headers["x-forwarded-for"], ", ")
		if chain != "" {
			chain += ", "
		}
		headers["x-forwarded-for"] = []string{chain + remote}
	}
	headers["x-forwarded-port"] = []string{requestPort(r)}
	event := fields{
		"requestContext": fields{"elb": fields{"targetGroupArn": g.ARN}},
		"httpMethod":     r.Method, "path": r.URL.EscapedPath(),
		"isBase64Encoded": encoded, "body": payload,
	}
	query := make(map[string][]string)
	for pair := range strings.SplitSeq(r.URL.RawQuery, "&") {
		if pair == "" {
			continue
		}
		key, value, _ := strings.Cut(pair, "=")
		query[key] = append(query[key], value)
	}
	if g.Attributes["lambda.multi_value_headers.enabled"] == "true" {
		event["multiValueHeaders"] = headers
		event["multiValueQueryStringParameters"] = query
	} else {
		event["headers"] = lastValues(headers)
		event["queryStringParameters"] = lastValues(query)
	}
	data, err := json.Marshal(event)
	if err != nil {
		return nil, err
	}
	result, functionError, err := s.opts.Lambda.Invoke(r.Context(), arn, data)
	if err != nil {
		return nil, err
	}
	if functionError != "" || len(result) > lambdaLimit {
		return nil, errors.New("invalid Lambda response")
	}
	var response lambdaResponse
	if err := json.Unmarshal(result, &response); err != nil {
		return nil, err
	}
	if response.StatusCode < 200 || response.StatusCode > 599 {
		return nil, errors.New("invalid Lambda status code")
	}
	return &response, nil
}

var errBodyTooLarge = errors.New("request body exceeds Lambda limit")

func (s *Service) serveLambda(w http.ResponseWriter, r *http.Request, g *resource, arn string) error {
	out, err := s.invokeLambda(r, g, arn)
	if errors.Is(err, errBodyTooLarge) {
		http.Error(w, "Request Entity Too Large", 413)
		return nil
	}
	if err != nil {
		return err
	}
	body := []byte(out.Body)
	if out.IsBase64Encoded {
		body, err = base64.StdEncoding.DecodeString(out.Body)
		if err != nil {
			return err
		}
	}
	headers := out.MultiValueHeaders
	if g.Attributes["lambda.multi_value_headers.enabled"] != "true" {
		headers = map[string][]string{}
		for key, v := range out.Headers {
			headers[key] = []string{v}
		}
	}
	for key, values := range headers {
		switch strings.ToLower(key) {
		case "connection", "keep-alive", "proxy-authenticate", "proxy-authorization", "te", "trailer", "transfer-encoding", "upgrade", "content-length":
			continue
		}
		for _, v := range values {
			w.Header().Add(key, v)
		}
	}
	w.WriteHeader(out.StatusCode)
	_, err = w.Write(body)
	return err
}
