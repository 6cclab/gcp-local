package logging

import (
	"context"
	"strings"

	"cloud.google.com/go/logging/apiv2/loggingpb"
	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"google.golang.org/genproto/googleapis/api/metric"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"local-stack/pkg/localstack"
	"local-stack/pkg/rest"
)

// ---- Sinks ----

func sinkKey(project, id string) string { return "projects/" + project + "/sinks/" + id }

// checkSink validates a sink and fills its writer identity.
func (s *Service) checkSinkLocked(project string, sink *loggingpb.LogSink) error {
	d, err := parseDestination(sink.Destination)
	if err != nil {
		return err
	}
	if _, err := s.parsedLocked(sink.Filter); err != nil {
		return err
	}
	for _, x := range sink.Exclusions {
		if x.Name == "" || x.Filter == "" {
			return status.Error(codes.InvalidArgument, "Each of a sink's exclusions needs a name and a filter.")
		}
		if _, err := s.parsedLocked(x.Filter); err != nil {
			return err
		}
	}
	sink.WriterIdentity = writerIdentity(project, d)
	return nil
}

func (s *Service) CreateSink(_ context.Context, r *loggingpb.CreateSinkRequest) (*loggingpb.LogSink, error) {
	project, err := parseProject(r.Parent)
	if err != nil {
		return nil, err
	}
	sink := proto.Clone(r.GetSink()).(*loggingpb.LogSink)
	if sink == nil || !sinkIDPattern.MatchString(sink.Name) {
		return nil, status.Errorf(codes.InvalidArgument, "Invalid sink name %q: use letters, digits, _, - and ., up to 100 characters.", sink.GetName())
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if ok, err := s.getLocked(project, kindSink, sinkKey(project, sink.Name), &loggingpb.LogSink{}); err != nil || ok {
		if err != nil {
			return nil, err
		}
		return nil, status.Errorf(codes.AlreadyExists, "Sink %s already exists.", sink.Name)
	}
	if err := s.checkSinkLocked(project, sink); err != nil {
		return nil, err
	}
	now := timestamppb.New(s.opts.Now())
	sink.CreateTime, sink.UpdateTime = now, now
	for _, x := range sink.Exclusions {
		x.CreateTime, x.UpdateTime = now, now
	}
	return sink, s.putLocked(project, kindSink, sinkKey(project, sink.Name), sink)
}

func (s *Service) GetSink(_ context.Context, r *loggingpb.GetSinkRequest) (*loggingpb.LogSink, error) {
	project, id, err := parseChild(r.SinkName, "sinks", sinkIDPattern)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	sink := &loggingpb.LogSink{}
	ok, err := s.getLocked(project, kindSink, sinkKey(project, id), sink)
	if err == nil && !ok {
		err = status.Errorf(codes.NotFound, "Sink %s not found.", id)
	}
	return sink, err
}

func (s *Service) ListSinks(_ context.Context, r *loggingpb.ListSinksRequest) (*loggingpb.ListSinksResponse, error) {
	project, err := parseProject(r.Parent)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	sinks, err := listLocked(s, project, kindSink, "projects/"+project+"/sinks/", func() *loggingpb.LogSink { return &loggingpb.LogSink{} })
	return &loggingpb.ListSinksResponse{Sinks: sinks}, err
}

// sinkFields are what an update without a mask replaces, as Cloud Logging
// does.
var sinkFields = []string{"destination", "filter", "description", "disabled", "exclusions", "include_children", "output_version_format", "bigquery_options"}

func (s *Service) UpdateSink(_ context.Context, r *loggingpb.UpdateSinkRequest) (*loggingpb.LogSink, error) {
	project, id, err := parseChild(r.SinkName, "sinks", sinkIDPattern)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cur := &loggingpb.LogSink{}
	ok, err := s.getLocked(project, kindSink, sinkKey(project, id), cur)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, status.Errorf(codes.NotFound, "Sink %s not found.", id)
	}
	if id == requiredID {
		return nil, status.Error(codes.FailedPrecondition, "The _Required sink can't be changed.")
	}
	paths := r.GetUpdateMask().GetPaths()
	if len(paths) == 0 {
		paths = sinkFields
	}
	upd := proto.Clone(cur).(*loggingpb.LogSink)
	in := proto.Clone(r.GetSink()).(*loggingpb.LogSink)
	if in == nil {
		in = &loggingpb.LogSink{}
	}
	in.Name = cur.Name
	if err := rest.ApplyMask(upd, in, paths, "name", "writer_identity", "create_time", "update_time"); err != nil {
		return nil, err
	}
	if id == defaultID && upd.Destination != cur.Destination {
		return nil, status.Error(codes.FailedPrecondition, "The _Default sink's destination can't be changed.")
	}
	if err := s.checkSinkLocked(project, upd); err != nil {
		return nil, err
	}
	upd.UpdateTime = timestamppb.New(s.opts.Now())
	return upd, s.putLocked(project, kindSink, sinkKey(project, id), upd)
}

func (s *Service) DeleteSink(_ context.Context, r *loggingpb.DeleteSinkRequest) (*emptypb.Empty, error) {
	project, id, err := parseChild(r.SinkName, "sinks", sinkIDPattern)
	if err != nil {
		return nil, err
	}
	if id == defaultID || id == requiredID {
		return nil, status.Errorf(codes.FailedPrecondition, "The %s sink can't be deleted; disable it instead.", id)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if ok, err := s.getLocked(project, kindSink, sinkKey(project, id), &loggingpb.LogSink{}); err != nil || !ok {
		if err != nil {
			return nil, err
		}
		return nil, status.Errorf(codes.NotFound, "Sink %s not found.", id)
	}
	return &emptypb.Empty{}, s.deleteLocked(project, kindSink, sinkKey(project, id))
}

// ---- Exclusions ----

func exclusionKey(project, id string) string { return "projects/" + project + "/exclusions/" + id }

func (s *Service) CreateExclusion(_ context.Context, r *loggingpb.CreateExclusionRequest) (*loggingpb.LogExclusion, error) {
	project, err := parseProject(r.Parent)
	if err != nil {
		return nil, err
	}
	x := proto.Clone(r.GetExclusion()).(*loggingpb.LogExclusion)
	if x == nil || !sinkIDPattern.MatchString(x.Name) {
		return nil, status.Errorf(codes.InvalidArgument, "Invalid exclusion name %q.", x.GetName())
	}
	if x.Filter == "" {
		return nil, status.Error(codes.InvalidArgument, "An exclusion needs a filter.")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.parsedLocked(x.Filter); err != nil {
		return nil, err
	}
	if ok, err := s.getLocked(project, kindExclusion, exclusionKey(project, x.Name), &loggingpb.LogExclusion{}); err != nil || ok {
		if err != nil {
			return nil, err
		}
		return nil, status.Errorf(codes.AlreadyExists, "Exclusion %s already exists.", x.Name)
	}
	now := timestamppb.New(s.opts.Now())
	x.CreateTime, x.UpdateTime = now, now
	return x, s.putLocked(project, kindExclusion, exclusionKey(project, x.Name), x)
}

func (s *Service) GetExclusion(_ context.Context, r *loggingpb.GetExclusionRequest) (*loggingpb.LogExclusion, error) {
	project, id, err := parseChild(r.Name, "exclusions", sinkIDPattern)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	x := &loggingpb.LogExclusion{}
	ok, err := s.getLocked(project, kindExclusion, exclusionKey(project, id), x)
	if err == nil && !ok {
		err = status.Errorf(codes.NotFound, "Exclusion %s not found.", id)
	}
	return x, err
}

func (s *Service) ListExclusions(_ context.Context, r *loggingpb.ListExclusionsRequest) (*loggingpb.ListExclusionsResponse, error) {
	project, err := parseProject(r.Parent)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	xs, err := listLocked(s, project, kindExclusion, "projects/"+project+"/exclusions/", func() *loggingpb.LogExclusion { return &loggingpb.LogExclusion{} })
	return &loggingpb.ListExclusionsResponse{Exclusions: xs}, err
}

func (s *Service) UpdateExclusion(_ context.Context, r *loggingpb.UpdateExclusionRequest) (*loggingpb.LogExclusion, error) {
	project, id, err := parseChild(r.Name, "exclusions", sinkIDPattern)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cur := &loggingpb.LogExclusion{}
	ok, err := s.getLocked(project, kindExclusion, exclusionKey(project, id), cur)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, status.Errorf(codes.NotFound, "Exclusion %s not found.", id)
	}
	if len(r.GetUpdateMask().GetPaths()) == 0 {
		return nil, status.Error(codes.InvalidArgument, "Name the fields to change in update_mask.")
	}
	upd := proto.Clone(cur).(*loggingpb.LogExclusion)
	if err := rest.ApplyMask(upd, r.GetExclusion(), r.GetUpdateMask().GetPaths(), "name", "create_time", "update_time"); err != nil {
		return nil, err
	}
	if _, err := s.parsedLocked(upd.Filter); err != nil || upd.Filter == "" {
		if err == nil {
			err = status.Error(codes.InvalidArgument, "An exclusion needs a filter.")
		}
		return nil, err
	}
	upd.UpdateTime = timestamppb.New(s.opts.Now())
	return upd, s.putLocked(project, kindExclusion, exclusionKey(project, id), upd)
}

func (s *Service) DeleteExclusion(_ context.Context, r *loggingpb.DeleteExclusionRequest) (*emptypb.Empty, error) {
	project, id, err := parseChild(r.Name, "exclusions", sinkIDPattern)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if ok, err := s.getLocked(project, kindExclusion, exclusionKey(project, id), &loggingpb.LogExclusion{}); err != nil || !ok {
		if err != nil {
			return nil, err
		}
		return nil, status.Errorf(codes.NotFound, "Exclusion %s not found.", id)
	}
	return &emptypb.Empty{}, s.deleteLocked(project, kindExclusion, exclusionKey(project, id))
}

// ---- Buckets ----

func (s *Service) createBucketLocked(r *loggingpb.CreateBucketRequest) (*loggingpb.LogBucket, error) {
	project, location, err := parseLocationParent(r.Parent)
	if err != nil {
		return nil, err
	}
	if !bucketIDPattern.MatchString(r.BucketId) || strings.HasPrefix(r.BucketId, "_") {
		return nil, status.Errorf(codes.InvalidArgument, "Invalid bucket ID %q: use letters, digits, _ and -, up to 100 characters, not starting with _.", r.BucketId)
	}
	name := bucketName(project, location, r.BucketId)
	if ok, err := s.getLocked(project, kindBucket, name, &loggingpb.LogBucket{}); err != nil || ok {
		if err != nil {
			return nil, err
		}
		return nil, status.Errorf(codes.AlreadyExists, "Bucket %s already exists.", r.BucketId)
	}
	b := proto.Clone(r.GetBucket()).(*loggingpb.LogBucket)
	if b == nil {
		b = &loggingpb.LogBucket{}
	}
	if b.RetentionDays == 0 {
		b.RetentionDays = 30
	}
	if b.RetentionDays < 1 || b.RetentionDays > 3650 {
		return nil, status.Error(codes.InvalidArgument, "retention_days must be between 1 and 3650.")
	}
	now := timestamppb.New(s.opts.Now())
	b.Name, b.LifecycleState, b.CreateTime, b.UpdateTime = name, loggingpb.LifecycleState_ACTIVE, now, now
	return b, s.putLocked(project, kindBucket, name, b)
}

func (s *Service) CreateBucket(_ context.Context, r *loggingpb.CreateBucketRequest) (*loggingpb.LogBucket, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.createBucketLocked(r)
}

func (s *Service) CreateBucketAsync(_ context.Context, r *loggingpb.CreateBucketRequest) (*longrunningpb.Operation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, err := s.createBucketLocked(r)
	if err != nil {
		return nil, err
	}
	return s.doneLocked(b.Name, b)
}

// doneLocked records a finished operation for a bucket.
func (s *Service) doneLocked(bucket string, res proto.Message) (*longrunningpb.Operation, error) {
	project, location, _, _ := parseBucketName(bucket)
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	md, _ := anypb.New(&loggingpb.BucketMetadata{StartTime: timestamppb.New(s.opts.Now()), EndTime: timestamppb.New(s.opts.Now()),
		State: loggingpb.OperationState_OPERATION_STATE_SUCCEEDED})
	op := &longrunningpb.Operation{Name: "projects/" + project + "/locations/" + location + "/operations/" + randomID(), Metadata: md}
	if err := s.SaveLocked(db, op); err != nil {
		return nil, err
	}
	return op, s.FinishLocked(db, op, res, nil)
}

func (s *Service) GetBucket(_ context.Context, r *loggingpb.GetBucketRequest) (*loggingpb.LogBucket, error) {
	project, _, id, err := parseBucketName(r.Name)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	b := &loggingpb.LogBucket{}
	ok, err := s.getLocked(project, kindBucket, r.Name, b)
	if err == nil && !ok {
		err = status.Errorf(codes.NotFound, "Bucket %s not found.", id)
	}
	return b, err
}

func (s *Service) ListBuckets(_ context.Context, r *loggingpb.ListBucketsRequest) (*loggingpb.ListBucketsResponse, error) {
	parent := r.Parent
	project, location, err := parseLocationParent(strings.Replace(parent, "/locations/-", "/locations/global", 1))
	if err != nil {
		return nil, err
	}
	prefix := "projects/" + project + "/locations/" + location + "/buckets/"
	if strings.HasSuffix(parent, "/locations/-") {
		prefix = "projects/" + project + "/locations/"
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	bs, err := listLocked(s, project, kindBucket, prefix, func() *loggingpb.LogBucket { return &loggingpb.LogBucket{} })
	return &loggingpb.ListBucketsResponse{Buckets: bs}, err
}

func (s *Service) updateBucketLocked(r *loggingpb.UpdateBucketRequest) (*loggingpb.LogBucket, error) {
	project, _, id, err := parseBucketName(r.Name)
	if err != nil {
		return nil, err
	}
	cur := &loggingpb.LogBucket{}
	ok, err := s.getLocked(project, kindBucket, r.Name, cur)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, status.Errorf(codes.NotFound, "Bucket %s not found.", id)
	}
	if id == requiredID {
		return nil, status.Error(codes.FailedPrecondition, "The _Required bucket can't be changed.")
	}
	if len(r.GetUpdateMask().GetPaths()) == 0 {
		return nil, status.Error(codes.InvalidArgument, "Name the fields to change in update_mask.")
	}
	upd := proto.Clone(cur).(*loggingpb.LogBucket)
	if err := rest.ApplyMask(upd, r.GetBucket(), r.GetUpdateMask().GetPaths(), "name", "create_time", "update_time", "lifecycle_state"); err != nil {
		return nil, err
	}
	if cur.Locked && (!upd.Locked || upd.RetentionDays < cur.RetentionDays) {
		return nil, status.Errorf(codes.FailedPrecondition, "Bucket %s is locked: it can't be unlocked, and its retention can only grow.", id)
	}
	if upd.RetentionDays < 1 || upd.RetentionDays > 3650 {
		return nil, status.Error(codes.InvalidArgument, "retention_days must be between 1 and 3650.")
	}
	upd.UpdateTime = timestamppb.New(s.opts.Now())
	return upd, s.putLocked(project, kindBucket, r.Name, upd)
}

func (s *Service) UpdateBucket(_ context.Context, r *loggingpb.UpdateBucketRequest) (*loggingpb.LogBucket, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.updateBucketLocked(r)
}

func (s *Service) UpdateBucketAsync(_ context.Context, r *loggingpb.UpdateBucketRequest) (*longrunningpb.Operation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, err := s.updateBucketLocked(r)
	if err != nil {
		return nil, err
	}
	return s.doneLocked(b.Name, b)
}

// DeleteBucket removes a bucket, its views and its entries at once. (Cloud
// Logging keeps a deleted bucket for 7 days, and its name for longer.)
func (s *Service) DeleteBucket(_ context.Context, r *loggingpb.DeleteBucketRequest) (*emptypb.Empty, error) {
	project, _, id, err := parseBucketName(r.Name)
	if err != nil {
		return nil, err
	}
	if strings.HasPrefix(id, "_") {
		return nil, status.Errorf(codes.FailedPrecondition, "The %s bucket can't be deleted.", id)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if ok, err := s.getLocked(project, kindBucket, r.Name, &loggingpb.LogBucket{}); err != nil || !ok {
		if err != nil {
			return nil, err
		}
		return nil, status.Errorf(codes.NotFound, "Bucket %s not found.", id)
	}
	b := &loggingpb.LogBucket{}
	s.getLocked(project, kindBucket, r.Name, b)
	if b.Locked {
		return nil, status.Errorf(codes.FailedPrecondition, "Bucket %s is locked and can't be deleted.", id)
	}
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	if _, err := db.Exec(`DELETE FROM logging_config WHERE (kind = ? AND name = ?) OR (kind = ? AND name >= ? AND name < ?)`,
		kindBucket, r.Name, kindView, r.Name+"/views/", r.Name+"/views/\xff"); err != nil {
		return nil, err
	}
	_, err = db.Exec(`DELETE FROM logging_entries WHERE bucket = ?`, r.Name)
	return &emptypb.Empty{}, err
}

func (s *Service) UndeleteBucket(context.Context, *loggingpb.UndeleteBucketRequest) (*emptypb.Empty, error) {
	return nil, status.Error(codes.FailedPrecondition, "local-stack deletes log buckets at once, so there's nothing to undelete.")
}

// ---- Views ----

func (s *Service) parseViewLocked(name string) (project, bucket, id string, err error) {
	i := strings.Index(name, "/views/")
	if i < 0 {
		return "", "", "", status.Errorf(codes.InvalidArgument, "Invalid view name %q.", name)
	}
	project, _, _, err = parseBucketName(name[:i])
	if err != nil {
		return "", "", "", err
	}
	id = name[i+len("/views/"):]
	if !bucketIDPattern.MatchString(id) {
		return "", "", "", status.Errorf(codes.InvalidArgument, "Invalid view ID %q.", id)
	}
	return project, name[:i], id, nil
}

func (s *Service) CreateView(_ context.Context, r *loggingpb.CreateViewRequest) (*loggingpb.LogView, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	project, bucket, id, err := s.parseViewLocked(r.Parent + "/views/" + r.ViewId)
	if err != nil {
		return nil, err
	}
	if strings.HasPrefix(id, "_") {
		return nil, status.Errorf(codes.InvalidArgument, "Invalid view ID %q: it can't start with _.", id)
	}
	if ok, err := s.getLocked(project, kindBucket, bucket, &loggingpb.LogBucket{}); err != nil || !ok {
		if err != nil {
			return nil, err
		}
		return nil, status.Errorf(codes.NotFound, "Bucket %s not found.", bucket)
	}
	name := bucket + "/views/" + id
	if ok, _ := s.getLocked(project, kindView, name, &loggingpb.LogView{}); ok {
		return nil, status.Errorf(codes.AlreadyExists, "View %s already exists.", id)
	}
	v := proto.Clone(r.GetView()).(*loggingpb.LogView)
	if v == nil {
		v = &loggingpb.LogView{}
	}
	if _, err := s.parsedLocked(v.Filter); err != nil {
		return nil, err
	}
	now := timestamppb.New(s.opts.Now())
	v.Name, v.CreateTime, v.UpdateTime = name, now, now
	return v, s.putLocked(project, kindView, name, v)
}

func (s *Service) GetView(_ context.Context, r *loggingpb.GetViewRequest) (*loggingpb.LogView, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	project, _, id, err := s.parseViewLocked(r.Name)
	if err != nil {
		return nil, err
	}
	v := &loggingpb.LogView{}
	ok, err := s.getLocked(project, kindView, r.Name, v)
	if err == nil && !ok {
		err = status.Errorf(codes.NotFound, "View %s not found.", id)
	}
	return v, err
}

func (s *Service) ListViews(_ context.Context, r *loggingpb.ListViewsRequest) (*loggingpb.ListViewsResponse, error) {
	project, _, _, err := parseBucketName(r.Parent)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	vs, err := listLocked(s, project, kindView, r.Parent+"/views/", func() *loggingpb.LogView { return &loggingpb.LogView{} })
	return &loggingpb.ListViewsResponse{Views: vs}, err
}

func (s *Service) UpdateView(_ context.Context, r *loggingpb.UpdateViewRequest) (*loggingpb.LogView, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	project, _, id, err := s.parseViewLocked(r.Name)
	if err != nil {
		return nil, err
	}
	if strings.HasPrefix(id, "_") {
		return nil, status.Errorf(codes.FailedPrecondition, "The %s view can't be changed.", id)
	}
	cur := &loggingpb.LogView{}
	ok, err := s.getLocked(project, kindView, r.Name, cur)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, status.Errorf(codes.NotFound, "View %s not found.", id)
	}
	paths := r.GetUpdateMask().GetPaths()
	if len(paths) == 0 {
		paths = []string{"description", "filter"}
	}
	upd := proto.Clone(cur).(*loggingpb.LogView)
	if err := rest.ApplyMask(upd, r.GetView(), paths, "name", "create_time", "update_time"); err != nil {
		return nil, err
	}
	if _, err := s.parsedLocked(upd.Filter); err != nil {
		return nil, err
	}
	upd.UpdateTime = timestamppb.New(s.opts.Now())
	return upd, s.putLocked(project, kindView, r.Name, upd)
}

func (s *Service) DeleteView(_ context.Context, r *loggingpb.DeleteViewRequest) (*emptypb.Empty, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	project, _, id, err := s.parseViewLocked(r.Name)
	if err != nil {
		return nil, err
	}
	if strings.HasPrefix(id, "_") {
		return nil, status.Errorf(codes.FailedPrecondition, "The %s view can't be deleted.", id)
	}
	if ok, err := s.getLocked(project, kindView, r.Name, &loggingpb.LogView{}); err != nil || !ok {
		if err != nil {
			return nil, err
		}
		return nil, status.Errorf(codes.NotFound, "View %s not found.", id)
	}
	return &emptypb.Empty{}, s.deleteLocked(project, kindView, r.Name)
}

// ---- Settings ----

func (s *Service) GetSettings(_ context.Context, r *loggingpb.GetSettingsRequest) (*loggingpb.Settings, error) {
	project, err := parseProject(strings.TrimSuffix(r.Name, "/settings"))
	if err != nil {
		return nil, err
	}
	return &loggingpb.Settings{Name: "projects/" + project + "/settings",
		KmsServiceAccountId: "service-" + localstack.ProjectNumber(project) + "@gcp-sa-logging.iam.gserviceaccount.com"}, nil
}

func (s *Service) GetCmekSettings(_ context.Context, r *loggingpb.GetCmekSettingsRequest) (*loggingpb.CmekSettings, error) {
	project, err := parseProject(strings.TrimSuffix(r.Name, "/cmekSettings"))
	if err != nil {
		return nil, err
	}
	return &loggingpb.CmekSettings{Name: "projects/" + project + "/cmekSettings",
		ServiceAccountId: "service-" + localstack.ProjectNumber(project) + "@gcp-sa-logging.iam.gserviceaccount.com"}, nil
}

// ---- Log-based metrics ----

func metricKey(project, name string) string { return "projects/" + project + "/metrics/" + name }

// fillMetric fills a metric's descriptor as Cloud Logging does: a counter
// unless it extracts values, which makes it a distribution.
func fillMetric(project string, m *loggingpb.LogMetric) {
	if m.MetricDescriptor == nil {
		m.MetricDescriptor = &metric.MetricDescriptor{}
	}
	d := m.MetricDescriptor
	d.Type = "logging.googleapis.com/user/" + m.Name
	d.Name = "projects/" + project + "/metricDescriptors/" + d.Type
	if d.MetricKind == metric.MetricDescriptor_METRIC_KIND_UNSPECIFIED {
		d.MetricKind = metric.MetricDescriptor_DELTA
	}
	if d.ValueType == metric.MetricDescriptor_VALUE_TYPE_UNSPECIFIED {
		d.ValueType = metric.MetricDescriptor_INT64
		if m.ValueExtractor != "" {
			d.ValueType = metric.MetricDescriptor_DISTRIBUTION
		}
	}
	if d.Unit == "" {
		d.Unit = "1"
	}
	if d.Description == "" {
		d.Description = m.Description
	}
	m.Version = loggingpb.LogMetric_V2
}

func (s *Service) checkMetricLocked(m *loggingpb.LogMetric) error {
	if m.Filter == "" {
		return status.Error(codes.InvalidArgument, "A log-based metric needs a filter.")
	}
	if _, err := s.parsedLocked(m.Filter); err != nil {
		return err
	}
	if m.ValueExtractor != "" && m.GetMetricDescriptor().GetValueType() != metric.MetricDescriptor_VALUE_TYPE_UNSPECIFIED &&
		m.GetMetricDescriptor().GetValueType() != metric.MetricDescriptor_DISTRIBUTION {
		return status.Error(codes.InvalidArgument, "A metric with a value_extractor must be a DISTRIBUTION.")
	}
	if m.ValueExtractor != "" && m.BucketOptions == nil {
		return status.Error(codes.InvalidArgument, "A distribution metric needs bucket_options.")
	}
	return checkExtractors(m)
}

func (s *Service) CreateLogMetric(_ context.Context, r *loggingpb.CreateLogMetricRequest) (*loggingpb.LogMetric, error) {
	project, err := parseProject(r.Parent)
	if err != nil {
		return nil, err
	}
	m := proto.Clone(r.GetMetric()).(*loggingpb.LogMetric)
	if m == nil || !metricPattern.MatchString(m.Name) {
		return nil, status.Errorf(codes.InvalidArgument, "Invalid metric name %q.", m.GetName())
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if ok, err := s.getLocked(project, kindMetric, metricKey(project, m.Name), &loggingpb.LogMetric{}); err != nil || ok {
		if err != nil {
			return nil, err
		}
		return nil, status.Errorf(codes.AlreadyExists, "Metric %s already exists.", m.Name)
	}
	if err := s.checkMetricLocked(m); err != nil {
		return nil, err
	}
	fillMetric(project, m)
	now := timestamppb.New(s.opts.Now())
	m.CreateTime, m.UpdateTime = now, now
	return m, s.putLocked(project, kindMetric, metricKey(project, m.Name), m)
}

func (s *Service) GetLogMetric(_ context.Context, r *loggingpb.GetLogMetricRequest) (*loggingpb.LogMetric, error) {
	project, name, err := parseChild(r.MetricName, "metrics", metricPattern)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	m := &loggingpb.LogMetric{}
	ok, err := s.getLocked(project, kindMetric, metricKey(project, name), m)
	if err == nil && !ok {
		err = status.Errorf(codes.NotFound, "Metric %s not found.", name)
	}
	return m, err
}

func (s *Service) ListLogMetrics(_ context.Context, r *loggingpb.ListLogMetricsRequest) (*loggingpb.ListLogMetricsResponse, error) {
	project, err := parseProject(r.Parent)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ms, err := listLocked(s, project, kindMetric, "projects/"+project+"/metrics/", func() *loggingpb.LogMetric { return &loggingpb.LogMetric{} })
	return &loggingpb.ListLogMetricsResponse{Metrics: ms}, err
}

// UpdateLogMetric replaces a metric, creating it if it doesn't exist, as
// Cloud Logging does.
func (s *Service) UpdateLogMetric(_ context.Context, r *loggingpb.UpdateLogMetricRequest) (*loggingpb.LogMetric, error) {
	project, name, err := parseChild(r.MetricName, "metrics", metricPattern)
	if err != nil {
		return nil, err
	}
	m := proto.Clone(r.GetMetric()).(*loggingpb.LogMetric)
	if m == nil {
		return nil, status.Error(codes.InvalidArgument, "The request has no metric.")
	}
	m.Name = name
	s.mu.Lock()
	defer s.mu.Unlock()
	cur := &loggingpb.LogMetric{}
	existed, err := s.getLocked(project, kindMetric, metricKey(project, name), cur)
	if err != nil {
		return nil, err
	}
	if err := s.checkMetricLocked(m); err != nil {
		return nil, err
	}
	fillMetric(project, m)
	now := timestamppb.New(s.opts.Now())
	m.CreateTime, m.UpdateTime = now, now
	if existed {
		m.CreateTime = cur.CreateTime
	}
	return m, s.putLocked(project, kindMetric, metricKey(project, name), m)
}

func (s *Service) DeleteLogMetric(_ context.Context, r *loggingpb.DeleteLogMetricRequest) (*emptypb.Empty, error) {
	project, name, err := parseChild(r.MetricName, "metrics", metricPattern)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if ok, err := s.getLocked(project, kindMetric, metricKey(project, name), &loggingpb.LogMetric{}); err != nil || !ok {
		if err != nil {
			return nil, err
		}
		return nil, status.Errorf(codes.NotFound, "Metric %s not found.", name)
	}
	return &emptypb.Empty{}, s.deleteLocked(project, kindMetric, metricKey(project, name))
}
