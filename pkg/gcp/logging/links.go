package logging

import (
	"context"
	"database/sql"
	"regexp"
	"strings"

	"cloud.google.com/go/logging/apiv2/loggingpb"
	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/6cclab/stackyard/pkg/gcp/bigquery"
)

const kindLink = "link"

var linkIDPattern = regexp.MustCompile(`^[A-Za-z0-9_]{1,100}$`)

func parseLink(name string) (bucket, id string, err error) {
	bucket, id, ok := strings.Cut(name, "/links/")
	if !ok || !linkIDPattern.MatchString(id) {
		return "", "", status.Errorf(codes.InvalidArgument, "Invalid link name %q.", name)
	}
	return bucket, id, nil
}

func (s *Service) CreateLink(_ context.Context, r *loggingpb.CreateLinkRequest) (*longrunningpb.Operation, error) {
	key, location, _, err := parseBucketName(r.Parent)
	if err != nil {
		return nil, err
	}
	if strings.Contains(key, "/") {
		return nil, status.Error(codes.FailedPrecondition, "A BigQuery link requires a project log bucket.")
	}
	if !linkIDPattern.MatchString(r.LinkId) {
		return nil, status.Errorf(codes.InvalidArgument, "Invalid link ID %q.", r.LinkId)
	}
	if len(r.GetLink().GetDescription()) > 8000 {
		return nil, status.Error(codes.InvalidArgument, "Link description exceeds 8000 characters.")
	}
	namespace, hasNamespace := s.opts.BigQuery.(interface {
		LockDatasetNames() func()
		HasDataset(project, dataset string) (bool, error)
	})
	if hasNamespace {
		unlock := namespace.LockDatasetNames()
		defer unlock()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	b, err := s.activeBucketLocked(key, r.Parent)
	if err != nil {
		return nil, err
	}
	if !b.AnalyticsEnabled {
		return nil, status.Error(codes.FailedPrecondition, "Enable Log Analytics on the bucket before creating a link.")
	}
	links, err := s.linksLocked(key)
	if err != nil {
		return nil, err
	}
	name := r.Parent + "/links/" + r.LinkId
	for _, link := range links {
		if strings.HasSuffix(link.Name, "/links/"+r.LinkId) {
			return nil, status.Errorf(codes.AlreadyExists, "Dataset %s:%s already exists.", key, r.LinkId)
		}
		if strings.HasPrefix(link.Name, r.Parent+"/links/") {
			return nil, status.Error(codes.FailedPrecondition, "The bucket already has a link.")
		}
	}
	if hasNamespace {
		exists, err := namespace.HasDataset(key, r.LinkId)
		if err != nil {
			return nil, err
		}
		if exists {
			return nil, status.Errorf(codes.AlreadyExists, "Dataset %s:%s already exists.", key, r.LinkId)
		}
	}
	now := timestamppb.New(s.opts.Now())
	link := &loggingpb.Link{
		Name: name, Description: r.GetLink().GetDescription(), CreateTime: now, LifecycleState: loggingpb.LifecycleState_ACTIVE,
		BigqueryDataset: &loggingpb.BigQueryDataset{DatasetId: "bigquery.googleapis.com/projects/" + key + "/datasets/" + r.LinkId},
	}
	md := &loggingpb.LinkMetadata{StartTime: now, EndTime: now, State: loggingpb.OperationState_OPERATION_STATE_SUCCEEDED,
		Request: &loggingpb.LinkMetadata_CreateLinkRequest{CreateLinkRequest: r}}
	return s.changeLinkLocked(key, location, md, link, func(tx *sql.Tx) error {
		return putConfig(tx, kindLink, name, link)
	})
}

func (s *Service) GetLink(_ context.Context, r *loggingpb.GetLinkRequest) (*loggingpb.Link, error) {
	bucket, _, err := parseLink(r.Name)
	if err != nil {
		return nil, err
	}
	key, _, _, err := parseBucketName(bucket)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.activeBucketLocked(key, bucket); err != nil {
		return nil, err
	}
	link := &loggingpb.Link{}
	ok, err := s.getLocked(key, kindLink, r.Name, link)
	if err == nil && !ok {
		err = status.Errorf(codes.NotFound, "Link %s not found.", r.Name)
	}
	return link, err
}

func (s *Service) ListLinks(_ context.Context, r *loggingpb.ListLinksRequest) (*loggingpb.ListLinksResponse, error) {
	key, _, _, err := parseBucketName(r.Parent)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.activeBucketLocked(key, r.Parent); err != nil {
		return nil, err
	}
	links, err := listLocked(s, key, kindLink, r.Parent+"/links/", func() *loggingpb.Link { return &loggingpb.Link{} })
	return &loggingpb.ListLinksResponse{Links: links}, err
}

func (s *Service) DeleteLink(_ context.Context, r *loggingpb.DeleteLinkRequest) (*longrunningpb.Operation, error) {
	bucket, _, err := parseLink(r.Name)
	if err != nil {
		return nil, err
	}
	key, location, _, err := parseBucketName(bucket)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.activeBucketLocked(key, bucket); err != nil {
		return nil, err
	}
	ok, err := s.getLocked(key, kindLink, r.Name, &loggingpb.Link{})
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, status.Errorf(codes.NotFound, "Link %s not found.", r.Name)
	}
	now := timestamppb.New(s.opts.Now())
	md := &loggingpb.LinkMetadata{StartTime: now, EndTime: now, State: loggingpb.OperationState_OPERATION_STATE_SUCCEEDED,
		Request: &loggingpb.LinkMetadata_DeleteLinkRequest{DeleteLinkRequest: r}}
	return s.changeLinkLocked(key, location, md, &emptypb.Empty{}, func(tx *sql.Tx) error {
		_, err := tx.Exec(`DELETE FROM logging_config WHERE kind = ? AND name = ?`, kindLink, r.Name)
		return err
	})
}

func (s *Service) changeLinkLocked(key, location string, md *loggingpb.LinkMetadata, response proto.Message, change func(*sql.Tx) error) (*longrunningpb.Operation, error) {
	db, err := s.db(key)
	if err != nil {
		return nil, err
	}
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err := change(tx); err != nil {
		return nil, err
	}
	op, err := s.writeOperationLocked(tx, key, location, md, response, nil)
	if err != nil {
		return nil, err
	}
	return op, tx.Commit()
}

func (s *Service) linksLocked(key string) ([]*loggingpb.Link, error) {
	return listLocked(s, key, kindLink, scopeName(key)+"/locations/", func() *loggingpb.Link { return &loggingpb.Link{} })
}

// LinkedDatasets supplies BigQuery with metadata and live snapshot readers.
// Logging owns the link lifecycle and the underlying entries.
func (s *Service) LinkedDatasets(project string) ([]bigquery.LinkedDataset, error) {
	if _, err := parseProject("projects/" + project); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	links, err := s.linksLocked(project)
	if err != nil {
		return nil, err
	}
	var datasets []bigquery.LinkedDataset
	for _, link := range links {
		bucket, id, err := parseLink(link.Name)
		if err != nil {
			return nil, err
		}
		b, err := s.activeBucketLocked(project, bucket)
		if status.Code(err) == codes.NotFound || status.Code(err) == codes.FailedPrecondition {
			continue
		}
		if err != nil {
			return nil, err
		}
		_, location, _, _ := parseBucketName(b.Name)
		datasets = append(datasets, bigquery.LinkedDataset{
			ID: id, Description: link.Description, Location: location, Created: link.CreateTime.AsTime(),
			Rows: func() ([]bigquery.LogRow, error) {
				entries, err := s.bucketEntries(project, bucket, "")
				return analyticsRows(entries), err
			},
		})
	}
	return datasets, nil
}

func analyticsRows(entries []*loggingpb.LogEntry) []bigquery.LogRow {
	rows := make([]bigquery.LogRow, 0, len(entries))
	for _, entry := range entries {
		m := entryMap(entry)
		row := bigquery.LogRow{
			Timestamp: entry.GetTimestamp().AsTime(), ReceiveTimestamp: entry.GetReceiveTimestamp().AsTime(),
			LogName: entry.LogName, Severity: entry.Severity.String(), InsertID: entry.InsertId,
			ResourceType: entry.GetResource().GetType(), Trace: entry.Trace, SpanID: entry.SpanId,
			TextPayload: m["textPayload"], JSONPayload: m["jsonPayload"], ProtoPayload: m["protoPayload"],
			Labels: m["labels"], ResourceLabels: entry.GetResource().GetLabels(),
		}
		rows = append(rows, row)
	}
	return rows
}
