package monitoring

import (
	"context"
	"encoding/json"
	"regexp"
	"strings"
	"time"

	"cloud.google.com/go/monitoring/apiv3/v2/monitoringpb"
	"cloud.google.com/go/monitoring/dashboard/apiv1/dashboardpb"
	"google.golang.org/genproto/googleapis/api/label"
	"google.golang.org/genproto/googleapis/api/monitoredres"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/6cclab/stackyard/pkg/gcp/logging"
	"github.com/6cclab/stackyard/pkg/gcp/rest"
)

func (s *Service) record() *monitoringpb.MutationRecord {
	return &monitoringpb.MutationRecord{MutateTime: timestamppb.New(s.opts.Now()), MutatedBy: "gcp-local"}
}

func notFound(what, name string) error {
	return status.Errorf(codes.NotFound, "%s %s not found.", what, name)
}

// matchesList applies a list request's filter to a resource, through its
// JSON form (display_name, user_labels.team and so on).
func matchesList(filter string, m proto.Message) (bool, error) {
	f, err := logging.ParseFilter(filter)
	if err != nil {
		return false, status.Error(codes.InvalidArgument, err.Error())
	}
	b, _ := protojson.Marshal(m)
	var v map[string]any
	json.Unmarshal(b, &v)
	return f.Match(v), nil
}

func checkFilter(what, filter string) error {
	if _, err := logging.ParseFilter(filter); err != nil {
		return status.Errorf(codes.InvalidArgument, "%s: %s", what, err)
	}
	return nil
}

// ---- Alert policies ----

// checkPolicyLocked validates a policy and names its new conditions.
func (s *Service) checkPolicyLocked(project string, p *monitoringpb.AlertPolicy) error {
	if p.DisplayName == "" {
		return status.Error(codes.InvalidArgument, "An alert policy needs a display_name.")
	}
	if len(p.Conditions) == 0 {
		return status.Error(codes.InvalidArgument, "An alert policy needs at least one condition.")
	}
	if len(p.Conditions) > 1 && p.Combiner == monitoringpb.AlertPolicy_COMBINE_UNSPECIFIED {
		return status.Error(codes.InvalidArgument, "An alert policy with more than one condition needs a combiner (AND, OR or AND_WITH_MATCHING_RESOURCE).")
	}
	for _, c := range p.Conditions {
		if c.DisplayName == "" {
			return status.Error(codes.InvalidArgument, "Each condition needs a display_name.")
		}
		switch x := c.Condition.(type) {
		case *monitoringpb.AlertPolicy_Condition_ConditionThreshold:
			if x.ConditionThreshold.Filter == "" {
				return status.Errorf(codes.InvalidArgument, "Condition %q needs a filter.", c.DisplayName)
			}
			if _, err := parseSeriesFilter(x.ConditionThreshold.Filter); err != nil {
				return status.Errorf(codes.InvalidArgument, "Condition %s: %s", c.DisplayName, status0(err))
			}
			if x.ConditionThreshold.Comparison == monitoringpb.ComparisonType_COMPARISON_UNSPECIFIED {
				return status.Errorf(codes.InvalidArgument, "Condition %q needs a comparison.", c.DisplayName)
			}
		case *monitoringpb.AlertPolicy_Condition_ConditionAbsent:
			if err := checkFilter("Condition "+c.DisplayName, x.ConditionAbsent.Filter); err != nil {
				return err
			}
		case *monitoringpb.AlertPolicy_Condition_ConditionMatchedLog:
			if err := checkFilter("Condition "+c.DisplayName, x.ConditionMatchedLog.Filter); err != nil {
				return err
			}
			if p.GetAlertStrategy().GetNotificationRateLimit().GetPeriod() == nil {
				return status.Error(codes.InvalidArgument, "A policy with a log match condition needs alert_strategy.notification_rate_limit.")
			}
		case nil:
			return status.Errorf(codes.InvalidArgument, "Condition %q needs a type: a threshold, absence, log match, MQL or PromQL condition.", c.DisplayName)
		}
		if c.Name == "" {
			c.Name = p.Name + "/conditions/" + numericID()
		}
	}
	for _, ch := range p.NotificationChannels {
		cp, _, err := parseChild(ch, "notificationChannels")
		if err != nil {
			return err
		}
		if ok, err := s.getLocked(cp, kindChannel, ch, &monitoringpb.NotificationChannel{}); !ok || err != nil {
			if err == nil {
				err = status.Errorf(codes.InvalidArgument, "Notification channel %s doesn't exist.", ch)
			}
			return err
		}
	}
	if p.Enabled == nil {
		p.Enabled = wrapperspb.Bool(true)
	}
	return nil
}

func (s *Service) CreateAlertPolicy(_ context.Context, r *monitoringpb.CreateAlertPolicyRequest) (*monitoringpb.AlertPolicy, error) {
	project, err := parseProject(r.Name)
	if err != nil {
		return nil, err
	}
	p := proto.Clone(r.GetAlertPolicy()).(*monitoringpb.AlertPolicy)
	if p == nil {
		p = &monitoringpb.AlertPolicy{}
	}
	p.Name = r.Name + "/alertPolicies/" + numericID()
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.checkPolicyLocked(project, p); err != nil {
		return nil, err
	}
	p.CreationRecord, p.MutationRecord = s.record(), s.record()
	return p, s.putLocked(project, kindPolicy, p.Name, p)
}

func (s *Service) GetAlertPolicy(_ context.Context, r *monitoringpb.GetAlertPolicyRequest) (*monitoringpb.AlertPolicy, error) {
	project, _, err := parseChild(r.Name, "alertPolicies")
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p := &monitoringpb.AlertPolicy{}
	if ok, err := s.getLocked(project, kindPolicy, r.Name, p); !ok || err != nil {
		if err == nil {
			err = notFound("Alert policy", r.Name)
		}
		return nil, err
	}
	return p, nil
}

func (s *Service) ListAlertPolicies(_ context.Context, r *monitoringpb.ListAlertPoliciesRequest) (*monitoringpb.ListAlertPoliciesResponse, error) {
	project, err := parseProject(r.Name)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	all, err := listLocked(s, project, kindPolicy, r.Name+"/alertPolicies/", func() *monitoringpb.AlertPolicy { return &monitoringpb.AlertPolicy{} })
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	resp := &monitoringpb.ListAlertPoliciesResponse{}
	for _, p := range all {
		ok, err := matchesList(r.Filter, p)
		if err != nil {
			return nil, err
		}
		if ok {
			resp.AlertPolicies = append(resp.AlertPolicies, p)
		}
	}
	resp.TotalSize = int32(len(resp.AlertPolicies))
	return resp, nil
}

// UpdateAlertPolicy changes the fields in the mask, or replaces the policy
// without one.
func (s *Service) UpdateAlertPolicy(_ context.Context, r *monitoringpb.UpdateAlertPolicyRequest) (*monitoringpb.AlertPolicy, error) {
	in := r.GetAlertPolicy()
	project, _, err := parseChild(in.GetName(), "alertPolicies")
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cur := &monitoringpb.AlertPolicy{}
	if ok, err := s.getLocked(project, kindPolicy, in.Name, cur); !ok || err != nil {
		if err == nil {
			err = notFound("Alert policy", in.Name)
		}
		return nil, err
	}
	upd := proto.Clone(in).(*monitoringpb.AlertPolicy)
	if paths := r.GetUpdateMask().GetPaths(); len(paths) > 0 {
		upd = proto.Clone(cur).(*monitoringpb.AlertPolicy)
		if err := rest.ApplyMask(upd, in, paths, "name", "creation_record", "mutation_record"); err != nil {
			return nil, err
		}
	}
	if err := s.checkPolicyLocked(project, upd); err != nil {
		return nil, err
	}
	upd.CreationRecord, upd.MutationRecord = cur.CreationRecord, s.record()
	return upd, s.putLocked(project, kindPolicy, upd.Name, upd)
}

func (s *Service) DeleteAlertPolicy(_ context.Context, r *monitoringpb.DeleteAlertPolicyRequest) (*emptypb.Empty, error) {
	project, _, err := parseChild(r.Name, "alertPolicies")
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if ok, err := s.getLocked(project, kindPolicy, r.Name, &monitoringpb.AlertPolicy{}); !ok || err != nil {
		if err == nil {
			err = notFound("Alert policy", r.Name)
		}
		return nil, err
	}
	return &emptypb.Empty{}, s.deleteLocked(project, kindPolicy, r.Name)
}

// ---- Notification channels ----

// channelTypes are the channel types gcp-local knows, with their labels;
// the first label is required.
var channelTypes = []struct {
	typ, name string
	labels    []string
}{
	{"email", "Email", []string{"email_address"}},
	{"sms", "SMS", []string{"number"}},
	{"slack", "Slack", []string{"channel_name", "auth_token", "team", "url"}},
	{"pagerduty", "PagerDuty Services", []string{"service_key"}},
	{"webhook_tokenauth", "Webhooks", []string{"url"}},
	{"webhook_basicauth", "Basic Auth Webhooks", []string{"url", "username", "password"}},
	{"pubsub", "Pub/Sub", []string{"topic"}},
	{"google_chat", "Google Chat", []string{"space", "url"}},
}

func channelDescriptor(project string, i int) *monitoringpb.NotificationChannelDescriptor {
	c := channelTypes[i]
	d := &monitoringpb.NotificationChannelDescriptor{Name: "projects/" + project + "/notificationChannelDescriptors/" + c.typ, Type: c.typ, DisplayName: c.name}
	for _, l := range c.labels {
		d.Labels = append(d.Labels, &label.LabelDescriptor{Key: l, ValueType: label.LabelDescriptor_STRING})
	}
	return d
}

func (s *Service) ListNotificationChannelDescriptors(_ context.Context, r *monitoringpb.ListNotificationChannelDescriptorsRequest) (*monitoringpb.ListNotificationChannelDescriptorsResponse, error) {
	project, err := parseProject(r.Name)
	if err != nil {
		return nil, err
	}
	resp := &monitoringpb.ListNotificationChannelDescriptorsResponse{}
	for i := range channelTypes {
		resp.ChannelDescriptors = append(resp.ChannelDescriptors, channelDescriptor(project, i))
	}
	return resp, nil
}

func (s *Service) GetNotificationChannelDescriptor(_ context.Context, r *monitoringpb.GetNotificationChannelDescriptorRequest) (*monitoringpb.NotificationChannelDescriptor, error) {
	project, typ, err := parseChild(r.Name, "notificationChannelDescriptors")
	if err != nil {
		return nil, err
	}
	for i, c := range channelTypes {
		if c.typ == typ {
			return channelDescriptor(project, i), nil
		}
	}
	return nil, notFound("Notification channel type", typ)
}

func checkChannel(c *monitoringpb.NotificationChannel) error {
	for _, t := range channelTypes {
		if t.typ != c.Type {
			continue
		}
		if c.Labels[t.labels[0]] == "" && !((t.typ == "slack" || t.typ == "google_chat") && c.Labels["url"] != "") {
			return status.Errorf(codes.InvalidArgument, "A %s channel needs the label %s.", c.Type, t.labels[0])
		}
		for k := range c.Labels {
			if !contains(t.labels, k) {
				return status.Errorf(codes.InvalidArgument, "A %s channel takes the labels %s, not %s.", c.Type, strings.Join(t.labels, ", "), k)
			}
		}
		if c.Enabled == nil {
			c.Enabled = wrapperspb.Bool(true)
		}
		return nil
	}
	known := make([]string, len(channelTypes))
	for i, t := range channelTypes {
		known[i] = t.typ
	}
	return status.Errorf(codes.InvalidArgument, "gcp-local doesn't know the notification channel type %q. It knows %s.", c.Type, strings.Join(known, ", "))
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func (s *Service) CreateNotificationChannel(_ context.Context, r *monitoringpb.CreateNotificationChannelRequest) (*monitoringpb.NotificationChannel, error) {
	project, err := parseProject(r.Name)
	if err != nil {
		return nil, err
	}
	c := proto.Clone(r.GetNotificationChannel()).(*monitoringpb.NotificationChannel)
	if c == nil {
		c = &monitoringpb.NotificationChannel{}
	}
	if err := checkChannel(c); err != nil {
		return nil, err
	}
	c.Name = r.Name + "/notificationChannels/" + numericID()
	c.CreationRecord, c.MutationRecords = s.record(), []*monitoringpb.MutationRecord{s.record()}
	s.mu.Lock()
	defer s.mu.Unlock()
	return c, s.putLocked(project, kindChannel, c.Name, c)
}

func (s *Service) getChannelLocked(name string) (string, *monitoringpb.NotificationChannel, error) {
	project, _, err := parseChild(name, "notificationChannels")
	if err != nil {
		return "", nil, err
	}
	c := &monitoringpb.NotificationChannel{}
	if ok, err := s.getLocked(project, kindChannel, name, c); !ok || err != nil {
		if err == nil {
			err = notFound("Notification channel", name)
		}
		return "", nil, err
	}
	return project, c, nil
}

func (s *Service) GetNotificationChannel(_ context.Context, r *monitoringpb.GetNotificationChannelRequest) (*monitoringpb.NotificationChannel, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, c, err := s.getChannelLocked(r.Name)
	return c, err
}

func (s *Service) ListNotificationChannels(_ context.Context, r *monitoringpb.ListNotificationChannelsRequest) (*monitoringpb.ListNotificationChannelsResponse, error) {
	project, err := parseProject(r.Name)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	all, err := listLocked(s, project, kindChannel, r.Name+"/notificationChannels/", func() *monitoringpb.NotificationChannel { return &monitoringpb.NotificationChannel{} })
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	resp := &monitoringpb.ListNotificationChannelsResponse{}
	for _, c := range all {
		ok, err := matchesList(r.Filter, c)
		if err != nil {
			return nil, err
		}
		if ok {
			resp.NotificationChannels = append(resp.NotificationChannels, c)
		}
	}
	resp.TotalSize = int32(len(resp.NotificationChannels))
	return resp, nil
}

func (s *Service) UpdateNotificationChannel(_ context.Context, r *monitoringpb.UpdateNotificationChannelRequest) (*monitoringpb.NotificationChannel, error) {
	in := r.GetNotificationChannel()
	s.mu.Lock()
	defer s.mu.Unlock()
	project, cur, err := s.getChannelLocked(in.GetName())
	if err != nil {
		return nil, err
	}
	upd := proto.Clone(in).(*monitoringpb.NotificationChannel)
	if paths := r.GetUpdateMask().GetPaths(); len(paths) > 0 {
		upd = proto.Clone(cur).(*monitoringpb.NotificationChannel)
		if err := rest.ApplyMask(upd, in, paths, "name", "type", "creation_record", "mutation_records", "verification_status"); err != nil {
			return nil, err
		}
	}
	upd.Type, upd.VerificationStatus = cur.Type, cur.VerificationStatus
	if upd.Labels["email_address"] != cur.Labels["email_address"] || upd.Labels["number"] != cur.Labels["number"] {
		upd.VerificationStatus = monitoringpb.NotificationChannel_UNVERIFIED // a new address must be verified again
	}
	if err := checkChannel(upd); err != nil {
		return nil, err
	}
	upd.CreationRecord, upd.MutationRecords = cur.CreationRecord, append(cur.MutationRecords, s.record())
	return upd, s.putLocked(project, kindChannel, upd.Name, upd)
}

// DeleteNotificationChannel refuses a channel alert policies use, unless
// forced; forcing removes it from them.
func (s *Service) DeleteNotificationChannel(_ context.Context, r *monitoringpb.DeleteNotificationChannelRequest) (*emptypb.Empty, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	project, _, err := s.getChannelLocked(r.Name)
	if err != nil {
		return nil, err
	}
	policies, err := listLocked(s, project, kindPolicy, "projects/"+project+"/alertPolicies/", func() *monitoringpb.AlertPolicy { return &monitoringpb.AlertPolicy{} })
	if err != nil {
		return nil, err
	}
	for _, p := range policies {
		if !contains(p.NotificationChannels, r.Name) {
			continue
		}
		if !r.Force {
			return nil, status.Errorf(codes.FailedPrecondition, "Alert policy %q uses this channel; remove it from the policy first, or delete with force.", p.DisplayName)
		}
		var keep []string
		for _, c := range p.NotificationChannels {
			if c != r.Name {
				keep = append(keep, c)
			}
		}
		p.NotificationChannels = keep
		if err := s.putLocked(project, kindPolicy, p.Name, p); err != nil {
			return nil, err
		}
	}
	return &emptypb.Empty{}, s.deleteLocked(project, kindChannel, r.Name)
}

// verificationCode is the code gcp-local "sends": there's no email or
// SMS, so GetNotificationChannelVerificationCode hands it over.
const verificationCode = "G-000000"

func (s *Service) SendNotificationChannelVerificationCode(_ context.Context, r *monitoringpb.SendNotificationChannelVerificationCodeRequest) (*emptypb.Empty, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, _, err := s.getChannelLocked(r.Name)
	return &emptypb.Empty{}, err
}

func (s *Service) GetNotificationChannelVerificationCode(_ context.Context, r *monitoringpb.GetNotificationChannelVerificationCodeRequest) (*monitoringpb.GetNotificationChannelVerificationCodeResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, _, err := s.getChannelLocked(r.Name); err != nil {
		return nil, err
	}
	return &monitoringpb.GetNotificationChannelVerificationCodeResponse{Code: verificationCode, ExpireTime: timestamppb.New(s.opts.Now().Add(time.Hour))}, nil
}

func (s *Service) VerifyNotificationChannel(_ context.Context, r *monitoringpb.VerifyNotificationChannelRequest) (*monitoringpb.NotificationChannel, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	project, c, err := s.getChannelLocked(r.Name)
	if err != nil {
		return nil, err
	}
	if r.Code != verificationCode {
		return nil, status.Error(codes.InvalidArgument, "That verification code is wrong. gcp-local's code is "+verificationCode+".")
	}
	c.VerificationStatus = monitoringpb.NotificationChannel_VERIFIED
	return c, s.putLocked(project, kindChannel, c.Name, c)
}

// ---- Groups ----

func (s *Service) checkGroupLocked(project string, g *monitoringpb.Group) error {
	if err := checkFilter("Group filter", g.Filter); err != nil {
		return err
	}
	if g.ParentName != "" {
		if g.ParentName == g.Name {
			return status.Error(codes.InvalidArgument, "A group can't be its own parent.")
		}
		if ok, err := s.getLocked(project, kindGroup, g.ParentName, &monitoringpb.Group{}); !ok || err != nil {
			if err == nil {
				err = status.Errorf(codes.InvalidArgument, "Parent group %s doesn't exist.", g.ParentName)
			}
			return err
		}
	}
	return nil
}

func (s *Service) CreateGroup(_ context.Context, r *monitoringpb.CreateGroupRequest) (*monitoringpb.Group, error) {
	project, err := parseProject(r.Name)
	if err != nil {
		return nil, err
	}
	g := proto.Clone(r.GetGroup()).(*monitoringpb.Group)
	if g == nil {
		g = &monitoringpb.Group{}
	}
	g.Name = r.Name + "/groups/" + numericID()
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.checkGroupLocked(project, g); err != nil {
		return nil, err
	}
	if r.ValidateOnly {
		return g, nil
	}
	return g, s.putLocked(project, kindGroup, g.Name, g)
}

func (s *Service) GetGroup(_ context.Context, r *monitoringpb.GetGroupRequest) (*monitoringpb.Group, error) {
	project, _, err := parseChild(r.Name, "groups")
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	g := &monitoringpb.Group{}
	if ok, err := s.getLocked(project, kindGroup, r.Name, g); !ok || err != nil {
		if err == nil {
			err = notFound("Group", r.Name)
		}
		return nil, err
	}
	return g, nil
}

func (s *Service) ListGroups(_ context.Context, r *monitoringpb.ListGroupsRequest) (*monitoringpb.ListGroupsResponse, error) {
	project, err := parseProject(r.Name)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	all, err := listLocked(s, project, kindGroup, r.Name+"/groups/", func() *monitoringpb.Group { return &monitoringpb.Group{} })
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	resp := &monitoringpb.ListGroupsResponse{}
	for _, g := range all {
		if parent := r.GetChildrenOfGroup(); parent != "" && g.ParentName != parent {
			continue
		}
		resp.Group = append(resp.Group, g)
	}
	return resp, nil
}

func (s *Service) UpdateGroup(_ context.Context, r *monitoringpb.UpdateGroupRequest) (*monitoringpb.Group, error) {
	g := proto.Clone(r.GetGroup()).(*monitoringpb.Group)
	project, _, err := parseChild(g.GetName(), "groups")
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if ok, err := s.getLocked(project, kindGroup, g.Name, &monitoringpb.Group{}); !ok || err != nil {
		if err == nil {
			err = notFound("Group", g.Name)
		}
		return nil, err
	}
	if err := s.checkGroupLocked(project, g); err != nil {
		return nil, err
	}
	if r.ValidateOnly {
		return g, nil
	}
	return g, s.putLocked(project, kindGroup, g.Name, g)
}

func (s *Service) DeleteGroup(_ context.Context, r *monitoringpb.DeleteGroupRequest) (*emptypb.Empty, error) {
	project, _, err := parseChild(r.Name, "groups")
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if ok, err := s.getLocked(project, kindGroup, r.Name, &monitoringpb.Group{}); !ok || err != nil {
		if err == nil {
			err = notFound("Group", r.Name)
		}
		return nil, err
	}
	all, err := listLocked(s, project, kindGroup, "projects/"+project+"/groups/", func() *monitoringpb.Group { return &monitoringpb.Group{} })
	if err != nil {
		return nil, err
	}
	var doomed []string
	var collect func(string)
	collect = func(parent string) {
		doomed = append(doomed, parent)
		for _, g := range all {
			if g.ParentName == parent {
				collect(g.Name)
			}
		}
	}
	collect(r.Name)
	if len(doomed) > 1 && !r.Recursive {
		return nil, status.Error(codes.FailedPrecondition, "This group has subgroups; delete them first, or delete recursively.")
	}
	for _, name := range doomed {
		if err := s.deleteLocked(project, kindGroup, name); err != nil {
			return nil, err
		}
	}
	return &emptypb.Empty{}, nil
}

// ListGroupMembers lists the monitored resources of the project's time
// series that the group's filter matches.
func (s *Service) ListGroupMembers(_ context.Context, r *monitoringpb.ListGroupMembersRequest) (*monitoringpb.ListGroupMembersResponse, error) {
	g, err := s.GetGroup(context.Background(), &monitoringpb.GetGroupRequest{Name: r.Name})
	if err != nil {
		return nil, err
	}
	project, _, _ := parseChild(r.Name, "groups")
	f, err := logging.ParseFilter(g.Filter)
	if err != nil {
		return nil, status.Error(codes.FailedPrecondition, err.Error())
	}
	extra, err := logging.ParseFilter(r.Filter)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	rows, err := db.Query(`SELECT series FROM monitoring_series ORDER BY key`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	resp := &monitoringpb.ListGroupMembersResponse{}
	seen := map[string]bool{}
	for rows.Next() {
		var raw []byte
		rows.Scan(&raw)
		ts := &monitoringpb.TimeSeries{}
		if proto.Unmarshal(raw, ts) != nil {
			continue
		}
		m := seriesMap(project, ts)
		key := seriesKey(nil, ts.Resource)
		if seen[key] || !f.Match(m) || !extra.Match(m) {
			continue
		}
		seen[key] = true
		resp.Members = append(resp.Members, proto.Clone(ts.Resource).(*monitoredres.MonitoredResource))
	}
	resp.TotalSize = int32(len(resp.Members))
	return resp, nil
}

// ---- Uptime checks ----

var uptimePeriods = map[time.Duration]bool{time.Minute: true, 5 * time.Minute: true, 10 * time.Minute: true, 15 * time.Minute: true}

var nonID = regexp.MustCompile(`[^a-z0-9]+`)

// checkUptime validates an uptime check and fills its defaults.
func checkUptime(c *monitoringpb.UptimeCheckConfig) error {
	if c.DisplayName == "" {
		return status.Error(codes.InvalidArgument, "An uptime check needs a display_name.")
	}
	if c.Resource == nil {
		return status.Error(codes.InvalidArgument, "An uptime check needs a monitored_resource or resource_group to check.")
	}
	if c.Period == nil {
		c.Period = durationpb.New(time.Minute)
	}
	if !uptimePeriods[c.Period.AsDuration()] {
		return status.Error(codes.InvalidArgument, "An uptime check's period must be 60s, 300s, 600s or 900s.")
	}
	if t := c.GetTimeout().AsDuration(); t < time.Second || t > time.Minute {
		return status.Error(codes.InvalidArgument, "An uptime check needs a timeout between 1s and 60s.")
	}
	switch {
	case c.GetHttpCheck() != nil:
		h := c.GetHttpCheck()
		if h.Path == "" {
			h.Path = "/"
		}
		if !strings.HasPrefix(h.Path, "/") {
			return status.Errorf(codes.InvalidArgument, "The http_check path %q must start with /.", h.Path)
		}
		if h.Port == 0 {
			h.Port = 80
			if h.UseSsl {
				h.Port = 443
			}
		}
		if h.RequestMethod == monitoringpb.UptimeCheckConfig_HttpCheck_METHOD_UNSPECIFIED {
			h.RequestMethod = monitoringpb.UptimeCheckConfig_HttpCheck_GET
		}
	case c.GetTcpCheck() != nil:
		if c.GetTcpCheck().Port == 0 {
			return status.Error(codes.InvalidArgument, "A tcp_check needs a port.")
		}
	default:
		return status.Error(codes.InvalidArgument, "An uptime check needs an http_check or a tcp_check.")
	}
	if c.CheckerType == monitoringpb.UptimeCheckConfig_CHECKER_TYPE_UNSPECIFIED {
		c.CheckerType = monitoringpb.UptimeCheckConfig_STATIC_IP_CHECKERS
	}
	return nil
}

func (s *Service) CreateUptimeCheckConfig(_ context.Context, r *monitoringpb.CreateUptimeCheckConfigRequest) (*monitoringpb.UptimeCheckConfig, error) {
	project, err := parseProject(r.Parent)
	if err != nil {
		return nil, err
	}
	c := proto.Clone(r.GetUptimeCheckConfig()).(*monitoringpb.UptimeCheckConfig)
	if c == nil {
		c = &monitoringpb.UptimeCheckConfig{}
	}
	if err := checkUptime(c); err != nil {
		return nil, err
	}
	// Cloud Monitoring names a check after its display name.
	id := strings.Trim(nonID.ReplaceAllString(strings.ToLower(c.DisplayName), "-"), "-")
	if len(id) > 50 {
		id = id[:50]
	}
	c.Name = r.Parent + "/uptimeCheckConfigs/" + id + "-" + randomHex(4)
	s.mu.Lock()
	defer s.mu.Unlock()
	return c, s.putLocked(project, kindUptime, c.Name, c)
}

func (s *Service) GetUptimeCheckConfig(_ context.Context, r *monitoringpb.GetUptimeCheckConfigRequest) (*monitoringpb.UptimeCheckConfig, error) {
	project, _, err := parseChild(r.Name, "uptimeCheckConfigs")
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	c := &monitoringpb.UptimeCheckConfig{}
	if ok, err := s.getLocked(project, kindUptime, r.Name, c); !ok || err != nil {
		if err == nil {
			err = notFound("Uptime check", r.Name)
		}
		return nil, err
	}
	return c, nil
}

func (s *Service) ListUptimeCheckConfigs(_ context.Context, r *monitoringpb.ListUptimeCheckConfigsRequest) (*monitoringpb.ListUptimeCheckConfigsResponse, error) {
	project, err := parseProject(r.Parent)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	all, err := listLocked(s, project, kindUptime, r.Parent+"/uptimeCheckConfigs/", func() *monitoringpb.UptimeCheckConfig { return &monitoringpb.UptimeCheckConfig{} })
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	resp := &monitoringpb.ListUptimeCheckConfigsResponse{}
	for _, c := range all {
		ok, err := matchesList(r.Filter, c)
		if err != nil {
			return nil, err
		}
		if ok {
			resp.UptimeCheckConfigs = append(resp.UptimeCheckConfigs, c)
		}
	}
	resp.TotalSize = int32(len(resp.UptimeCheckConfigs))
	return resp, nil
}

func (s *Service) UpdateUptimeCheckConfig(_ context.Context, r *monitoringpb.UpdateUptimeCheckConfigRequest) (*monitoringpb.UptimeCheckConfig, error) {
	in := r.GetUptimeCheckConfig()
	project, _, err := parseChild(in.GetName(), "uptimeCheckConfigs")
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cur := &monitoringpb.UptimeCheckConfig{}
	if ok, err := s.getLocked(project, kindUptime, in.Name, cur); !ok || err != nil {
		if err == nil {
			err = notFound("Uptime check", in.Name)
		}
		return nil, err
	}
	upd := proto.Clone(in).(*monitoringpb.UptimeCheckConfig)
	if paths := r.GetUpdateMask().GetPaths(); len(paths) > 0 {
		upd = proto.Clone(cur).(*monitoringpb.UptimeCheckConfig)
		if err := rest.ApplyMask(upd, in, paths, "name", "monitored_resource", "resource_group", "synthetic_monitor"); err != nil {
			return nil, err
		}
	}
	upd.Resource = cur.Resource // what's checked can't change
	if err := checkUptime(upd); err != nil {
		return nil, err
	}
	return upd, s.putLocked(project, kindUptime, upd.Name, upd)
}

func (s *Service) DeleteUptimeCheckConfig(_ context.Context, r *monitoringpb.DeleteUptimeCheckConfigRequest) (*emptypb.Empty, error) {
	project, _, err := parseChild(r.Name, "uptimeCheckConfigs")
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if ok, err := s.getLocked(project, kindUptime, r.Name, &monitoringpb.UptimeCheckConfig{}); !ok || err != nil {
		if err == nil {
			err = notFound("Uptime check", r.Name)
		}
		return nil, err
	}
	return &emptypb.Empty{}, s.deleteLocked(project, kindUptime, r.Name)
}

func (s *Service) ListUptimeCheckIps(context.Context, *monitoringpb.ListUptimeCheckIpsRequest) (*monitoringpb.ListUptimeCheckIpsResponse, error) {
	return &monitoringpb.ListUptimeCheckIpsResponse{UptimeCheckIps: []*monitoringpb.UptimeCheckIp{
		{Region: monitoringpb.UptimeCheckRegion_EUROPE, Location: "gcp-local", IpAddress: "127.0.0.1"},
	}}, nil
}

// ---- Services and SLOs ----

var sloIDPattern = regexp.MustCompile(`^[a-zA-Z0-9\-_:.]{1,100}$`)

func (s *Service) CreateService(_ context.Context, r *monitoringpb.CreateServiceRequest) (*monitoringpb.Service, error) {
	project, err := parseProject(r.Parent)
	if err != nil {
		return nil, err
	}
	id := r.ServiceId
	if id == "" {
		id = randomHex(11)
	}
	if !sloIDPattern.MatchString(id) {
		return nil, status.Errorf(codes.InvalidArgument, "Service ID %q isn't valid. Use 1 to 100 letters, digits and the characters - _ : .", id)
	}
	svc := proto.Clone(r.GetService()).(*monitoringpb.Service)
	if svc == nil {
		svc = &monitoringpb.Service{}
	}
	svc.Name = r.Parent + "/services/" + id
	s.mu.Lock()
	defer s.mu.Unlock()
	if ok, _ := s.getLocked(project, kindService, svc.Name, &monitoringpb.Service{}); ok {
		return nil, status.Errorf(codes.AlreadyExists, "Service %s already exists.", id)
	}
	return svc, s.putLocked(project, kindService, svc.Name, svc)
}

func (s *Service) getServiceLocked(name string) (string, *monitoringpb.Service, error) {
	project, _, err := parseChild(name, "services")
	if err != nil {
		return "", nil, err
	}
	svc := &monitoringpb.Service{}
	if ok, err := s.getLocked(project, kindService, name, svc); !ok || err != nil {
		if err == nil {
			err = notFound("Service", name)
		}
		return "", nil, err
	}
	return project, svc, nil
}

func (s *Service) GetService(_ context.Context, r *monitoringpb.GetServiceRequest) (*monitoringpb.Service, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, svc, err := s.getServiceLocked(r.Name)
	return svc, err
}

func (s *Service) ListServices(_ context.Context, r *monitoringpb.ListServicesRequest) (*monitoringpb.ListServicesResponse, error) {
	project, err := parseProject(r.Parent)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	all, err := listLocked(s, project, kindService, r.Parent+"/services/", func() *monitoringpb.Service { return &monitoringpb.Service{} })
	return &monitoringpb.ListServicesResponse{Services: all}, err
}

func (s *Service) UpdateService(_ context.Context, r *monitoringpb.UpdateServiceRequest) (*monitoringpb.Service, error) {
	in := r.GetService()
	s.mu.Lock()
	defer s.mu.Unlock()
	project, cur, err := s.getServiceLocked(in.GetName())
	if err != nil {
		return nil, err
	}
	upd := proto.Clone(in).(*monitoringpb.Service)
	if paths := r.GetUpdateMask().GetPaths(); len(paths) > 0 {
		upd = proto.Clone(cur).(*monitoringpb.Service)
		if err := rest.ApplyMask(upd, in, paths, "name"); err != nil {
			return nil, err
		}
	}
	return upd, s.putLocked(project, kindService, upd.Name, upd)
}

// DeleteService removes a service and its SLOs.
func (s *Service) DeleteService(_ context.Context, r *monitoringpb.DeleteServiceRequest) (*emptypb.Empty, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	project, _, err := s.getServiceLocked(r.Name)
	if err != nil {
		return nil, err
	}
	slos, _ := listLocked(s, project, kindSLO, r.Name+"/serviceLevelObjectives/", func() *monitoringpb.ServiceLevelObjective { return &monitoringpb.ServiceLevelObjective{} })
	for _, o := range slos {
		s.deleteLocked(project, kindSLO, o.Name)
	}
	return &emptypb.Empty{}, s.deleteLocked(project, kindService, r.Name)
}

func checkSLO(o *monitoringpb.ServiceLevelObjective) error {
	if o.Goal <= 0 || o.Goal > 0.9999 {
		return status.Error(codes.InvalidArgument, "An SLO's goal must be above 0 and at most 0.9999.")
	}
	if o.Period == nil {
		return status.Error(codes.InvalidArgument, "An SLO needs a rolling_period or a calendar_period.")
	}
	if o.GetServiceLevelIndicator().GetType() == nil {
		return status.Error(codes.InvalidArgument, "An SLO needs a service_level_indicator.")
	}
	return nil
}

func (s *Service) CreateServiceLevelObjective(_ context.Context, r *monitoringpb.CreateServiceLevelObjectiveRequest) (*monitoringpb.ServiceLevelObjective, error) {
	id := r.ServiceLevelObjectiveId
	if id == "" {
		id = randomHex(11)
	}
	if !sloIDPattern.MatchString(id) {
		return nil, status.Errorf(codes.InvalidArgument, "SLO ID %q isn't valid. Use 1 to 100 letters, digits and the characters - _ : .", id)
	}
	o := proto.Clone(r.GetServiceLevelObjective()).(*monitoringpb.ServiceLevelObjective)
	if o == nil {
		o = &monitoringpb.ServiceLevelObjective{}
	}
	if err := checkSLO(o); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	project, _, err := s.getServiceLocked(r.Parent)
	if err != nil {
		return nil, err
	}
	o.Name = r.Parent + "/serviceLevelObjectives/" + id
	if ok, _ := s.getLocked(project, kindSLO, o.Name, &monitoringpb.ServiceLevelObjective{}); ok {
		return nil, status.Errorf(codes.AlreadyExists, "SLO %s already exists.", id)
	}
	return o, s.putLocked(project, kindSLO, o.Name, o)
}

func (s *Service) getSLOLocked(name string) (string, *monitoringpb.ServiceLevelObjective, error) {
	i := strings.Index(name, "/serviceLevelObjectives/")
	if i < 0 {
		return "", nil, status.Errorf(codes.InvalidArgument, "Invalid SLO name %q.", name)
	}
	project, _, err := parseChild(name[:i], "services")
	if err != nil {
		return "", nil, err
	}
	o := &monitoringpb.ServiceLevelObjective{}
	if ok, err := s.getLocked(project, kindSLO, name, o); !ok || err != nil {
		if err == nil {
			err = notFound("SLO", name)
		}
		return "", nil, err
	}
	return project, o, nil
}

func (s *Service) GetServiceLevelObjective(_ context.Context, r *monitoringpb.GetServiceLevelObjectiveRequest) (*monitoringpb.ServiceLevelObjective, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, o, err := s.getSLOLocked(r.Name)
	return o, err
}

func (s *Service) ListServiceLevelObjectives(_ context.Context, r *monitoringpb.ListServiceLevelObjectivesRequest) (*monitoringpb.ListServiceLevelObjectivesResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	project, _, err := s.getServiceLocked(r.Parent)
	if err != nil {
		return nil, err
	}
	all, err := listLocked(s, project, kindSLO, r.Parent+"/serviceLevelObjectives/", func() *monitoringpb.ServiceLevelObjective { return &monitoringpb.ServiceLevelObjective{} })
	return &monitoringpb.ListServiceLevelObjectivesResponse{ServiceLevelObjectives: all}, err
}

func (s *Service) UpdateServiceLevelObjective(_ context.Context, r *monitoringpb.UpdateServiceLevelObjectiveRequest) (*monitoringpb.ServiceLevelObjective, error) {
	in := r.GetServiceLevelObjective()
	s.mu.Lock()
	defer s.mu.Unlock()
	project, cur, err := s.getSLOLocked(in.GetName())
	if err != nil {
		return nil, err
	}
	upd := proto.Clone(in).(*monitoringpb.ServiceLevelObjective)
	if paths := r.GetUpdateMask().GetPaths(); len(paths) > 0 {
		upd = proto.Clone(cur).(*monitoringpb.ServiceLevelObjective)
		if err := rest.ApplyMask(upd, in, paths, "name"); err != nil {
			return nil, err
		}
	}
	if err := checkSLO(upd); err != nil {
		return nil, err
	}
	return upd, s.putLocked(project, kindSLO, upd.Name, upd)
}

func (s *Service) DeleteServiceLevelObjective(_ context.Context, r *monitoringpb.DeleteServiceLevelObjectiveRequest) (*emptypb.Empty, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	project, _, err := s.getSLOLocked(r.Name)
	if err != nil {
		return nil, err
	}
	return &emptypb.Empty{}, s.deleteLocked(project, kindSLO, r.Name)
}

// ---- Snoozes ----

func (s *Service) checkSnoozeLocked(project string, z *monitoringpb.Snooze) error {
	if z.DisplayName == "" {
		return status.Error(codes.InvalidArgument, "A snooze needs a display_name.")
	}
	if n := len(z.GetCriteria().GetPolicies()); n == 0 || n > 16 {
		return status.Error(codes.InvalidArgument, "A snooze needs 1 to 16 alert policies in criteria.policies.")
	}
	for _, p := range z.Criteria.Policies {
		if ok, err := s.getLocked(project, kindPolicy, p, &monitoringpb.AlertPolicy{}); !ok || err != nil {
			if err == nil {
				err = status.Errorf(codes.InvalidArgument, "Alert policy %s doesn't exist.", p)
			}
			return err
		}
	}
	if z.GetInterval().GetEndTime() == nil {
		return status.Error(codes.InvalidArgument, "A snooze needs interval.end_time.")
	}
	if z.Interval.StartTime == nil {
		z.Interval.StartTime = timestamppb.New(s.opts.Now())
	}
	if !z.Interval.EndTime.AsTime().After(z.Interval.StartTime.AsTime()) {
		return status.Error(codes.InvalidArgument, "A snooze must end after it starts.")
	}
	return nil
}

func (s *Service) CreateSnooze(_ context.Context, r *monitoringpb.CreateSnoozeRequest) (*monitoringpb.Snooze, error) {
	project, err := parseProject(r.Parent)
	if err != nil {
		return nil, err
	}
	z := proto.Clone(r.GetSnooze()).(*monitoringpb.Snooze)
	if z == nil {
		z = &monitoringpb.Snooze{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.checkSnoozeLocked(project, z); err != nil {
		return nil, err
	}
	z.Name = r.Parent + "/snoozes/" + numericID()
	return z, s.putLocked(project, kindSnooze, z.Name, z)
}

func (s *Service) GetSnooze(_ context.Context, r *monitoringpb.GetSnoozeRequest) (*monitoringpb.Snooze, error) {
	project, _, err := parseChild(r.Name, "snoozes")
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	z := &monitoringpb.Snooze{}
	if ok, err := s.getLocked(project, kindSnooze, r.Name, z); !ok || err != nil {
		if err == nil {
			err = notFound("Snooze", r.Name)
		}
		return nil, err
	}
	return z, nil
}

func (s *Service) ListSnoozes(_ context.Context, r *monitoringpb.ListSnoozesRequest) (*monitoringpb.ListSnoozesResponse, error) {
	project, err := parseProject(r.Parent)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	all, err := listLocked(s, project, kindSnooze, r.Parent+"/snoozes/", func() *monitoringpb.Snooze { return &monitoringpb.Snooze{} })
	return &monitoringpb.ListSnoozesResponse{Snoozes: all}, err
}

func (s *Service) UpdateSnooze(_ context.Context, r *monitoringpb.UpdateSnoozeRequest) (*monitoringpb.Snooze, error) {
	in := r.GetSnooze()
	project, _, err := parseChild(in.GetName(), "snoozes")
	if err != nil {
		return nil, err
	}
	if len(r.GetUpdateMask().GetPaths()) == 0 {
		return nil, status.Error(codes.InvalidArgument, "Name the fields to change in update_mask.")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cur := &monitoringpb.Snooze{}
	if ok, err := s.getLocked(project, kindSnooze, in.Name, cur); !ok || err != nil {
		if err == nil {
			err = notFound("Snooze", in.Name)
		}
		return nil, err
	}
	upd := proto.Clone(cur).(*monitoringpb.Snooze)
	if err := rest.ApplyMask(upd, in, r.UpdateMask.Paths, "name"); err != nil {
		return nil, err
	}
	if err := s.checkSnoozeLocked(project, upd); err != nil {
		return nil, err
	}
	return upd, s.putLocked(project, kindSnooze, upd.Name, upd)
}

// ---- Dashboards ----

var dashboardIDPattern = regexp.MustCompile(`^[a-zA-Z0-9\-_]{1,100}$`)

func (s *Service) CreateDashboard(_ context.Context, r *dashboardpb.CreateDashboardRequest) (*dashboardpb.Dashboard, error) {
	project, err := parseProject(r.Parent)
	if err != nil {
		return nil, err
	}
	d := proto.Clone(r.GetDashboard()).(*dashboardpb.Dashboard)
	if d == nil {
		d = &dashboardpb.Dashboard{}
	}
	if d.DisplayName == "" {
		return nil, status.Error(codes.InvalidArgument, "A dashboard needs a display_name.")
	}
	id := randomHex(16)
	if d.Name != "" {
		_, given, err := parseChild(d.Name, "dashboards")
		if err != nil || !strings.HasPrefix(d.Name, r.Parent+"/") || !dashboardIDPattern.MatchString(given) {
			return nil, status.Errorf(codes.InvalidArgument, "Invalid dashboard name %q: use %s/dashboards/ID.", d.Name, r.Parent)
		}
		id = given
	}
	d.Name, d.Etag = r.Parent+"/dashboards/"+id, randomHex(16)
	s.mu.Lock()
	defer s.mu.Unlock()
	if ok, _ := s.getLocked(project, kindDashboard, d.Name, &dashboardpb.Dashboard{}); ok {
		return nil, status.Errorf(codes.AlreadyExists, "Dashboard %s already exists.", id)
	}
	if r.ValidateOnly {
		return d, nil
	}
	return d, s.putLocked(project, kindDashboard, d.Name, d)
}

func (s *Service) getDashboardLocked(name string) (string, *dashboardpb.Dashboard, error) {
	project, _, err := parseChild(name, "dashboards")
	if err != nil {
		return "", nil, err
	}
	d := &dashboardpb.Dashboard{}
	if ok, err := s.getLocked(project, kindDashboard, name, d); !ok || err != nil {
		if err == nil {
			err = notFound("Dashboard", name)
		}
		return "", nil, err
	}
	return project, d, nil
}

func (s *Service) GetDashboard(_ context.Context, r *dashboardpb.GetDashboardRequest) (*dashboardpb.Dashboard, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, d, err := s.getDashboardLocked(r.Name)
	return d, err
}

func (s *Service) ListDashboards(_ context.Context, r *dashboardpb.ListDashboardsRequest) (*dashboardpb.ListDashboardsResponse, error) {
	project, err := parseProject(r.Parent)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	all, err := listLocked(s, project, kindDashboard, r.Parent+"/dashboards/", func() *dashboardpb.Dashboard { return &dashboardpb.Dashboard{} })
	return &dashboardpb.ListDashboardsResponse{Dashboards: all}, err
}

// UpdateDashboard replaces a dashboard. An etag that isn't the current one
// means someone changed it since it was read.
func (s *Service) UpdateDashboard(_ context.Context, r *dashboardpb.UpdateDashboardRequest) (*dashboardpb.Dashboard, error) {
	in := proto.Clone(r.GetDashboard()).(*dashboardpb.Dashboard)
	s.mu.Lock()
	defer s.mu.Unlock()
	project, cur, err := s.getDashboardLocked(in.GetName())
	if err != nil {
		return nil, err
	}
	if in.Etag != "" && in.Etag != cur.Etag {
		return nil, status.Error(codes.Aborted, "The dashboard has changed since you read it; read it again and reapply your change.")
	}
	if in.DisplayName == "" {
		return nil, status.Error(codes.InvalidArgument, "A dashboard needs a display_name.")
	}
	in.Etag = randomHex(16)
	if r.ValidateOnly {
		return in, nil
	}
	return in, s.putLocked(project, kindDashboard, in.Name, in)
}

func (s *Service) DeleteDashboard(_ context.Context, r *dashboardpb.DeleteDashboardRequest) (*emptypb.Empty, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	project, _, err := s.getDashboardLocked(r.Name)
	if err != nil {
		return nil, err
	}
	return &emptypb.Empty{}, s.deleteLocked(project, kindDashboard, r.Name)
}
