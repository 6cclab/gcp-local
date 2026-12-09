package logs

import (
	"cmp"
	"context"
	"encoding/json"
	"slices"

	"github.com/google/uuid"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

type policyRec struct {
	Document    string `json:"document"`
	Updated     int64  `json:"updated"`
	Revision    string `json:"revision"`
	ResourceArn string `json:"resourceArn,omitempty"`
}

type putResourcePolicyIn struct {
	PolicyName         string  `json:"policyName"`
	PolicyDocument     string  `json:"policyDocument"`
	ResourceArn        string  `json:"resourceArn"`
	ExpectedRevisionID *string `json:"expectedRevisionId"`
}

type resourcePolicy struct {
	PolicyName      string `json:"policyName"`
	PolicyDocument  string `json:"policyDocument"`
	LastUpdatedTime int64  `json:"lastUpdatedTime"`
	PolicyScope     string `json:"policyScope"`
	ResourceArn     string `json:"resourceArn,omitempty"`
	RevisionID      string `json:"revisionId"`
}

type putResourcePolicyOut struct {
	ResourcePolicy *resourcePolicy `json:"resourcePolicy"`
	RevisionID     string          `json:"revisionId"`
}

type describeResourcePoliciesIn struct {
	NextToken   *string `json:"nextToken"`
	Limit       *int32  `json:"limit"`
	ResourceArn string  `json:"resourceArn"`
}

type describeResourcePoliciesOut struct {
	ResourcePolicies []resourcePolicy `json:"resourcePolicies"`
	NextToken        *string          `json:"nextToken,omitempty"`
}

type deleteResourcePolicyIn struct {
	PolicyName string `json:"policyName"`
}

type queryMetadata struct {
	Query   string   `json:"query"`
	Groups  []string `json:"groups"`
	Created int64    `json:"created"`
	Bytes   int      `json:"bytes"`
}

type queryRec struct {
	queryMetadata
	Results [][]ResultField `json:"results"`
	Scanned int             `json:"scanned"`
	Matched *int            `json:"matched,omitempty"`
}

const queryComplete = "Complete"

type startQueryIn struct {
	LogGroupName        string   `json:"logGroupName"`
	LogGroupNames       []string `json:"logGroupNames"`
	LogGroupIdentifiers []string `json:"logGroupIdentifiers"`
	StartTime           *int64   `json:"startTime"`
	EndTime             *int64   `json:"endTime"`
	QueryString         string   `json:"queryString"`
	Limit               *int32   `json:"limit"`
}

type startQueryOut struct {
	QueryID string `json:"queryId"`
}

type getQueryResultsIn struct {
	QueryID string `json:"queryId"`
}

type resultFieldJSON struct {
	Field string `json:"field"`
	Value string `json:"value"`
}

type queryStatistics struct {
	RecordsMatched float64 `json:"recordsMatched"`
	RecordsScanned float64 `json:"recordsScanned"`
	BytesScanned   float64 `json:"bytesScanned"`
}

type getQueryResultsOut struct {
	QueryLanguage string              `json:"queryLanguage"`
	Results       [][]resultFieldJSON `json:"results"`
	Statistics    queryStatistics     `json:"statistics"`
	Status        string              `json:"status"`
}

func (s *Service) registerMisc() {
	t := s.table
	protocol.Register(t, "PutResourcePolicy", s.putResourcePolicy)
	protocol.Register(t, "DescribeResourcePolicies", s.describeResourcePolicies)
	protocol.Register(t, "DeleteResourcePolicy", s.deleteResourcePolicy)
	protocol.Register(t, "StartQuery", s.startQuery)
	protocol.Register(t, "GetQueryResults", s.getQueryResults)
	protocol.Register(t, "DescribeQueries", s.describeQueries)
	protocol.Register(t, "StopQuery", s.stopQuery)
}

func (s *Service) putResourcePolicy(ctx context.Context, in *putResourcePolicyIn) (*putResourcePolicyOut, error) {
	if in.PolicyName == "" {
		return nil, invalid("policyName is required.")
	}
	if !json.Valid([]byte(in.PolicyDocument)) {
		return nil, invalid("policyDocument isn't valid JSON.")
	}
	c := protocol.CallerFrom(ctx)
	db, err := s.db(c.Account)
	if err != nil {
		return nil, err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var old policyRec
	found, err := getRec(ctx, tx, kindPolicy, c.Region, "", in.PolicyName, &old)
	if err != nil {
		return nil, err
	}
	if in.ExpectedRevisionID != nil && (!found || old.Revision != *in.ExpectedRevisionID) {
		return nil, protocol.Errorf(400, "OperationAbortedException", "The revision id %s doesn't match the policy's current revision.", *in.ExpectedRevisionID)
	}
	rec := policyRec{Document: in.PolicyDocument, Updated: s.nowMillis(), Revision: uuid.NewString(), ResourceArn: in.ResourceArn}
	if err := putRec(ctx, tx, kindPolicy, c.Region, "", in.PolicyName, rec); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	p := toPolicy(in.PolicyName, rec)
	return &putResourcePolicyOut{ResourcePolicy: &p, RevisionID: rec.Revision}, nil
}

func toPolicy(name string, r policyRec) resourcePolicy {
	scope := "ACCOUNT"
	if r.ResourceArn != "" {
		scope = "RESOURCE"
	}
	return resourcePolicy{PolicyName: name, PolicyDocument: r.Document, LastUpdatedTime: r.Updated, PolicyScope: scope, ResourceArn: r.ResourceArn, RevisionID: r.Revision}
}

func (s *Service) describeResourcePolicies(ctx context.Context, in *describeResourcePoliciesIn) (*describeResourcePoliciesOut, error) {
	start, n, err := page(in.NextToken, in.Limit, 50, 50)
	if err != nil {
		return nil, err
	}
	c := protocol.CallerFrom(ctx)
	db, err := s.db(c.Account)
	if err != nil {
		return nil, err
	}
	recs, err := listRecs[policyRec](ctx, db, kindPolicy, c.Region, "")
	if err != nil {
		return nil, err
	}
	all := []resourcePolicy{}
	for _, r := range recs {
		if in.ResourceArn == "" || r.V.ResourceArn == in.ResourceArn {
			all = append(all, toPolicy(r.Name, r.V))
		}
	}
	pageOut, next := slice(all, start, n)
	return &describeResourcePoliciesOut{ResourcePolicies: pageOut, NextToken: next}, nil
}

func (s *Service) deleteResourcePolicy(ctx context.Context, in *deleteResourcePolicyIn) (*empty, error) {
	c := protocol.CallerFrom(ctx)
	db, err := s.db(c.Account)
	if err != nil {
		return nil, err
	}
	ok, err := delRec(ctx, db, kindPolicy, c.Region, "", in.PolicyName)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, notFound("policy")
	}
	return nil, nil
}

// startQuery runs the whole query at once: a local log group is small, so
// GetQueryResults always finds it Complete.
func (s *Service) startQuery(ctx context.Context, in *startQueryIn) (*startQueryOut, error) {
	q, err := ParseQuery(in.QueryString)
	if err != nil {
		return nil, protocol.Errorf(400, "MalformedQueryException", "%v", err)
	}
	if in.Limit != nil {
		if *in.Limit < 1 {
			return nil, invalid("limit must be positive.")
		}
		q.Limit = min(q.Limit, int(*in.Limit))
	}
	if in.StartTime == nil || in.EndTime == nil {
		return nil, invalid("startTime and endTime are required.")
	}
	var names []string
	for _, v := range append(append([]string{in.LogGroupName}, in.LogGroupNames...), in.LogGroupIdentifiers...) {
		if v == "" {
			continue
		}
		name, err := groupFrom(&v, nil)
		if err != nil {
			return nil, err
		}
		names = append(names, name)
	}
	if len(names) == 0 {
		return nil, invalid("Specify logGroupName, logGroupNames or logGroupIdentifiers.")
	}
	c := protocol.CallerFrom(ctx)
	db, err := s.db(c.Account)
	if err != nil {
		return nil, err
	}
	created := s.nowMillis()
	var recs []Record
	size := 0
	from, to := *in.StartTime*1000, *in.EndTime*1000
	for _, g := range names {
		if _, err := s.requireGroup(ctx, db, c.Region, g); err != nil {
			return nil, err
		}
		rows, err := eventQuery{region: c.Region, group: g, from: &from, to: &to}.run(ctx, db)
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			recs = append(recs, Record{Timestamp: r.pos.ts, Ingestion: r.ingest, Message: r.msg, Stream: r.stream, Group: g, Account: c.Account})
			size += len(r.msg)
		}
	}
	results, matched := q.run(recs)
	rec := queryRec{
		queryMetadata: queryMetadata{Query: in.QueryString, Groups: names, Created: created, Bytes: size},
		Results:       results, Scanned: len(recs), Matched: &matched,
	}
	id := uuid.NewString()
	if err := putRec(ctx, db, kindQuery, c.Region, "", id, rec); err != nil {
		return nil, err
	}
	return &startQueryOut{QueryID: id}, nil
}

func (s *Service) getQueryResults(ctx context.Context, in *getQueryResultsIn) (*getQueryResultsOut, error) {
	c := protocol.CallerFrom(ctx)
	db, err := s.db(c.Account)
	if err != nil {
		return nil, err
	}
	var rec queryRec
	ok, err := getRec(ctx, db, kindQuery, c.Region, "", in.QueryID, &rec)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, notFound("query")
	}
	matched := len(rec.Results)
	if rec.Matched != nil {
		matched = *rec.Matched
	}
	out := &getQueryResultsOut{
		QueryLanguage: "CWLI", Status: queryComplete, Results: make([][]resultFieldJSON, len(rec.Results)),
		Statistics: queryStatistics{RecordsMatched: float64(matched), RecordsScanned: float64(rec.Scanned), BytesScanned: float64(rec.Bytes)},
	}
	for i, row := range rec.Results {
		out.Results[i] = make([]resultFieldJSON, 0, len(row))
		for _, f := range row {
			out.Results[i] = append(out.Results[i], resultFieldJSON{f.Field, f.Value})
		}
	}
	return out, nil
}

type describeQueriesIn struct {
	LogGroupName  *string `json:"logGroupName"`
	Status        string  `json:"status"`
	QueryLanguage string  `json:"queryLanguage"`
	MaxResults    *int32  `json:"maxResults"`
	NextToken     *string `json:"nextToken"`
}

type queryInfo struct {
	QueryID       string `json:"queryId"`
	QueryString   string `json:"queryString"`
	Status        string `json:"status"`
	CreateTime    int64  `json:"createTime"`
	LogGroupName  string `json:"logGroupName,omitempty"`
	QueryLanguage string `json:"queryLanguage"`
	BytesScanned  int    `json:"bytesScanned"`
}

type describeQueriesOut struct {
	Queries   []queryInfo `json:"queries"`
	NextToken *string     `json:"nextToken,omitempty"`
}

func (s *Service) describeQueries(ctx context.Context, in *describeQueriesIn) (*describeQueriesOut, error) {
	if in.MaxResults != nil && (*in.MaxResults < 1 || *in.MaxResults > 1000) {
		return nil, invalid("1 validation error detected: Value '%d' at 'maxResults' failed to satisfy constraint: Member must have value less than or equal to 1000 and greater than or equal to 1", *in.MaxResults)
	}
	start, limit, err := page(in.NextToken, in.MaxResults, 50, 1000)
	if err != nil {
		return nil, err
	}
	if in.LogGroupName != nil {
		if err := checkGroupName(*in.LogGroupName); err != nil {
			return nil, err
		}
	}
	switch in.Status {
	case "", queryComplete, "Scheduled", "Running", "Failed", "Cancelled", "Timeout", "Unknown":
	default:
		return nil, invalid("The specified status '%s' is invalid.", in.Status)
	}
	switch in.QueryLanguage {
	case "", "CWLI", "SQL", "PPL":
	default:
		return nil, invalid("The specified queryLanguage '%s' is invalid.", in.QueryLanguage)
	}
	out := &describeQueriesOut{Queries: []queryInfo{}}
	if (in.Status != "" && in.Status != queryComplete) || (in.QueryLanguage != "" && in.QueryLanguage != "CWLI") {
		return out, nil
	}
	c := protocol.CallerFrom(ctx)
	db, err := s.db(c.Account)
	if err != nil {
		return nil, err
	}
	recs, err := listRecs[queryMetadata](ctx, db, kindQuery, c.Region, "")
	if err != nil {
		return nil, err
	}
	slices.SortStableFunc(recs, func(a, b row[queryMetadata]) int {
		return cmp.Compare(b.V.Created, a.V.Created)
	})
	for _, r := range recs {
		group := ""
		if len(r.V.Groups) != 0 {
			group = r.V.Groups[0]
		}
		if in.LogGroupName != nil {
			if !slices.Contains(r.V.Groups, *in.LogGroupName) {
				continue
			}
			group = *in.LogGroupName
		}
		out.Queries = append(out.Queries, queryInfo{
			QueryID: r.Name, QueryString: r.V.Query, Status: queryComplete, CreateTime: r.V.Created / 1000,
			LogGroupName: group, QueryLanguage: "CWLI", BytesScanned: r.V.Bytes,
		})
	}
	out.Queries, out.NextToken = slice(out.Queries, start, limit)
	return out, nil
}

type stopQueryIn struct {
	QueryID string `json:"queryId"`
}

type stopQueryOut struct {
	Success bool `json:"success"`
}

func (s *Service) stopQuery(ctx context.Context, in *stopQueryIn) (*stopQueryOut, error) {
	if len(in.QueryID) == 0 || len(in.QueryID) > 256 {
		return nil, invalid("queryId must be between 1 and 256 characters.")
	}
	c := protocol.CallerFrom(ctx)
	db, err := s.db(c.Account)
	if err != nil {
		return nil, err
	}
	var rec queryMetadata
	found, err := getRec(ctx, db, kindQuery, c.Region, "", in.QueryID, &rec)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, notFound("query")
	}
	// The result is persisted only after the synchronous query finishes.
	return &stopQueryOut{Success: false}, nil
}
