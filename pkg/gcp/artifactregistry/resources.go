package artifactregistry

// Rules and attachments: repository resources the API stores and serves.
// Neither changes what the registry serves: a rule's condition isn't
// evaluated, and an attachment is a record about its target.

import (
	"context"
	"database/sql"
	"sort"
	"strings"

	"cloud.google.com/go/artifactregistry/apiv1/artifactregistrypb"
	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/6cclab/stackyard/pkg/gcp/rest"
)

// resourceLocked loads a rule or attachment by full name.
func (s *Service) resourceLocked(table, name, kind string, into proto.Message) (*sql.DB, repoName, string, error) {
	n, id, err := splitUnder(name, kind)
	if err != nil {
		return nil, n, "", err
	}
	db, _, err := s.repoLocked(n.String())
	if err != nil {
		return nil, n, "", err
	}
	var spec string
	if err := db.QueryRow(`SELECT spec FROM `+table+` WHERE repo = ? AND id = ?`, n.String(), id).Scan(&spec); err != nil {
		return nil, n, id, status.Errorf(codes.NotFound, "%s %q not found.", map[string]string{"rules": "Rule", "attachments": "Attachment"}[kind], name)
	}
	return db, n, id, protojson.Unmarshal([]byte(spec), into)
}

func saveResource(db *sql.DB, table, repo, id string, m proto.Message) error {
	data, err := protojson.Marshal(m)
	if err != nil {
		return err
	}
	_, err = db.Exec(`INSERT INTO `+table+` (repo, id, spec) VALUES (?, ?, ?) ON CONFLICT (repo, id) DO UPDATE SET spec = excluded.spec`, repo, id, string(data))
	return err
}

// listResources returns the ids of a repository's rules or attachments, and
// reads each into a message made by mk.
func listResources(db *sql.DB, table, repo string, mk func() proto.Message) (ids []string, byID map[string]proto.Message, err error) {
	rows, err := db.Query(`SELECT id, spec FROM `+table+` WHERE repo = ? ORDER BY id`, repo)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	byID = map[string]proto.Message{}
	for rows.Next() {
		var id, spec string
		if err := rows.Scan(&id, &spec); err != nil {
			return nil, nil, err
		}
		m := mk()
		if err := protojson.Unmarshal([]byte(spec), m); err != nil {
			return nil, nil, err
		}
		ids = append(ids, id)
		byID[id] = m
	}
	return ids, byID, rows.Err()
}

func resourceID(kind, id string) error {
	if !repoIDPattern.MatchString(id) {
		return status.Errorf(codes.InvalidArgument, "Invalid %s ID %q: use lowercase letters, digits and hyphens, starting with a letter.", kind, id)
	}
	return nil
}

// ---- Rules ----

func (s *Service) CreateRule(_ context.Context, r *artifactregistrypb.CreateRuleRequest) (*artifactregistrypb.Rule, error) {
	if err := resourceID("rule", r.GetRuleId()); err != nil {
		return nil, err
	}
	rule := proto.Clone(r.GetRule()).(*artifactregistrypb.Rule)
	if rule == nil {
		rule = &artifactregistrypb.Rule{}
	}
	if rule.Action == artifactregistrypb.Rule_ACTION_UNSPECIFIED {
		return nil, status.Error(codes.InvalidArgument, "The rule needs an action: ALLOW or DENY.")
	}
	if rule.Operation == artifactregistrypb.Rule_OPERATION_UNSPECIFIED {
		rule.Operation = artifactregistrypb.Rule_DOWNLOAD
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, repo, err := s.repoLocked(r.GetParent())
	if err != nil {
		return nil, err
	}
	rule.Name = repo.Name + "/rules/" + r.GetRuleId()
	var have int
	db.QueryRow(`SELECT COUNT(*) FROM ar_rules WHERE repo = ? AND id = ?`, repo.Name, r.GetRuleId()).Scan(&have)
	if have > 0 {
		return nil, status.Errorf(codes.AlreadyExists, "Rule %q already exists.", rule.Name)
	}
	return rule, saveResource(db, "ar_rules", repo.Name, r.GetRuleId(), rule)
}

func (s *Service) GetRule(_ context.Context, r *artifactregistrypb.GetRuleRequest) (*artifactregistrypb.Rule, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rule := &artifactregistrypb.Rule{}
	_, _, _, err := s.resourceLocked("ar_rules", r.GetName(), "rules", rule)
	return rule, err
}

func (s *Service) ListRules(_ context.Context, r *artifactregistrypb.ListRulesRequest) (*artifactregistrypb.ListRulesResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, repo, err := s.repoLocked(r.GetParent())
	if err != nil {
		return nil, err
	}
	ids, byID, err := listResources(db, "ar_rules", repo.Name, func() proto.Message { return &artifactregistrypb.Rule{} })
	if err != nil {
		return nil, err
	}
	pg, next := page(ids, r.GetPageSize(), r.GetPageToken())
	out := &artifactregistrypb.ListRulesResponse{NextPageToken: next}
	for _, id := range pg {
		out.Rules = append(out.Rules, byID[id].(*artifactregistrypb.Rule))
	}
	return out, nil
}

func (s *Service) UpdateRule(_ context.Context, r *artifactregistrypb.UpdateRuleRequest) (*artifactregistrypb.Rule, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur := &artifactregistrypb.Rule{}
	db, n, id, err := s.resourceLocked("ar_rules", r.GetRule().GetName(), "rules", cur)
	if err != nil {
		return nil, err
	}
	paths := r.GetUpdateMask().GetPaths()
	if len(paths) == 0 {
		paths = []string{"action", "operation", "condition", "package_id"}
	}
	if err := rest.ApplyMask(cur, r.GetRule(), paths, "name"); err != nil {
		return nil, err
	}
	if cur.Action == artifactregistrypb.Rule_ACTION_UNSPECIFIED {
		return nil, status.Error(codes.InvalidArgument, "The rule needs an action: ALLOW or DENY.")
	}
	return cur, saveResource(db, "ar_rules", n.String(), id, cur)
}

func (s *Service) DeleteRule(_ context.Context, r *artifactregistrypb.DeleteRuleRequest) (*emptypb.Empty, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, n, id, err := s.resourceLocked("ar_rules", r.GetName(), "rules", &artifactregistrypb.Rule{})
	if err != nil {
		return nil, err
	}
	_, err = db.Exec(`DELETE FROM ar_rules WHERE repo = ? AND id = ?`, n.String(), id)
	return &emptypb.Empty{}, err
}

// ---- Attachments ----

func (s *Service) CreateAttachment(_ context.Context, r *artifactregistrypb.CreateAttachmentRequest) (*longrunningpb.Operation, error) {
	if err := resourceID("attachment", r.GetAttachmentId()); err != nil {
		return nil, err
	}
	att := proto.Clone(r.GetAttachment()).(*artifactregistrypb.Attachment)
	if att == nil || att.Target == "" {
		return nil, status.Error(codes.InvalidArgument, "The attachment needs a target: the version, package or repository it's about.")
	}
	if len(att.Files) == 0 {
		return nil, status.Error(codes.InvalidArgument, "The attachment needs at least one file.")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, repo, err := s.repoLocked(r.GetParent())
	if err != nil {
		return nil, err
	}
	n, _ := parseRepo(repo.Name)
	if !strings.HasPrefix(att.Target, repo.Name) {
		return nil, status.Errorf(codes.InvalidArgument, "The target %q isn't in %s.", att.Target, repo.Name)
	}
	var have int
	db.QueryRow(`SELECT COUNT(*) FROM ar_attachments WHERE repo = ? AND id = ?`, repo.Name, r.GetAttachmentId()).Scan(&have)
	if have > 0 {
		return nil, status.Errorf(codes.AlreadyExists, "Attachment %q already exists.", repo.Name+"/attachments/"+r.GetAttachmentId())
	}
	att.Name = repo.Name + "/attachments/" + r.GetAttachmentId()
	now := timestamppb.New(s.now())
	att.CreateTime, att.UpdateTime = now, now
	if err := saveResource(db, "ar_attachments", repo.Name, r.GetAttachmentId(), att); err != nil {
		return nil, err
	}
	return s.operationLocked(db, n.Project, n.Location, att)
}

func (s *Service) GetAttachment(_ context.Context, r *artifactregistrypb.GetAttachmentRequest) (*artifactregistrypb.Attachment, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	att := &artifactregistrypb.Attachment{}
	_, _, _, err := s.resourceLocked("ar_attachments", r.GetName(), "attachments", att)
	return att, err
}

func (s *Service) ListAttachments(_ context.Context, r *artifactregistrypb.ListAttachmentsRequest) (*artifactregistrypb.ListAttachmentsResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, repo, err := s.repoLocked(r.GetParent())
	if err != nil {
		return nil, err
	}
	ids, byID, err := listResources(db, "ar_attachments", repo.Name, func() proto.Message { return &artifactregistrypb.Attachment{} })
	if err != nil {
		return nil, err
	}
	target, typ, ns := filterValue(r.GetFilter(), "target"), filterValue(r.GetFilter(), "type"), filterValue(r.GetFilter(), "attachment_namespace")
	var keep []string
	for _, id := range ids {
		a := byID[id].(*artifactregistrypb.Attachment)
		if (target == "" || a.Target == target) && (typ == "" || a.Type == typ) && (ns == "" || a.AttachmentNamespace == ns) {
			keep = append(keep, id)
		}
	}
	sort.Strings(keep)
	pg, next := page(keep, r.GetPageSize(), r.GetPageToken())
	out := &artifactregistrypb.ListAttachmentsResponse{NextPageToken: next}
	for _, id := range pg {
		out.Attachments = append(out.Attachments, byID[id].(*artifactregistrypb.Attachment))
	}
	return out, nil
}

func (s *Service) DeleteAttachment(_ context.Context, r *artifactregistrypb.DeleteAttachmentRequest) (*longrunningpb.Operation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, n, id, err := s.resourceLocked("ar_attachments", r.GetName(), "attachments", &artifactregistrypb.Attachment{})
	if err != nil {
		return nil, err
	}
	if _, err := db.Exec(`DELETE FROM ar_attachments WHERE repo = ? AND id = ?`, n.String(), id); err != nil {
		return nil, err
	}
	return s.operationLocked(db, n.Project, n.Location, &emptypb.Empty{})
}
