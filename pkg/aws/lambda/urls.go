package lambda

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/edge"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

const functionURLPath = "/_aws-local/lambda-url/"
const urlAlphabet = "abcdefghijklmnopqrstuvwxyz0123456789"

var functionURLHost = regexp.MustCompile(`^([a-z0-9]{32})\.lambda-url\.([a-z0-9-]+)\.localhost$`)
var functionURLID = regexp.MustCompile(`^[a-z0-9]{32}$`)
var numericQualifier = regexp.MustCompile(`^[0-9]+$`)

func (s *Service) RegisterHTTP(e *edge.Edge) {
	handler := e.ServiceHTTP("lambda", http.HandlerFunc(s.serveFunctionURL))
	e.HandleHost(functionURLHost.MatchString, handler)
	e.HandlePathPrefix(functionURLPath, handler)
	e.HandlePathPrefix(layerDownloadPath, http.HandlerFunc(s.serveLayerDownload))
}

func (s *Service) edgeEndpoint() string {
	if s.opts.Endpoint != nil {
		if endpoint := s.opts.Endpoint(); endpoint != "" {
			return strings.TrimRight(endpoint, "/")
		}
	}
	return fmt.Sprintf("http://localhost:%d", awslocal.DefaultPort)
}

func urlDomain(id, region string) string {
	return id + ".lambda-url." + region + ".localhost"
}

func (s *Service) publicURL(ref functionRef, config doc) doc {
	out := doc{}
	out.merge(config, "_id")
	endpoint, _ := url.Parse(s.edgeEndpoint())
	host := urlDomain(config.str("_id"), ref.region)
	if endpoint != nil && endpoint.Port() != "" {
		host += ":" + endpoint.Port()
	}
	out["FunctionUrl"] = "http://" + host + "/"
	return out
}

// newURLID uses rejection sampling so each character has the same probability.
func (s *Service) newURLID() (string, error) {
	for range 10 {
		var id [32]byte
		var sample [1]byte
		i := 0
		for attempts := 0; i < len(id) && attempts < 256; attempts++ {
			if _, err := io.ReadFull(s.opts.Random, sample[:]); err != nil {
				return "", err
			}
			if int(sample[0]) < 256/len(urlAlphabet)*len(urlAlphabet) {
				id[i] = urlAlphabet[int(sample[0])%len(urlAlphabet)]
				i++
			}
		}
		if i != len(id) {
			return "", fmt.Errorf("could not generate a Lambda function URL ID")
		}
		_, err := s.lookupURL(string(id[:]))
		if isMissing(err) {
			return string(id[:]), nil
		}
		if err != nil {
			return "", err
		}
	}
	return "", fmt.Errorf("could not allocate a unique Lambda function URL ID")
}

func (s *Service) urlOperation(ctx context.Context, db store, ref functionRef, op string, in doc) (doc, error) {
	if numericQualifier.MatchString(ref.qualifier) {
		return nil, invalid("Function URLs can only be created for aliases or the unpublished function.")
	}
	if _, err := ref.configuration(db); err != nil {
		return nil, err
	}
	if op == "ListFunctionUrlConfigs" {
		all, err := db.list("function-url", &ref.name)
		if err != nil {
			return nil, err
		}
		for i, item := range all {
			all[i] = s.publicURL(ref, item)
		}
		return page(in, "FunctionUrlConfigs", all)
	}
	qualifier := ref.qualifier
	if qualifier == "" {
		qualifier = "$LATEST"
	}
	config, err := db.get("function-url", ref.name, qualifier)
	if op == "CreateFunctionUrlConfig" {
		if err == nil {
			return nil, conflict("The function URL config already exists for this function.")
		}
		if !isMissing(err) {
			return nil, err
		}
		now := s.opts.Now().UTC().Format("2006-01-02T15:04:05.000+0000")
		canonical := ref
		if qualifier == "$LATEST" {
			canonical.qualifier = ""
		}
		config = doc{"FunctionArn": canonical.arn(), "CreationTime": now, "LastModifiedTime": now, "InvokeMode": "BUFFERED"}
	} else if err != nil {
		if isMissing(err) {
			return nil, missing("The function URL config does not exist for this function.")
		}
		return nil, err
	}
	switch op {
	case "GetFunctionUrlConfig":
		return s.publicURL(ref, config), nil
	case "DeleteFunctionUrlConfig":
		return nil, db.transactionOnly(ctx, func(tx store) error {
			return removeURL(tx, ref.name, qualifier)
		})
	}
	for _, key := range []string{"AuthType", "Cors", "InvokeMode"} {
		if value, ok := in[key]; ok {
			config[key] = value
		}
	}
	if auth := config.str("AuthType"); auth != "NONE" && auth != "AWS_IAM" {
		return nil, invalid("AuthType must be NONE or AWS_IAM.")
	}
	if mode := config.str("InvokeMode"); mode != "BUFFERED" && mode != "RESPONSE_STREAM" {
		return nil, invalid("InvokeMode must be BUFFERED or RESPONSE_STREAM.")
	}
	if err := validateCORS(config); err != nil {
		return nil, err
	}
	if op == "UpdateFunctionUrlConfig" {
		config["LastModifiedTime"] = s.opts.Now().UTC().Format("2006-01-02T15:04:05.000+0000")
		return s.publicURL(ref, config), db.put("function-url", ref.name, qualifier, config)
	}

	id, err := s.newURLID()
	if err != nil {
		return nil, err
	}
	config["_id"] = id
	return db.transaction(ctx, func(tx store) (doc, error) {
		if err := tx.put("url-target", ref.name, id, doc{"Qualifier": qualifier}); err != nil {
			return nil, err
		}
		out := s.publicURL(ref, config)
		delete(out, "LastModifiedTime")
		return out, tx.put("function-url", ref.name, qualifier, config)
	})
}

// removeURL removes a qualifier's URL, if one exists, in the caller's transaction.
func removeURL(db store, name, qualifier string) error {
	config, err := db.get("function-url", name, qualifier)
	if isMissing(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := db.remove("url-target", name, config.str("_id")); err != nil {
		return err
	}
	return db.remove("function-url", name, qualifier)
}

func (s *Service) lookupURL(id string) (functionRef, error) {
	accounts, err := awslocal.ListAccounts(s.stateDir)
	if err != nil {
		return functionRef{}, err
	}
	for _, account := range accounts {
		ref := functionRef{account: account}
		db, err := s.dbs.For(ref.account)
		if err != nil {
			return ref, err
		}
		err = db.QueryRow(`SELECT region, owner, json_extract(data,'$.Qualifier')
			FROM lambda_resources WHERE kind='url-target' AND id=?`, id).Scan(&ref.region, &ref.name, &ref.qualifier)
		if !errors.Is(err, sql.ErrNoRows) {
			return ref, err
		}
	}
	return functionRef{}, missing("Function URL not found.")
}

func (s *Service) urlTarget(id, region string) (functionRef, doc, doc, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ref, err := s.lookupURL(id)
	if err != nil {
		return ref, nil, nil, err
	}
	if region != "" && region != ref.region {
		return ref, nil, nil, missing("Function URL not found.")
	}
	db, err := s.store(protocol.Caller{Account: ref.account, Region: ref.region})
	if err != nil {
		return ref, nil, nil, err
	}
	config, err := db.get("function-url", ref.name, ref.qualifier)
	if err != nil {
		return ref, nil, nil, err
	}
	function, err := ref.configuration(db)
	return ref, config, function, err
}

func (s *Service) serveFunctionURL(w http.ResponseWriter, r *http.Request) {
	if !s.begin() {
		writeURLMessage(w, 502, "Internal Server Error")
		return
	}
	defer s.active.Done()

	var id, region string
	rawPath := r.URL.EscapedPath()
	host := strings.ToLower(r.Host)
	host, _, _ = strings.Cut(host, ":")
	if match := functionURLHost.FindStringSubmatch(host); match != nil {
		id, region = match[1], match[2]
	} else {
		var rest string
		id, rest, _ = strings.Cut(strings.TrimPrefix(rawPath, functionURLPath), "/")
		rawPath = "/" + rest
	}
	if !functionURLID.MatchString(id) {
		writeURLMessage(w, 403, "Forbidden")
		return
	}
	ref, config, function, err := s.urlTarget(id, region)
	if err != nil {
		if isMissing(err) {
			writeURLMessage(w, 403, "Forbidden")
		} else {
			writeURLMessage(w, 502, "Internal Server Error")
		}
		return
	}

	cors := config.obj("Cors")
	preflight := r.Method == http.MethodOptions && r.Header.Get("Origin") != "" &&
		r.Header.Get("Access-Control-Request-Method") != ""
	applyCORS(w.Header(), r.Header.Get("Origin"), cors, preflight)
	if preflight && cors != nil {
		w.WriteHeader(http.StatusOK)
		return
	}
	if config.str("AuthType") == "AWS_IAM" && !hasSigV4Authorization(r) {
		writeURLMessage(w, 403, "Forbidden")
		return
	}
	input := map[string]any{"FunctionName": ref.arn()}
	authCtx := context.WithValue(r.Context(), functionURLContextKey{}, config.str("AuthType"))
	for _, operation := range []string{"InvokeFunctionUrl", "Invoke"} {
		if err := protocol.Authorize(authCtx, operation, input); err != nil {
			writeURLMessage(w, protocol.AsError(err).Status, "Forbidden")
			return
		}
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 6<<20))
	if err != nil {
		writeURLMessage(w, 413, "Request Entity Too Large")
		return
	}

	event := BuildHTTPEvent(r, body, HTTPEventContext{
		RawPath: rawPath, RouteKey: "$default", Stage: "$default", AccountID: ref.account,
		DomainName: urlDomain(id, ref.region), DomainPrefix: id, APIID: id,
		RequestID: protocol.RequestID(), Time: s.opts.Now(),
	})
	if config.str("InvokeMode") == "RESPONSE_STREAM" {
		sink := &urlSink{w: w}
		out, err := s.execute(r.Context(), ref, function, event, false, newLiveOutput(sink, true))
		if err != nil || out.str("FunctionError") != "" {
			// A function that fails after it has started its response can only
			// end the response there.
			if !sink.started {
				writeURLMessage(w, 502, "Internal Server Error")
			}
			return
		}
		sink.finish()
		return
	}
	out, err := s.run(r.Context(), ref, function, event, false)
	if err != nil || out.str("FunctionError") != "" {
		writeURLMessage(w, 502, "Internal Server Error")
		return
	}
	payload, _ := out["Payload"].(json.RawMessage)
	status, headers, body, err := MapHTTPResponse(payload)
	if err != nil {
		writeURLMessage(w, 502, "Internal Server Error")
		return
	}
	for key, values := range headers {
		for _, value := range values {
			w.Header().Add(key, value)
		}
	}
	w.WriteHeader(status)
	w.Write(body)
}

func hasSigV4Authorization(r *http.Request) bool {
	auth := r.Header.Get("Authorization")
	if !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 ") || !strings.Contains(auth, "Credential=") {
		return false
	}
	// Parse only the header. A presigned query alone does not authorize a URL.
	headerOnly := &http.Request{Header: r.Header, URL: &url.URL{}}
	scope, ok := protocol.SigningScope(headerOnly)
	return ok && scope.AccessKey != "" && scope.Region != "" && scope.Service != ""
}

func writeURLMessage(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(doc{"Message": message})
}

func validateCORS(config doc) error {
	if config["Cors"] == nil {
		delete(config, "Cors")
		return nil
	}
	cors := config.obj("Cors")
	if cors == nil {
		return invalid("Cors must be an object.")
	}
	if len(cors) == 0 {
		delete(config, "Cors")
		return nil
	}
	if value, ok := cors["MaxAge"]; ok {
		n := cors.integer("MaxAge")
		if !integerValue(value, n) || n < 0 || n > 86400 {
			return invalid("Cors MaxAge must be an integer between 0 and 86400 seconds.")
		}
	}
	if value, ok := cors["AllowCredentials"]; ok {
		if _, ok := value.(bool); !ok {
			return invalid("Cors AllowCredentials must be a boolean.")
		}
	}
	for name, limit := range map[string]int{"AllowHeaders": 100, "AllowMethods": 6, "AllowOrigins": 100, "ExposeHeaders": 100} {
		if value, ok := cors[name]; ok {
			list, valid := stringList(value)
			if !valid || len(list) > limit {
				return invalid("Cors %s must be a list of up to %d strings.", name, limit)
			}
		}
	}
	return nil
}

func integerValue(value any, n int) bool {
	switch value := value.(type) {
	case float64:
		return value == float64(n)
	case int:
		return value == n
	}
	return false
}

func applyCORS(header http.Header, origin string, cors doc, preflight bool) {
	if cors == nil {
		return
	}
	origins := stringsOf(cors["AllowOrigins"])
	if len(origins) > 0 {
		header.Add("Vary", "Origin")
	}
	for _, allowed := range origins {
		if allowed == "*" || allowed == origin && origin != "" {
			header.Set("Access-Control-Allow-Origin", allowed)
			break
		}
	}
	if cors["AllowCredentials"] == true {
		header.Set("Access-Control-Allow-Credentials", "true")
	}
	if preflight {
		setCORSList(header, "Access-Control-Allow-Methods", cors["AllowMethods"])
		setCORSList(header, "Access-Control-Allow-Headers", cors["AllowHeaders"])
		if cors["MaxAge"] != nil {
			header.Set("Access-Control-Max-Age", strconv.Itoa(cors.integer("MaxAge")))
		}
		return
	}
	setCORSList(header, "Access-Control-Expose-Headers", cors["ExposeHeaders"])
}

func setCORSList(header http.Header, name string, value any) {
	if list := stringsOf(value); len(list) != 0 {
		header.Set(name, strings.Join(list, ","))
	}
}
