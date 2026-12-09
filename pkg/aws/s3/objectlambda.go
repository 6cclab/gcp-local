package s3

import (
	"context"
	"database/sql"
	"encoding/json"
	"encoding/xml"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/google/uuid"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/iam/policy"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

// S3 Object Lambda access points. A GET through one calls the Lambda function
// its configuration names, with AWS's event: getObjectContext carries a
// presigned URL (inputS3Url) for the supporting access point, and a route and
// token the function sends its answer to with WriteGetObjectResponse. aws-local
// holds the GET until the function returns, then sends the caller what the
// function wrote. HEAD and list requests use the function's own response, as
// in AWS. The presigned URL acts as the supporting access point's account root.

const olapRoute = "io-local-001"

type olapConfiguration struct {
	Supporting      string   `xml:"SupportingAccessPoint"`
	Features        []string `xml:"AllowedFeatures>AllowedFeature"`
	CloudWatch      bool     `xml:"CloudWatchMetricsEnabled"`
	Transformations []struct {
		Actions  []string `xml:"Actions>Action"`
		Function string   `xml:"ContentTransformation>AwsLambda>FunctionArn"`
		Payload  string   `xml:"ContentTransformation>AwsLambda>FunctionPayload"`
	} `xml:"TransformationConfigurations>TransformationConfiguration"`
}

// transformation is the function and payload configured for an action.
func (c olapConfiguration) transformation(action string) (function, payload string, ok bool) {
	for _, t := range c.Transformations {
		for _, a := range t.Actions {
			if a == action {
				return t.Function, t.Payload, true
			}
		}
	}
	return "", "", false
}

func (c olapConfiguration) validate() error {
	if c.Supporting == "" {
		return malformedXML()
	}
	if len(c.Transformations) == 0 {
		return invalidArgument("An Object Lambda access point needs a transformation configuration.")
	}
	for _, t := range c.Transformations {
		if len(t.Actions) == 0 || t.Function == "" {
			return invalidArgument("Each transformation needs its actions and a Lambda function ARN.")
		}
		for _, a := range t.Actions {
			switch a {
			case "GetObject", "HeadObject", "ListObjects", "ListObjectsV2":
			default:
				return invalidArgument("%s isn't an action Object Lambda can transform.", a)
			}
		}
		if _, err := awslocal.ParseARN(t.Function); err != nil {
			return invalidArgument("%q isn't a Lambda function ARN.", t.Function)
		}
	}
	return nil
}

type olapRecord struct {
	Name, Account, Region, Alias, Configuration, Policy string
	Created                                             time.Time
	Block                                               publicAccessBlock
}

func (o olapRecord) arn() string {
	return awslocal.MakeARN("s3-object-lambda", o.Region, o.Account, "accesspoint/"+o.Name)
}

func (o olapRecord) config() (olapConfiguration, error) {
	var cfg olapConfiguration
	err := xml.Unmarshal([]byte("<Configuration>"+o.Configuration+"</Configuration>"), &cfg)
	return cfg, err
}

const olapColumns = `name, account, region, created, alias, configuration, policy, block_public_acls, ignore_public_acls, block_public_policy, restrict_public_buckets`

func scanOLAP(scan func(...any) error) (olapRecord, error) {
	var o olapRecord
	var created int64
	err := scan(&o.Name, &o.Account, &o.Region, &created, &o.Alias, &o.Configuration, &o.Policy,
		&o.Block.BlockPublicAcls, &o.Block.IgnorePublicAcls, &o.Block.BlockPublicPolicy, &o.Block.RestrictPublicBuckets)
	if errors.Is(err, sql.ErrNoRows) {
		return o, s3Errorf(404, "NoSuchAccessPoint", "The specified access point does not exist")
	}
	o.Created = time.UnixMilli(created).UTC()
	return o, err
}

func newOLAPAlias(name string) string {
	return name + "-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:10] + "--ol-s3"
}

type rawConfiguration struct {
	Inner string `xml:",innerxml"`
}

func (s *Service) controlObjectLambda(w http.ResponseWriter, r *http.Request, rest, account string) error {
	ctx := r.Context()
	region := protocol.CallerFrom(ctx).Region
	path := strings.TrimPrefix(strings.TrimPrefix(rest, "accesspointforobjectlambda"), "/")
	name, sub, _ := strings.Cut(path, "/")
	if name == "" {
		if r.Method != http.MethodGet {
			return s3Errorf(405, "MethodNotAllowed", "The specified method is not allowed against this resource.")
		}
		if err := protocol.Authorize(ctx, "ListAccessPointsForObjectLambda", map[string]any{"Account": account}); err != nil {
			return err
		}
		return s.listOLAPs(w, r, account, region)
	}
	if !accessPointName.MatchString(name) || strings.HasSuffix(name, "-s3alias") {
		return invalidArgument("The access point name is not valid.")
	}
	op := map[string]string{
		"PUT ": "CreateAccessPointForObjectLambda", "GET ": "GetAccessPointForObjectLambda", "DELETE ": "DeleteAccessPointForObjectLambda",
		"GET configuration": "GetAccessPointConfigurationForObjectLambda", "PUT configuration": "PutAccessPointConfigurationForObjectLambda",
		"GET policy": "GetAccessPointPolicyForObjectLambda", "PUT policy": "PutAccessPointPolicyForObjectLambda",
		"DELETE policy": "DeleteAccessPointPolicyForObjectLambda", "GET policyStatus": "GetAccessPointPolicyStatusForObjectLambda",
	}[r.Method+" "+sub]
	if op == "" {
		return s3Errorf(405, "MethodNotAllowed", "The specified method is not allowed against this resource.")
	}
	arn := awslocal.MakeARN("s3-object-lambda", region, account, "accesspoint/"+name)
	if err := protocol.Authorize(ctx, op, map[string]any{"ResourceArn": arn, "Account": account}); err != nil {
		return err
	}
	switch op {
	case "CreateAccessPointForObjectLambda":
		return s.createOLAP(w, r, account, region, name)
	case "PutAccessPointConfigurationForObjectLambda":
		var in struct{ Configuration rawConfiguration }
		if err := readXML(bodyReader(r), &in); err != nil {
			return err
		}
		o, err := s.olap(ctx, account, region, name)
		if err != nil {
			return err
		}
		if err := s.checkOLAPConfiguration(ctx, in.Configuration.Inner, account, region); err != nil {
			return err
		}
		o.Configuration = in.Configuration.Inner
		if err := s.saveOLAP(ctx, o); err != nil {
			return err
		}
		w.WriteHeader(200)
		return nil
	}
	o, err := s.olap(ctx, account, region, name)
	if err != nil {
		return err
	}
	switch op {
	case "GetAccessPointForObjectLambda":
		writeXML(w, 200, struct {
			XMLName      xml.Name `xml:"http://awss3control.amazonaws.com/doc/2018-08-20/ GetAccessPointForObjectLambdaResult"`
			Name         string
			Block        publicAccessBlock `xml:"PublicAccessBlockConfiguration"`
			CreationDate string
			Alias        olapAlias
		}{Name: o.Name, Block: o.Block, CreationDate: iso(o.Created), Alias: olapAlias{o.Alias, "READY"}})
	case "DeleteAccessPointForObjectLambda":
		if _, err := s.st.db.ExecContext(ctx, `DELETE FROM s3_object_lambdas WHERE name = ? AND account = ? AND region = ?`, name, account, region); err != nil {
			return err
		}
		w.WriteHeader(204)
	case "GetAccessPointConfigurationForObjectLambda":
		writeRawXML(w, `<GetAccessPointConfigurationForObjectLambdaResult xmlns="`+controlNS+`"><Configuration>`+o.Configuration+`</Configuration></GetAccessPointConfigurationForObjectLambdaResult>`)
	case "PutAccessPointPolicyForObjectLambda":
		var in struct{ Policy string }
		if err := readXML(bodyReader(r), &in); err != nil {
			return err
		}
		doc, err := policy.Parse(in.Policy)
		if err != nil {
			return s3Errorf(400, "MalformedPolicy", "Policies must be valid JSON and contain a Statement.")
		}
		if o.Block.BlockPublicPolicy && isPublicPolicy(doc) {
			return s3Errorf(403, "AccessDenied", "Access Denied")
		}
		o.Policy = in.Policy
		if err := s.saveOLAP(ctx, o); err != nil {
			return err
		}
		w.WriteHeader(200)
	case "DeleteAccessPointPolicyForObjectLambda":
		o.Policy = ""
		if err := s.saveOLAP(ctx, o); err != nil {
			return err
		}
		w.WriteHeader(204)
	case "GetAccessPointPolicyForObjectLambda", "GetAccessPointPolicyStatusForObjectLambda":
		if o.Policy == "" {
			return s3Errorf(404, "NoSuchAccessPointPolicy", "The access point policy does not exist")
		}
		if op == "GetAccessPointPolicyForObjectLambda" {
			writeXML(w, 200, struct {
				XMLName xml.Name `xml:"http://awss3control.amazonaws.com/doc/2018-08-20/ GetAccessPointPolicyForObjectLambdaResult"`
				Policy  string
			}{Policy: o.Policy})
		} else {
			doc, _ := policy.Parse(o.Policy)
			writeXML(w, 200, struct {
				XMLName  xml.Name `xml:"http://awss3control.amazonaws.com/doc/2018-08-20/ GetAccessPointPolicyStatusForObjectLambdaResult"`
				IsPublic bool     `xml:"PolicyStatus>IsPublic"`
			}{IsPublic: isPublicPolicy(doc)})
		}
	}
	return nil
}

type olapAlias struct {
	Value  string
	Status string
}

func writeRawXML(w http.ResponseWriter, body string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(200)
	w.Write([]byte(xml.Header + body))
}

func (s *Service) olap(ctx context.Context, account, region, name string) (olapRecord, error) {
	return scanOLAP(s.st.db.QueryRowContext(ctx, `SELECT `+olapColumns+` FROM s3_object_lambdas WHERE name = ? AND account = ? AND region = ?`, name, account, region).Scan)
}

func (s *Service) saveOLAP(ctx context.Context, o olapRecord) error {
	_, err := s.st.db.ExecContext(ctx, `INSERT OR REPLACE INTO s3_object_lambdas (`+olapColumns+`) VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
		o.Name, o.Account, o.Region, o.Created.UnixMilli(), o.Alias, o.Configuration, o.Policy,
		o.Block.BlockPublicAcls, o.Block.IgnorePublicAcls, o.Block.BlockPublicPolicy, o.Block.RestrictPublicBuckets)
	return err
}

func (s *Service) checkOLAPConfiguration(ctx context.Context, inner, account, region string) error {
	cfg, err := olapRecord{Configuration: inner}.config()
	if err != nil {
		return malformedXML()
	}
	if err := cfg.validate(); err != nil {
		return err
	}
	ap, err := s.resolveAccessPoint(ctx, cfg.Supporting, region)
	if err != nil {
		return err
	}
	if ap == nil {
		return invalidArgument("The supporting access point %q isn't an access point ARN.", cfg.Supporting)
	}
	if ap.Account != account {
		return s3Errorf(403, "AccessDenied", "Access Denied")
	}
	return nil
}

func (s *Service) createOLAP(w http.ResponseWriter, r *http.Request, account, region, name string) error {
	ctx := r.Context()
	var in struct{ Configuration rawConfiguration }
	if err := readXML(bodyReader(r), &in); err != nil {
		return err
	}
	if err := s.checkOLAPConfiguration(ctx, in.Configuration.Inner, account, region); err != nil {
		return err
	}
	if _, err := s.olap(ctx, account, region, name); err == nil {
		return s3Errorf(409, "AccessPointAlreadyOwnedByYou", "Your previous request to create the named access point succeeded and you already own it.")
	}
	o := olapRecord{Name: name, Account: account, Region: region, Alias: newOLAPAlias(name), Configuration: in.Configuration.Inner,
		Created: s.now().UTC(), Block: publicAccessBlock{true, true, true, true}}
	if err := s.saveOLAP(ctx, o); err != nil {
		return err
	}
	writeXML(w, 200, struct {
		XMLName xml.Name `xml:"http://awss3control.amazonaws.com/doc/2018-08-20/ CreateAccessPointForObjectLambdaResult"`
		Arn     string   `xml:"ObjectLambdaAccessPointArn"`
		Alias   olapAlias
	}{Arn: o.arn(), Alias: olapAlias{o.Alias, "READY"}})
	return nil
}

func (s *Service) listOLAPs(w http.ResponseWriter, r *http.Request, account, region string) error {
	q := r.URL.Query()
	limit := 1000
	if raw := q.Get("maxResults"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 1000 {
			return invalidArgument("maxResults must be between 1 and 1000.")
		}
		limit = n
	}
	rows, err := queryRows(r.Context(), s.st.db, `SELECT `+olapColumns+` FROM s3_object_lambdas WHERE account = ? AND region = ? AND name > ? ORDER BY name LIMIT ?`,
		func(rows *sql.Rows) (olapRecord, error) { return scanOLAP(rows.Scan) }, account, region, q.Get("nextToken"), limit+1)
	if err != nil {
		return err
	}
	type entry struct {
		Name  string
		Arn   string `xml:"ObjectLambdaAccessPointArn"`
		Alias olapAlias
	}
	out := struct {
		XMLName xml.Name `xml:"http://awss3control.amazonaws.com/doc/2018-08-20/ ListAccessPointsForObjectLambdaResult"`
		Points  []entry  `xml:"ObjectLambdaAccessPointList>ObjectLambdaAccessPoint"`
		Next    string   `xml:"NextToken,omitempty"`
	}{}
	if len(rows) > limit {
		rows = rows[:limit]
		out.Next = rows[limit-1].Name
	}
	for _, o := range rows {
		out.Points = append(out.Points, entry{o.Name, o.arn(), olapAlias{o.Alias, "READY"}})
	}
	writeXML(w, 200, out)
	return nil
}

// objectLambdaReference parses an Object Lambda access point named by the
// host (NAME-ACCOUNT.s3-object-lambda.REGION.amazonaws.com or
// NAME-ACCOUNT.s3-object-lambda.localhost) or an ARN in the path.
func objectLambdaHost(host string) string {
	label, rest, ok := strings.Cut(host, ".s3-object-lambda.")
	if !ok || len(label) <= 13 || label[len(label)-13] != '-' || !awslocal.ValidAccount(label[len(label)-12:]) {
		return ""
	}
	region, _, _ := strings.Cut(rest, ".")
	if !awslocal.ValidRegion(region) {
		region = ""
	}
	return awslocal.MakeARN("s3-object-lambda", region, label[len(label)-12:], "accesspoint/"+label[:len(label)-13])
}

func objectLambdaPath(path string) (arn, key string, ok bool) {
	first, rest, _ := strings.Cut(path, "/")
	head, err := url.PathUnescape(first)
	if err != nil || !strings.HasPrefix(head, "arn:") {
		return "", "", false
	}
	if strings.HasSuffix(head, ":accesspoint") {
		name, key, _ := strings.Cut(rest, "/")
		head, rest = head+"/"+name, key
	}
	ref, err := awslocal.ParseARN(head)
	if err != nil || ref.Service != "s3-object-lambda" || !strings.HasPrefix(ref.Resource, "accesspoint/") {
		return "", "", false
	}
	key, err = url.PathUnescape(rest)
	if err != nil {
		key = rest
	}
	return head, key, true
}

// localObjectLambda finds an Object Lambda access point named by a custom
// endpoint's host, NAME-ACCOUNT.ENDPOINT, which looks like an access point's
// alias host. A real access point of that name wins.
func (s *Service) localObjectLambda(rq *req) string {
	alias := localAccessPointAlias(rq.r.Host)
	label, ok := strings.CutSuffix(alias, "-s3alias")
	if !ok {
		return ""
	}
	name, account := label[:len(label)-13], label[len(label)-12:]
	if ap, err := s.resolveAccessPoint(rq.ctx, alias, rq.caller.Region); err == nil && ap != nil {
		return ""
	}
	var region string
	err := s.st.db.QueryRowContext(rq.ctx, `SELECT region FROM s3_object_lambdas WHERE name = ? AND account = ? ORDER BY region = ? DESC LIMIT 1`,
		name, account, rq.caller.Region).Scan(&region)
	if err != nil {
		return ""
	}
	key, err := url.PathUnescape(strings.TrimPrefix(rq.r.URL.EscapedPath(), "/"))
	if err != nil {
		key = strings.TrimPrefix(rq.r.URL.Path, "/")
	}
	rq.key = key
	return awslocal.MakeARN("s3-object-lambda", region, account, "accesspoint/"+name)
}

// pendingResponse is what a function wrote with WriteGetObjectResponse.
type pendingResponse struct {
	mu      sync.Mutex
	written bool
	status  int
	header  http.Header
	body    []byte
	code    string
	message string
}

type pendingGets struct {
	mu sync.Mutex
	m  map[string]*pendingResponse
}

func (p *pendingGets) add(token string) *pendingResponse {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.m == nil {
		p.m = map[string]*pendingResponse{}
	}
	r := &pendingResponse{}
	p.m[token] = r
	return r
}

func (p *pendingGets) get(token string) *pendingResponse {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.m[token]
}

func (p *pendingGets) remove(token string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.m, token)
}

// forwardedHeaders maps the x-amz-fwd-header-* names of WriteGetObjectResponse,
// and its x-amz-meta-* headers, to the headers the caller of the Object Lambda
// access point sees.
func forwardedHeaders(in http.Header) http.Header {
	out := http.Header{}
	const prefix = "X-Amz-Fwd-Header-"
	for name, values := range in {
		canonical := http.CanonicalHeaderKey(name)
		if rest, ok := strings.CutPrefix(canonical, prefix); ok && rest != "" {
			out[http.CanonicalHeaderKey(rest)] = values
		} else if strings.HasPrefix(canonical, "X-Amz-Meta-") {
			out[canonical] = values // user metadata travels under its own name
		}
	}
	return out
}

// writeGetObjectResponse is the function's answer to a transformed GET.
func (s *Service) writeGetObjectResponse(w http.ResponseWriter, r *http.Request) {
	pending := s.pending.get(r.Header.Get("X-Amz-Request-Token"))
	if pending == nil || r.Header.Get("X-Amz-Request-Route") != olapRoute {
		writeError(w, r, s3Errorf(400, "InvalidRequest", "The request token or route doesn't match a request waiting for a response."))
		return
	}
	body, err := io.ReadAll(bodyReader(r))
	if err != nil {
		writeError(w, r, err)
		return
	}
	status := http.StatusOK
	if raw := r.Header.Get("X-Amz-Fwd-Status"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n >= 200 && n < 600 {
			status = n
		}
	}
	pending.mu.Lock()
	pending.written, pending.status, pending.body = true, status, body
	pending.header = forwardedHeaders(r.Header)
	pending.code, pending.message = r.Header.Get("X-Amz-Fwd-Error-Code"), r.Header.Get("X-Amz-Fwd-Error-Message")
	pending.mu.Unlock()
	w.Header().Set("x-amz-request-id", protocol.RequestID())
	w.WriteHeader(200)
}

// presignedInput is a presigned GET URL for the supporting access point.
func (s *Service) presignedInput(rq *req, ap *accessPoint, key string, query url.Values) (string, error) {
	host := ""
	if addr, ok := rq.r.Context().Value(http.LocalAddrContextKey).(net.Addr); ok {
		host = addr.String()
	}
	if host == "" {
		host = rq.r.Host
	}
	if s.dockerHost {
		if h, p, err := net.SplitHostPort(host); err == nil {
			if ip := net.ParseIP(h); ip != nil && (ip.IsLoopback() || ip.IsUnspecified()) || h == "localhost" {
				host = net.JoinHostPort("host.docker.internal", p)
			}
		}
	}
	scheme := "http"
	if rq.r.TLS != nil {
		scheme = "https"
	}
	u := url.URL{Scheme: scheme, Host: host, Path: "/" + ap.alias()}
	if key != "" {
		u.Path += "/" + key
	}
	q := url.Values{}
	for k, v := range query {
		if !strings.HasPrefix(k, "X-Amz-") {
			q[k] = v
		}
	}
	q.Set("X-Amz-Expires", "3600")
	u.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(rq.ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return "", err
	}
	signer := v4.NewSigner(func(o *v4.SignerOptions) { o.DisableURIPathEscaping = true })
	signed, _, err := signer.PresignHTTP(rq.ctx, aws.Credentials{AccessKeyID: ap.Account, SecretAccessKey: "test"}, req,
		"UNSIGNED-PAYLOAD", "s3", ap.Region, s.now())
	return signed, err
}

type olapIdentity struct {
	Type        string `json:"type"`
	PrincipalID string `json:"principalId"`
	Arn         string `json:"arn"`
	AccountID   string `json:"accountId"`
	AccessKeyID string `json:"accessKeyId"`
}

func identityOf(c protocol.Caller) olapIdentity {
	kind := "IAMUser"
	switch {
	case strings.HasSuffix(c.Arn, ":root"):
		kind = "Root"
	case strings.Contains(c.Arn, ":assumed-role/"):
		kind = "AssumedRole"
	}
	return olapIdentity{kind, c.UserID, c.Arn, c.Account, c.AccessKey}
}

// serveObjectLambda answers a request to an Object Lambda access point.
func (s *Service) serveObjectLambda(w http.ResponseWriter, rq *req, arn string) error {
	ref, err := awslocal.ParseARN(arn)
	if err != nil {
		return err
	}
	name := strings.TrimPrefix(ref.Resource, "accesspoint/")
	region := ref.Region
	if region == "" {
		region = rq.caller.Region
	}
	o, err := s.olap(rq.ctx, ref.Account, region, name)
	if err != nil {
		return err
	}
	action := ""
	switch {
	case rq.key != "" && rq.r.Method == http.MethodGet:
		action = "GetObject"
	case rq.key != "" && rq.r.Method == http.MethodHead:
		action = "HeadObject"
	case rq.key == "" && rq.r.Method == http.MethodGet && rq.q.Get("list-type") == "2":
		action = "ListObjectsV2"
	case rq.key == "" && rq.r.Method == http.MethodGet:
		action = "ListObjects"
	default:
		return s3Errorf(400, "InvalidRequest", "This operation is not supported on an Object Lambda access point.")
	}
	op := map[string]string{"GetObject": "ObjectLambdaGetObject", "HeadObject": "ObjectLambdaGetObject",
		"ListObjects": "ObjectLambdaListBucket", "ListObjectsV2": "ObjectLambdaListBucket"}[action]
	if err := protocol.Authorize(rq.ctx, op, map[string]any{"ResourceArn": o.arn(), "Account": o.Account}); err != nil {
		return err
	}
	cfg, err := o.config()
	if err != nil {
		return err
	}
	function, payload, ok := cfg.transformation(action)
	if !ok {
		return s3Errorf(400, "InvalidRequest", "This Object Lambda access point has no transformation for %s.", action)
	}
	ap, err := s.resolveAccessPoint(rq.ctx, cfg.Supporting, region)
	if err != nil {
		return err
	}
	if ap == nil {
		return s3Errorf(404, "NoSuchAccessPoint", "The supporting access point does not exist")
	}
	query := url.Values{}
	for k, v := range rq.q {
		query[k] = v
	}
	input, err := s.presignedInput(rq, ap, rq.key, query)
	if err != nil {
		return err
	}
	requestID := protocol.RequestID()
	token := uuid.NewString()
	event := map[string]any{
		"xAmzRequestId": requestID,
		"configuration": map[string]any{"accessPointArn": o.arn(), "supportingAccessPointArn": cfg.Supporting, "payload": payload},
		"userRequest": map[string]any{"url": (&url.URL{Scheme: "https", Host: rq.r.Host, Path: rq.r.URL.Path, RawQuery: rq.r.URL.RawQuery}).String(),
			"headers": map[string]string{"Host": rq.r.Host}},
		"userIdentity":    identityOf(rq.caller),
		"protocolVersion": "1.00",
	}
	switch action {
	case "GetObject":
		event["getObjectContext"] = map[string]string{"inputS3Url": input, "outputRoute": olapRoute, "outputToken": token}
	case "HeadObject":
		event["headObjectContext"] = map[string]string{"inputS3Url": input}
	case "ListObjects":
		event["listObjectsContext"] = map[string]string{"inputS3Url": input}
	default:
		event["listObjectsV2Context"] = map[string]string{"inputS3Url": input}
	}
	body, err := json.Marshal(event)
	if err != nil {
		return err
	}
	if s.targets == nil {
		return s3Errorf(502, "InvalidRequest", "aws-local has no Lambda service to call.")
	}
	var pending *pendingResponse
	if action == "GetObject" {
		pending = s.pending.add(token)
		defer s.pending.remove(token)
	}
	out, err := s.targets.Invoke(rq.ctx, function, body)
	if err != nil {
		return s3Errorf(502, "InvalidRequest", "The Lambda function %s failed: %v", function, err)
	}
	w.Header().Set("x-amz-request-id", requestID)
	if action != "GetObject" {
		return writeOLAPResponse(w, action, out)
	}
	pending.mu.Lock()
	defer pending.mu.Unlock()
	if !pending.written {
		return s3Errorf(502, "InvalidRequest", "The Lambda function %s returned without calling WriteGetObjectResponse.", function)
	}
	if pending.code != "" {
		return s3Errorf(pending.status, pending.code, "%s", pending.message)
	}
	for k, v := range pending.header {
		w.Header()[k] = v
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(pending.body)))
	w.WriteHeader(pending.status)
	w.Write(pending.body)
	return nil
}

// writeOLAPResponse sends the response a HEAD or list function returned: a
// JSON document with statusCode and headers, or listResultXml, or an error.
func writeOLAPResponse(w http.ResponseWriter, action string, out []byte) error {
	var res struct {
		StatusCode    int               `json:"statusCode"`
		Headers       map[string]string `json:"headers"`
		ListResultXML string            `json:"listResultXml"`
		ErrorCode     string            `json:"errorCode"`
		ErrorMessage  string            `json:"errorMessage"`
	}
	if err := json.Unmarshal(out, &res); err != nil {
		return s3Errorf(502, "InvalidRequest", "The Lambda function's response isn't the JSON document S3 expects.")
	}
	if res.StatusCode == 0 {
		res.StatusCode = 200
	}
	if res.ErrorCode != "" {
		return s3Errorf(res.StatusCode, res.ErrorCode, "%s", res.ErrorMessage)
	}
	for k, v := range res.Headers {
		w.Header().Set(k, v)
	}
	if action == "HeadObject" {
		w.WriteHeader(res.StatusCode)
		return nil
	}
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(res.StatusCode)
	w.Write([]byte(res.ListResultXML))
	return nil
}
