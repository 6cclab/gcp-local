package s3

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"encoding/xml"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/iam/policy"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

// Multi-Region Access Points. The control plane keeps the access point, its
// buckets and traffic dials. A request to the access point's alias host
// (ALIAS.mrap.accesspoint.s3-global.localhost, or ALIAS.accesspoint.s3-global
// for AWS's own spelling) or ARN goes to the first bucket whose Region has a
// traffic dial above zero: nothing here measures latency or replicates.
// Creating, deleting and changing the policy are asynchronous, as in AWS: the
// request returns a token, and DescribeMultiRegionAccessPointOperation reports
// IN_PROGRESS until mrapDelay has passed on the service clock. The policy is
// stored and returned; it isn't evaluated on requests.

const mrapDelay = 2 * time.Second

var mrapName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{2,49}$`)

type mrapRegion struct {
	Bucket        string
	Region        string
	BucketAccount string
	Dial          int
}

type mrapRecord struct {
	Name, Account, Alias, Policy string
	Created                      time.Time
	Block                        publicAccessBlock
	Regions                      []mrapRegion
	Deleted                      time.Time // set while a delete is in progress
}

func (m mrapRecord) arn() string {
	return awslocal.MakeARN("s3", "", m.Account, "accesspoint/"+m.Alias)
}

// ready reports whether the access point accepts requests.
func (m mrapRecord) status(now time.Time) string {
	switch {
	case !m.Deleted.IsZero():
		return "DELETING"
	case now.Before(m.Created.Add(mrapDelay)):
		return "CREATING"
	}
	return "READY"
}

// pickMRAPRoute is the Region a request to the access point goes to: the
// first with a traffic dial above zero.
func pickMRAPRoute(regions []mrapRegion) (mrapRegion, bool) {
	for _, r := range regions {
		if r.Dial > 0 {
			return r, true
		}
	}
	return mrapRegion{}, false
}

// validRoutes checks a route update against the access point's Regions.
func applyMRAPRoutes(regions []mrapRegion, updates []mrapRouteXML) ([]mrapRegion, error) {
	out := append([]mrapRegion(nil), regions...)
	for _, u := range updates {
		if u.Dial < 0 || u.Dial > 100 {
			return nil, invalidArgument("TrafficDialPercentage must be 0 or 100.")
		}
		found := false
		for i := range out {
			if out[i].Region == u.Region && (u.Bucket == "" || out[i].Bucket == u.Bucket) {
				out[i].Dial, found = u.Dial, true
			}
		}
		if !found {
			return nil, invalidArgument("The access point has no bucket in Region %s.", u.Region)
		}
	}
	return out, nil
}

type mrapRouteXML struct {
	Bucket string `xml:"Bucket"`
	Region string `xml:"Region"`
	Dial   int    `xml:"TrafficDialPercentage"`
}

const mrapColumns = `name, account, alias, created, block, regions, policy, deleted`

func scanMRAP(scan func(...any) error) (mrapRecord, error) {
	var m mrapRecord
	var created, deleted int64
	var block, regions string
	err := scan(&m.Name, &m.Account, &m.Alias, &created, &block, &regions, &m.Policy, &deleted)
	if errors.Is(err, sql.ErrNoRows) {
		return m, s3Errorf(404, "NoSuchMultiRegionAccessPoint", "The specified Multi-Region Access Point does not exist")
	}
	if err != nil {
		return m, err
	}
	m.Created = time.UnixMilli(created).UTC()
	if deleted != 0 {
		m.Deleted = time.UnixMilli(deleted).UTC()
	}
	if err := json.Unmarshal([]byte(block), &m.Block); err != nil {
		return m, err
	}
	return m, json.Unmarshal([]byte(regions), &m.Regions)
}

func (s *Service) mrap(ctx context.Context, q querier, account, name string) (mrapRecord, error) {
	return scanMRAP(q.QueryRowContext(ctx, `SELECT `+mrapColumns+` FROM s3_mraps WHERE name = ? AND account = ?`, name, account).Scan)
}

func (s *Service) saveMRAP(ctx context.Context, q querier, m mrapRecord) error {
	block, _ := json.Marshal(m.Block)
	regions, _ := json.Marshal(m.Regions)
	var deleted int64
	if !m.Deleted.IsZero() {
		deleted = m.Deleted.UnixMilli()
	}
	_, err := q.ExecContext(ctx, `INSERT OR REPLACE INTO s3_mraps (`+mrapColumns+`) VALUES (?,?,?,?,?,?,?,?)`,
		m.Name, m.Account, m.Alias, m.Created.UnixMilli(), string(block), string(regions), m.Policy, deleted)
	return err
}

// mrapOperation is an asynchronous request's record.
type mrapOperation struct {
	Token, Operation string
	Created          time.Time
	Name             string
	Regions          []mrapRegion
	Policy           string
}

func (s *Service) startMRAPOperation(ctx context.Context, q querier, account, operation string, m mrapRecord, policyText string) (string, error) {
	token := awslocal.MakeARN("s3", "us-west-2", account, "async-request/mrap/"+strings.ToLower(operation[:1])+operation[1:]+"/"+newVersionID())
	regions, _ := json.Marshal(m.Regions)
	_, err := q.ExecContext(ctx, `INSERT INTO s3_mrap_ops (token, account, operation, created, name, block, regions, policy) VALUES (?,?,?,?,?,?,?,?)`,
		token, account, operation, s.now().UnixMilli(), m.Name, mustJSON(m.Block), string(regions), policyText)
	return token, err
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func newMRAPAlias() string {
	const alphabet = "abcdefghijklmnopqrstuvwxyz234567"
	b := make([]byte, 12)
	rand.Read(b)
	for i := range b {
		b[i] = alphabet[int(b[i])%len(alphabet)]
	}
	return string(b) + ".mrap"
}

type mrapRegionXML struct {
	Bucket          string `xml:"Bucket"`
	BucketAccountID string `xml:"BucketAccountId,omitempty"`
	Region          string `xml:"Region,omitempty"`
}

type mrapReport struct {
	Alias     string            `xml:"Alias"`
	CreatedAt string            `xml:"CreatedAt"`
	Name      string            `xml:"Name"`
	Block     publicAccessBlock `xml:"PublicAccessBlock"`
	Regions   []mrapRegionXML   `xml:"Regions>Region"`
	Status    string            `xml:"Status"`
}

func (m mrapRecord) report(now time.Time) mrapReport {
	out := mrapReport{Alias: m.Alias, CreatedAt: iso(m.Created), Name: m.Name, Block: m.Block, Status: m.status(now)}
	for _, r := range m.Regions {
		out.Regions = append(out.Regions, mrapRegionXML{Bucket: r.Bucket, BucketAccountID: r.BucketAccount, Region: r.Region})
	}
	return out
}

func (s *Service) controlMRAP(w http.ResponseWriter, r *http.Request, rest, account string) error {
	ctx := r.Context()
	fields := map[string]any{"Account": account}
	authorize := func(op, name string) error {
		if name != "" {
			fields["ResourceArn"] = awslocal.MakeARN("s3", "", account, "accesspoint/"+name)
		}
		return protocol.Authorize(ctx, op, fields)
	}
	switch {
	case rest == "async-requests/mrap/create" && r.Method == http.MethodPost:
		return s.createMRAP(w, r, account, authorize)
	case rest == "async-requests/mrap/delete" && r.Method == http.MethodPost:
		var in struct {
			Details struct{ Name string }
		}
		if err := readXML(bodyReader(r), &in); err != nil {
			return err
		}
		if err := authorize("DeleteMultiRegionAccessPoint", in.Details.Name); err != nil {
			return err
		}
		m, err := s.mrap(ctx, s.st.db, account, in.Details.Name)
		if err != nil {
			return err
		}
		m.Deleted = s.now()
		if err := s.saveMRAP(ctx, s.st.db, m); err != nil {
			return err
		}
		return s.writeMRAPToken(w, ctx, account, "DeleteMultiRegionAccessPoint", m, "")
	case rest == "async-requests/mrap/put-policy" && r.Method == http.MethodPost:
		var in struct {
			Details struct{ Name, Policy string }
		}
		if err := readXML(bodyReader(r), &in); err != nil {
			return err
		}
		if err := authorize("PutMultiRegionAccessPointPolicy", in.Details.Name); err != nil {
			return err
		}
		m, err := s.mrap(ctx, s.st.db, account, in.Details.Name)
		if err != nil {
			return err
		}
		doc, err := policy.Parse(in.Details.Policy)
		if err != nil {
			return s3Errorf(400, "MalformedPolicy", "Policies must be valid JSON and contain a Statement.")
		}
		if m.Block.BlockPublicPolicy && isPublicPolicy(doc) {
			return s3Errorf(403, "AccessDenied", "Access Denied")
		}
		m.Policy = in.Details.Policy
		if err := s.saveMRAP(ctx, s.st.db, m); err != nil {
			return err
		}
		return s.writeMRAPToken(w, ctx, account, "PutMultiRegionAccessPointPolicy", m, in.Details.Policy)
	case strings.HasPrefix(rest, "async-requests/mrap/") && r.Method == http.MethodGet:
		token, err := url.PathUnescape(strings.TrimPrefix(rest, "async-requests/mrap/"))
		if err != nil {
			return invalidArgument("The request token isn't URL-encoded correctly.")
		}
		return s.describeMRAPOperation(w, r, account, token)
	case rest == "mrap/instances" && r.Method == http.MethodGet:
		if err := authorize("ListMultiRegionAccessPoints", ""); err != nil {
			return err
		}
		return s.listMRAPs(w, r, account)
	}
	path, ok := strings.CutPrefix(rest, "mrap/instances/")
	if !ok {
		return s3Errorf(405, "MethodNotAllowed", "The specified method is not allowed against this resource.")
	}
	path, err := url.PathUnescape(path)
	if err != nil {
		return invalidArgument("The name isn't URL-encoded correctly.")
	}
	name, sub := path, ""
	for _, suffix := range []string{"routes", "policystatus", "policy"} {
		if head, ok := strings.CutSuffix(path, "/"+suffix); ok {
			name, sub = head, suffix
			break
		}
	}
	op := map[string]string{"GET ": "GetMultiRegionAccessPoint", "GET policy": "GetMultiRegionAccessPointPolicy",
		"GET policystatus": "GetMultiRegionAccessPointPolicyStatus", "GET routes": "GetMultiRegionAccessPointRoutes",
		"PATCH routes": "SubmitMultiRegionAccessPointRoutes"}[r.Method+" "+sub]
	if op == "" {
		return s3Errorf(405, "MethodNotAllowed", "The specified method is not allowed against this resource.")
	}
	if sub == "routes" { // the route operations name the access point by ARN
		alias, ok := mrapReference(name)
		if !ok {
			return invalidArgument("The Multi-Region Access Point ARN %q isn't valid.", name)
		}
		m, err := s.mrapByAlias(ctx, account, alias)
		if err != nil {
			return err
		}
		name = m.Name
	}
	if err := authorize(op, name); err != nil {
		return err
	}
	m, err := s.mrap(ctx, s.st.db, account, name)
	if err != nil {
		return err
	}
	ns := controlNS
	switch op {
	case "GetMultiRegionAccessPoint":
		writeXML(w, 200, struct {
			XMLName xml.Name
			Point   mrapReport `xml:"AccessPoint"`
		}{xml.Name{Space: ns, Local: "GetMultiRegionAccessPointResult"}, m.report(s.now())})
	case "GetMultiRegionAccessPointPolicy":
		type pol struct {
			Policy string `xml:"Policy"`
		}
		out := struct {
			XMLName     xml.Name `xml:"http://awss3control.amazonaws.com/doc/2018-08-20/ GetMultiRegionAccessPointPolicyResult"`
			Established *pol     `xml:"Policy>Established"`
		}{}
		if m.Policy != "" {
			out.Established = &pol{m.Policy}
		}
		writeXML(w, 200, out)
	case "GetMultiRegionAccessPointPolicyStatus":
		doc, _ := policy.Parse(m.Policy)
		writeXML(w, 200, struct {
			XMLName  xml.Name `xml:"http://awss3control.amazonaws.com/doc/2018-08-20/ GetMultiRegionAccessPointPolicyStatusResult"`
			IsPublic bool     `xml:"Established>IsPublic"`
		}{IsPublic: m.Policy != "" && isPublicPolicy(doc)})
	case "GetMultiRegionAccessPointRoutes":
		out := struct {
			XMLName xml.Name       `xml:"http://awss3control.amazonaws.com/doc/2018-08-20/ GetMultiRegionAccessPointRoutesResult"`
			Mrap    string         `xml:"Mrap"`
			Routes  []mrapRouteXML `xml:"Routes>Route"`
		}{Mrap: m.arn()}
		for _, region := range m.Regions {
			out.Routes = append(out.Routes, mrapRouteXML{Bucket: region.Bucket, Region: region.Region, Dial: region.Dial})
		}
		writeXML(w, 200, out)
	case "SubmitMultiRegionAccessPointRoutes":
		var in struct {
			Routes []mrapRouteXML `xml:"RouteUpdates>Route"`
		}
		if err := readXML(bodyReader(r), &in); err != nil {
			return err
		}
		updated, err := applyMRAPRoutes(m.Regions, in.Routes)
		if err != nil {
			return err
		}
		m.Regions = updated
		if err := s.saveMRAP(ctx, s.st.db, m); err != nil {
			return err
		}
		w.WriteHeader(200)
	}
	return nil
}

func (s *Service) mrapByAlias(ctx context.Context, account, alias string) (mrapRecord, error) {
	return scanMRAP(s.st.db.QueryRowContext(ctx, `SELECT `+mrapColumns+` FROM s3_mraps WHERE alias = ? AND account = ?`, alias, account).Scan)
}

func (s *Service) writeMRAPToken(w http.ResponseWriter, ctx context.Context, account, operation string, m mrapRecord, policyText string) error {
	token, err := s.startMRAPOperation(ctx, s.st.db, account, operation, m, policyText)
	if err != nil {
		return err
	}
	element := operation + "Result"
	writeXML(w, 200, struct {
		XMLName xml.Name
		Token   string `xml:"RequestTokenARN"`
	}{xml.Name{Space: controlNS, Local: element}, token})
	return nil
}

func (s *Service) createMRAP(w http.ResponseWriter, r *http.Request, account string, authorize func(op, name string) error) error {
	ctx := r.Context()
	var in struct {
		ClientToken string
		Details     struct {
			Name    string
			Block   *publicAccessBlock `xml:"PublicAccessBlock"`
			Regions []struct {
				Bucket          string
				BucketAccountId string
			} `xml:"Regions>Region"`
		}
	}
	if err := readXML(bodyReader(r), &in); err != nil {
		return err
	}
	name := in.Details.Name
	if err := authorize("CreateMultiRegionAccessPoint", name); err != nil {
		return err
	}
	if !mrapName.MatchString(name) || strings.HasSuffix(name, "-") {
		return invalidArgument("The Multi-Region Access Point name must be 3 to 50 lowercase letters, numbers and hyphens, starting and ending with a letter or number.")
	}
	if len(in.Details.Regions) == 0 {
		return invalidArgument("A Multi-Region Access Point needs at least one bucket.")
	}
	m := mrapRecord{Name: name, Account: account, Alias: newMRAPAlias(), Created: s.now().UTC(), Block: publicAccessBlock{true, true, true, true}}
	if in.Details.Block != nil {
		m.Block = *in.Details.Block
	}
	seen := map[string]bool{}
	for _, region := range in.Details.Regions {
		b, err := s.st.bucket(ctx, s.st.db, region.Bucket)
		if err != nil {
			return err
		}
		if b.Directory {
			return invalidArgument("A directory bucket can't be in a Multi-Region Access Point.")
		}
		owner := region.BucketAccountId
		if owner == "" {
			owner = account
		}
		if b.Account != owner {
			return s3Errorf(403, "AccessDenied", "Access Denied")
		}
		if seen[b.Region] {
			return invalidArgument("A Multi-Region Access Point can have one bucket in each Region; %s has two.", b.Region)
		}
		seen[b.Region] = true
		m.Regions = append(m.Regions, mrapRegion{Bucket: b.Name, Region: b.Region, BucketAccount: b.Account, Dial: 100})
	}
	tx, err := s.st.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := s.mrap(ctx, tx, account, name); err == nil {
		return s3Errorf(409, "AccessPointAlreadyOwnedByYou", "Your previous request to create the named access point succeeded and you already own it.")
	}
	if err := s.saveMRAP(ctx, tx, m); err != nil {
		return err
	}
	token, err := s.startMRAPOperation(ctx, tx, account, "CreateMultiRegionAccessPoint", m, "")
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	writeXML(w, 200, struct {
		XMLName xml.Name `xml:"http://awss3control.amazonaws.com/doc/2018-08-20/ CreateMultiRegionAccessPointResult"`
		Token   string   `xml:"RequestTokenARN"`
	}{Token: token})
	return nil
}

func (s *Service) describeMRAPOperation(w http.ResponseWriter, r *http.Request, account, token string) error {
	ctx := r.Context()
	if err := protocol.Authorize(ctx, "DescribeMultiRegionAccessPointOperation", map[string]any{"Account": account}); err != nil {
		return err
	}
	var op mrapOperation
	var created int64
	var block, regions string
	err := s.st.db.QueryRowContext(ctx, `SELECT operation, created, name, block, regions, policy FROM s3_mrap_ops WHERE token = ? AND account = ?`, token, account).
		Scan(&op.Operation, &created, &op.Name, &block, &regions, &op.Policy)
	if errors.Is(err, sql.ErrNoRows) {
		return s3Errorf(404, "NoSuchAsyncRequest", "The specified async request does not exist")
	}
	if err != nil {
		return err
	}
	var pab publicAccessBlock
	json.Unmarshal([]byte(block), &pab)
	json.Unmarshal([]byte(regions), &op.Regions)
	createdAt := time.UnixMilli(created).UTC()
	status := "IN_PROGRESS"
	if !s.now().Before(createdAt.Add(mrapDelay)) {
		status = "SUCCEEDED"
	}
	type regional struct {
		Name          string `xml:"Name"`
		RequestStatus string `xml:"RequestStatus"`
	}
	type bucketRef struct {
		Bucket          string `xml:"Bucket"`
		BucketAccountID string `xml:"BucketAccountId,omitempty"`
	}
	var details struct {
		Create *struct {
			Name    string            `xml:"Name"`
			Block   publicAccessBlock `xml:"PublicAccessBlock"`
			Regions []bucketRef       `xml:"Regions>Region"`
		} `xml:"CreateMultiRegionAccessPointRequest"`
		Delete *struct {
			Name string `xml:"Name"`
		} `xml:"DeleteMultiRegionAccessPointRequest"`
		Put *struct {
			Name   string `xml:"Name"`
			Policy string `xml:"Policy"`
		} `xml:"PutMultiRegionAccessPointPolicyRequest"`
	}
	switch op.Operation {
	case "CreateMultiRegionAccessPoint":
		details.Create = &struct {
			Name    string            `xml:"Name"`
			Block   publicAccessBlock `xml:"PublicAccessBlock"`
			Regions []bucketRef       `xml:"Regions>Region"`
		}{Name: op.Name, Block: pab}
		for _, region := range op.Regions {
			details.Create.Regions = append(details.Create.Regions, bucketRef{region.Bucket, region.BucketAccount})
		}
	case "DeleteMultiRegionAccessPoint":
		details.Delete = &struct {
			Name string `xml:"Name"`
		}{op.Name}
	default:
		details.Put = &struct {
			Name   string `xml:"Name"`
			Policy string `xml:"Policy"`
		}{op.Name, op.Policy}
	}
	out := struct {
		XMLName xml.Name `xml:"http://awss3control.amazonaws.com/doc/2018-08-20/ DescribeMultiRegionAccessPointOperationResult"`
		Async   struct {
			CreationTime  string `xml:"CreationTime"`
			Operation     string `xml:"Operation"`
			Token         string `xml:"RequestTokenARN"`
			Parameters    any    `xml:"RequestParameters"`
			RequestStatus string `xml:"RequestStatus"`
			Response      struct {
				Regions []regional `xml:"MultiRegionAccessPointDetails>Regions>Region"`
			} `xml:"ResponseDetails"`
		} `xml:"AsyncOperation"`
	}{}
	out.Async.CreationTime, out.Async.Operation, out.Async.Token, out.Async.RequestStatus = iso(createdAt), op.Operation, token, status
	out.Async.Parameters = details
	for _, region := range op.Regions {
		out.Async.Response.Regions = append(out.Async.Response.Regions, regional{region.Region, status})
	}
	writeXML(w, 200, out)
	return nil
}

func (s *Service) listMRAPs(w http.ResponseWriter, r *http.Request, account string) error {
	q := r.URL.Query()
	limit := 100
	if raw := q.Get("maxResults"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 100 {
			return invalidArgument("maxResults must be between 1 and 100.")
		}
		limit = n
	}
	rows, err := queryRows(r.Context(), s.st.db, `SELECT `+mrapColumns+` FROM s3_mraps WHERE account = ? AND name > ? ORDER BY name LIMIT ?`,
		func(rows *sql.Rows) (mrapRecord, error) { return scanMRAP(rows.Scan) }, account, q.Get("nextToken"), limit+1)
	if err != nil {
		return err
	}
	out := struct {
		XMLName   xml.Name     `xml:"http://awss3control.amazonaws.com/doc/2018-08-20/ ListMultiRegionAccessPointsResult"`
		Points    []mrapReport `xml:"AccessPoints>AccessPoint"`
		NextToken string       `xml:",omitempty"`
	}{}
	if len(rows) > limit {
		rows = rows[:limit]
		out.NextToken = rows[limit-1].Name
	}
	for _, m := range rows {
		out.Points = append(out.Points, m.report(s.now()))
	}
	writeXML(w, 200, out)
	return nil
}

// A deleted access point goes away once the delete has finished.
func (s *Service) tickMRAPs(ctx context.Context) error {
	cutoff := s.now().Add(-mrapDelay).UnixMilli()
	_, err := s.st.db.ExecContext(ctx, `DELETE FROM s3_mraps WHERE deleted != 0 AND deleted <= ?`, cutoff)
	return err
}

// mrapHost is the access point alias a request host names, or "".
func mrapHost(host string) string {
	alias, _, ok := strings.Cut(host, ".accesspoint.s3-global.")
	if !ok || !strings.HasSuffix(alias, ".mrap") {
		return ""
	}
	return alias
}

// mrapReference is the alias a bucket name or ARN of an access point names.
func mrapReference(ref string) (string, bool) {
	if alias, ok := strings.CutSuffix(ref, ".mrap"); ok && alias != "" && !strings.ContainsAny(ref, ":/") {
		return ref, true
	}
	arn, err := awslocal.ParseARN(ref)
	if err != nil || arn.Service != "s3" || arn.Region != "" {
		return "", false
	}
	alias, ok := strings.CutPrefix(arn.Resource, "accesspoint/")
	if !ok || !strings.HasSuffix(alias, ".mrap") {
		return "", false
	}
	return alias, true
}

// routeMRAP points a request to a Multi-Region Access Point at the bucket its
// traffic dials choose.
func (s *Service) routeMRAP(rq *req) error {
	alias, ok := mrapReference(rq.bucket)
	if !ok {
		return nil
	}
	m, err := scanMRAP(s.st.db.QueryRowContext(rq.ctx, `SELECT `+mrapColumns+` FROM s3_mraps WHERE alias = ?`, alias).Scan)
	if err != nil {
		return s3Errorf(404, "NoSuchAccessPoint", "The specified access point does not exist")
	}
	if m.status(s.now()) != "READY" {
		return s3Errorf(404, "NoSuchAccessPoint", "The specified access point does not exist")
	}
	route, ok := pickMRAPRoute(m.Regions)
	if !ok {
		return s3Errorf(503, "ServiceUnavailable", "Every Region of this Multi-Region Access Point has a traffic dial of 0.")
	}
	rq.bucket = route.Bucket
	return nil
}
