package s3

import (
	"context"
	"database/sql"
	"encoding/json"
	"encoding/xml"
	"errors"
	"net"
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

const controlNS = "http://awss3control.amazonaws.com/doc/2018-08-20/"

const accessPointColumns = `name,account,region,bucket,bucket_account,created,vpc,block_public_acls,ignore_public_acls,block_public_policy,restrict_public_buckets,policy`

type publicAccessBlock struct {
	BlockPublicAcls       bool
	IgnorePublicAcls      bool
	BlockPublicPolicy     bool
	RestrictPublicBuckets bool
}

type accessPoint struct {
	Name          string
	Account       string `xml:"-"`
	Region        string `xml:"-"`
	Bucket        string
	BucketAccount string
	Created       int64             `xml:"-"`
	VPC           string            `xml:"-"`
	Block         publicAccessBlock `xml:"PublicAccessBlockConfiguration"`
	Policy        string            `xml:"-"`
}

func (ap accessPoint) arn() string {
	return awslocal.MakeARN("s3", ap.Region, ap.Account, "accesspoint/"+ap.Name)
}

func (ap accessPoint) alias() string { return ap.Name + "-" + ap.Account + "-s3alias" }

func (ap accessPoint) origin() string {
	if ap.VPC != "" {
		return "VPC"
	}
	return "Internet"
}

type accessPointVPC struct{ VpcId string }

type accessPointResult struct {
	XMLName                        xml.Name
	Name                           string
	Bucket                         string
	BucketAccountId                string
	AccessPointArn                 string
	Alias                          string
	NetworkOrigin                  string
	CreationDate                   string                `xml:",omitempty"`
	VpcConfiguration               *accessPointVPC       `xml:",omitempty"`
	PublicAccessBlockConfiguration *publicAccessBlock    `xml:",omitempty"`
	Endpoints                      []accessPointEndpoint `xml:"Endpoints>entry,omitempty"`
}

type accessPointEndpoint struct {
	Key   string `xml:"key"`
	Value string `xml:"value"`
}

func (ap accessPoint) result(element string) accessPointResult {
	out := accessPointResult{
		XMLName: xml.Name{Space: controlNS, Local: element},
		Name:    ap.Name, Bucket: ap.Bucket, BucketAccountId: ap.BucketAccount,
		AccessPointArn: ap.arn(), Alias: ap.alias(), NetworkOrigin: ap.origin(),
	}
	if ap.VPC != "" {
		out.VpcConfiguration = &accessPointVPC{ap.VPC}
	}
	if element == "GetAccessPointResult" {
		out.CreationDate = iso(time.UnixMilli(ap.Created))
		out.PublicAccessBlockConfiguration = &ap.Block
		out.Endpoints = []accessPointEndpoint{{"ipv4", "https://" + ap.Name + "-" + ap.Account + ".s3-accesspoint." + ap.Region + ".amazonaws.com"}}
	}
	return out
}

func scanAccessPoint(scan func(...any) error) (accessPoint, error) {
	var ap accessPoint
	err := scan(&ap.Name, &ap.Account, &ap.Region, &ap.Bucket, &ap.BucketAccount, &ap.Created, &ap.VPC,
		&ap.Block.BlockPublicAcls, &ap.Block.IgnorePublicAcls, &ap.Block.BlockPublicPolicy, &ap.Block.RestrictPublicBuckets, &ap.Policy)
	if errors.Is(err, sql.ErrNoRows) {
		err = s3Errorf(404, "NoSuchAccessPoint", "The specified access point does not exist")
	}
	return ap, err
}

var accessPointName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,48}[a-z0-9]$`)

func (s *Service) controlAccessPoint(w http.ResponseWriter, r *http.Request, rest string) error {
	ctx := r.Context()
	caller := protocol.CallerFrom(ctx)
	account := r.Header.Get("X-Amz-Account-Id")
	if !awslocal.ValidAccount(account) {
		return invalidArgument("The account ID must be a 12-digit AWS account ID.")
	}
	if account != caller.Account {
		return s3Errorf(403, "AccessDenied", "Access Denied")
	}
	const prefix = "accesspoint/"
	if rest == "accesspoint" && r.Method == http.MethodGet {
		if err := protocol.Authorize(ctx, "ListAccessPoints", nil); err != nil {
			return err
		}
		return s.listAccessPoints(w, r, account, caller.Region)
	}
	path, ok := strings.CutPrefix(rest, prefix)
	if !ok {
		return s3Errorf(405, "MethodNotAllowed", "The specified method is not allowed against this resource.")
	}
	name, sub, _ := strings.Cut(path, "/")
	if !accessPointName.MatchString(name) || strings.HasPrefix(name, "xn--") || strings.HasSuffix(name, "-s3alias") {
		return invalidArgument("The access point name is not valid.")
	}
	operations := map[string]string{
		"PUT ": "CreateAccessPoint", "GET ": "GetAccessPoint", "DELETE ": "DeleteAccessPoint",
		"PUT policy": "PutAccessPointPolicy", "GET policy": "GetAccessPointPolicy",
		"DELETE policy": "DeleteAccessPointPolicy", "GET policyStatus": "GetAccessPointPolicyStatus",
	}
	op := operations[r.Method+" "+sub]
	if op == "" {
		return s3Errorf(405, "MethodNotAllowed", "The specified method is not allowed against this resource.")
	}
	arn := awslocal.MakeARN("s3", caller.Region, account, "accesspoint/"+name)
	if err := protocol.Authorize(ctx, op, map[string]any{"ResourceArn": arn, "AccessPointName": name, "Account": account}); err != nil {
		return err
	}
	if op == "CreateAccessPoint" {
		return s.createAccessPoint(w, r, account, caller.Region, name)
	}
	ap, err := scanAccessPoint(s.st.db.QueryRowContext(ctx, `SELECT `+accessPointColumns+` FROM s3_access_points WHERE name=? AND account=? AND region=?`, name, account, caller.Region).Scan)
	if err != nil {
		return err
	}
	switch op {
	case "GetAccessPoint":
		writeXML(w, 200, ap.result("GetAccessPointResult"))
	case "DeleteAccessPoint":
		if _, err := s.st.db.ExecContext(ctx, `DELETE FROM s3_access_points WHERE name=? AND account=? AND region=?`, name, account, caller.Region); err != nil {
			return err
		}
		w.WriteHeader(204)
	case "PutAccessPointPolicy", "DeleteAccessPointPolicy":
		var in struct{ Policy string }
		if op == "PutAccessPointPolicy" {
			if err := readXML(bodyReader(r), &in); err != nil {
				return err
			}
			doc, err := policy.Parse(in.Policy)
			if err != nil {
				return s3Errorf(400, "MalformedPolicy", "Policies must be valid JSON and contain a Statement.")
			}
			if ap.Block.BlockPublicPolicy && isPublicPolicy(doc) {
				return s3Errorf(403, "AccessDenied", "Access Denied")
			}
		}
		if _, err := s.st.db.ExecContext(ctx, `UPDATE s3_access_points SET policy=? WHERE name=? AND account=? AND region=?`, in.Policy, name, account, caller.Region); err != nil {
			return err
		}
		w.WriteHeader(204)
	case "GetAccessPointPolicy", "GetAccessPointPolicyStatus":
		if ap.Policy == "" {
			return s3Errorf(404, "NoSuchAccessPointPolicy", "The access point policy does not exist")
		}
		if op == "GetAccessPointPolicy" {
			writeXML(w, 200, struct {
				XMLName xml.Name `xml:"http://awss3control.amazonaws.com/doc/2018-08-20/ GetAccessPointPolicyResult"`
				Policy  string
			}{Policy: ap.Policy})
		} else {
			doc, _ := policy.Parse(ap.Policy)
			writeXML(w, 200, struct {
				XMLName  xml.Name `xml:"http://awss3control.amazonaws.com/doc/2018-08-20/ GetAccessPointPolicyStatusResult"`
				IsPublic bool     `xml:"PolicyStatus>IsPublic"`
			}{IsPublic: isPublicPolicy(doc)})
		}
	}
	return nil
}

func (s *Service) createAccessPoint(w http.ResponseWriter, r *http.Request, account, region, name string) error {
	var in struct {
		Bucket           string
		BucketAccountId  string
		VpcConfiguration accessPointVPC
		Block            *publicAccessBlock `xml:"PublicAccessBlockConfiguration"`
	}
	if err := readXML(bodyReader(r), &in); err != nil {
		return err
	}
	if in.BucketAccountId == "" {
		in.BucketAccountId = account
	}
	ctx := r.Context()
	tx, err := s.st.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	b, err := s.st.bucket(ctx, tx, in.Bucket)
	if err != nil {
		return err
	}
	if b.Account != in.BucketAccountId {
		return s3Errorf(403, "AccessDenied", "Access Denied")
	}
	if b.Region != region {
		return invalidArgument("The access point and bucket must be in the same Region.")
	}
	if in.Block == nil {
		in.Block = &publicAccessBlock{true, true, true, true}
	}
	ap := accessPoint{Name: name, Account: account, Region: region, Bucket: b.Name, BucketAccount: b.Account, VPC: in.VpcConfiguration.VpcId, Block: *in.Block}
	result, err := tx.ExecContext(ctx, `INSERT INTO s3_access_points (`+accessPointColumns+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,'') ON CONFLICT DO NOTHING`,
		name, account, region, b.Name, b.Account, s.now().UnixMilli(), ap.VPC, ap.Block.BlockPublicAcls, ap.Block.IgnorePublicAcls, ap.Block.BlockPublicPolicy, ap.Block.RestrictPublicBuckets)
	if err != nil {
		return err
	}
	if count, err := result.RowsAffected(); err != nil {
		return err
	} else if count == 0 {
		return s3Errorf(409, "AccessPointAlreadyOwnedByYou", "Your previous request to create the named access point succeeded and you already own it.")
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	writeXML(w, 200, struct {
		XMLName        xml.Name `xml:"http://awss3control.amazonaws.com/doc/2018-08-20/ CreateAccessPointResult"`
		AccessPointArn string
		Alias          string
	}{AccessPointArn: ap.arn(), Alias: ap.alias()})
	return nil
}

func (s *Service) listAccessPoints(w http.ResponseWriter, r *http.Request, account, region string) error {
	q := r.URL.Query()
	limit := 1000
	if raw := q.Get("maxResults"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 1000 {
			return invalidArgument("maxResults must be between 1 and 1000.")
		}
		limit = n
	}
	// The bucket filter is named bucket in the S3 Control query.
	bucket := q.Get("bucket")
	points, err := queryRows(r.Context(), s.st.db, `SELECT `+accessPointColumns+` FROM s3_access_points
		WHERE account=? AND region=? AND (?='' OR bucket=?) AND name>? ORDER BY name LIMIT ?`,
		func(rows *sql.Rows) (accessPoint, error) { return scanAccessPoint(rows.Scan) }, account, region, bucket, bucket, q.Get("nextToken"), limit+1)
	if err != nil {
		return err
	}
	out := struct {
		XMLName   xml.Name            `xml:"http://awss3control.amazonaws.com/doc/2018-08-20/ ListAccessPointsResult"`
		Points    []accessPointResult `xml:"AccessPointList>AccessPoint"`
		NextToken string              `xml:",omitempty"`
	}{}
	if len(points) > limit {
		out.NextToken = points[limit-1].Name
		points = points[:limit]
	}
	for _, ap := range points {
		out.Points = append(out.Points, ap.result("AccessPoint"))
	}
	writeXML(w, 200, out)
	return nil
}

func isPublicPolicy(doc policy.Document) bool {
	for _, statement := range doc {
		if statement.Effect != "Allow" {
			continue
		}
		public := len(statement.NotPrincipal) > 0
		for _, values := range statement.Principal {
			for _, v := range values {
				public = public || v == "*"
			}
		}
		if !public {
			continue
		}
		for operator, keys := range statement.Condition {
			if operator != "StringEquals" && operator != "ArnEquals" {
				continue
			}
			for key, values := range keys {
				switch strings.ToLower(key) {
				case "aws:principalaccount", "aws:principalarn", "aws:principalorgid", "aws:sourceaccount", "aws:sourcearn", "aws:sourcevpc", "aws:sourcevpce", "s3:dataaccesspointaccount", "s3:dataaccesspointarn":
					fixed := len(values) > 0
					for _, v := range values {
						fixed = fixed && !strings.ContainsAny(v, "*?$")
					}
					if fixed {
						public = false
					}
				}
			}
		}
		if public {
			return true
		}
	}
	return false
}

// resolveAccessPoint handles aliases and ARNs after the host/path split.
func (s *Service) resolveAccessPoint(ctx context.Context, ref, region string) (*accessPoint, error) {
	if alias, ok := strings.CutSuffix(ref, "-s3alias"); ok && len(alias) > 13 && alias[len(alias)-13] == '-' {
		ap, err := scanAccessPoint(s.st.db.QueryRowContext(ctx, `SELECT `+accessPointColumns+` FROM s3_access_points WHERE name=? AND account=? AND region=?`, alias[:len(alias)-13], alias[len(alias)-12:], region).Scan)
		return &ap, err
	}
	if !strings.HasPrefix(ref, "arn:") {
		return nil, nil
	}
	if arn, err := awslocal.ParseARN(ref); err == nil && arn.Service == "s3" {
		name, ok := strings.CutPrefix(arn.Resource, "accesspoint/")
		if ok && accessPointName.MatchString(name) {
			ap, err := scanAccessPoint(s.st.db.QueryRowContext(ctx, `SELECT `+accessPointColumns+` FROM s3_access_points WHERE name=? AND account=? AND region=?`, name, arn.Account, arn.Region).Scan)
			return &ap, err
		}
	}
	return nil, nil
}

func accessPointHost(host string) string {
	label, suffix, ok := strings.Cut(host, ".s3-accesspoint.")
	if !ok {
		label, suffix, ok = strings.Cut(host, ".s3-accesspoint-fips.")
	}
	if !ok || len(label) <= 13 || label[len(label)-13] != '-' || !awslocal.ValidAccount(label[len(label)-12:]) {
		return ""
	}
	region, _, _ := strings.Cut(strings.TrimPrefix(suffix, "dualstack."), ".")
	return awslocal.MakeARN("s3", region, label[len(label)-12:], "accesspoint/"+label[:len(label)-13])
}

func (s *Service) requestAccessPoint(rq *req) (*accessPoint, error) {
	// A custom SDK endpoint retains the access point prefix on a local host.
	if alias := localAccessPointAlias(rq.r.Host); alias != "" {
		ap, err := s.resolveAccessPoint(rq.ctx, alias, rq.caller.Region)
		if err == nil {
			rq.key = strings.TrimPrefix(rq.r.URL.Path, "/")
			return ap, nil
		}
		if e, ok := err.(*s3Error); !ok || e.code != "NoSuchAccessPoint" {
			return nil, err
		}
	}
	return s.resolveAccessPoint(rq.ctx, rq.bucket, rq.caller.Region)
}

func localAccessPointAlias(host string) string {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.ToLower(host)
	_, rest, viaEndpoint := awslocal.SplitVPCEndpointHost(host)
	if viaEndpoint {
		host = rest + ".localhost" // NAME-ACCOUNT.s3.REGION
	}
	label, base, ok := strings.Cut(host, ".")
	if !ok || len(label) <= 13 || label[len(label)-13] != '-' || !awslocal.ValidAccount(label[len(label)-12:]) {
		return ""
	}
	if base != "localhost" && base != "s3.localhost" && !net.ParseIP(base).IsLoopback() && !(viaEndpoint && strings.HasPrefix(base, "s3.")) {
		return ""
	}
	return label + "-s3alias"
}

func accessPointPath(path string) (string, string, bool) {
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
	if err != nil || ref.Service != "s3" || !strings.HasPrefix(ref.Resource, "accesspoint/") {
		return "", "", false
	}
	key, err := url.PathUnescape(rest)
	if err != nil {
		key = rest
	}
	return head, key, true
}

type AccessPointAuthorization struct {
	Account, Origin, Policy string
	RestrictPublic          bool
}

func (s *Service) AccessPointAuthorization(ctx context.Context, arn string) (AccessPointAuthorization, error) {
	ap, err := s.resolveAccessPoint(ctx, arn, "")
	if err != nil {
		return AccessPointAuthorization{}, err
	}
	if ap == nil {
		return AccessPointAuthorization{}, s3Errorf(404, "NoSuchAccessPoint", "The specified access point does not exist")
	}
	doc, _ := policy.Parse(ap.Policy)
	return AccessPointAuthorization{ap.Account, ap.origin(), ap.Policy, ap.Block.RestrictPublicBuckets && isPublicPolicy(doc)}, nil
}

func (s *Service) controlAccessPointTags(w http.ResponseWriter, r *http.Request, ap *accessPoint) error {
	ctx := r.Context()
	if protocol.CallerFrom(ctx).Account != ap.Account || r.Header.Get("X-Amz-Account-Id") != ap.Account {
		return s3Errorf(403, "AccessDenied", "Access Denied")
	}
	fields := map[string]any{"ResourceArn": ap.arn()}
	var in controlTags
	var op string
	switch r.Method {
	case http.MethodGet:
		op = "ListTagsForResource"
	case http.MethodPost:
		op = "TagResource"
		if err := readXML(bodyReader(r), &in); err != nil {
			return err
		}
		tags := make(map[string]string, len(in.Tags))
		for _, tag := range in.Tags {
			tags[tag.Key] = tag.Value
		}
		fields["Tags"] = tags
	case http.MethodDelete:
		op = "UntagResource"
		fields["TagKeys"] = r.URL.Query()["tagKeys"]
	default:
		return s3Errorf(405, "MethodNotAllowed", "The specified method is not allowed against this resource.")
	}
	if err := protocol.Authorize(ctx, op, fields); err != nil {
		return err
	}
	tx, err := s.st.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var raw string
	err = tx.QueryRowContext(ctx, `SELECT tags FROM s3_access_points WHERE name=? AND account=? AND region=?`,
		ap.Name, ap.Account, ap.Region).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return s3Errorf(404, "NoSuchAccessPoint", "The specified access point does not exist")
	}
	if err != nil {
		return err
	}
	var tags map[string]string
	if err := json.Unmarshal([]byte(raw), &tags); err != nil {
		return err
	}
	if r.Method == http.MethodGet {
		writeXML(w, 200, listTagsResult{Tags: sortedTags(tags)})
		return nil
	}
	for _, tag := range in.Tags {
		tags[tag.Key] = tag.Value
	}
	if r.Method == http.MethodDelete {
		for _, key := range r.URL.Query()["tagKeys"] {
			delete(tags, key)
		}
	}
	data, err := json.Marshal(tags)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE s3_access_points SET tags=? WHERE name=? AND account=? AND region=?`, string(data), ap.Name, ap.Account, ap.Region)
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	w.WriteHeader(204)
	return nil
}
