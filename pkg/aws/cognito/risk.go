package cognito

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"net"
	"net/netip"
	"slices"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

type contextData struct {
	IpAddress   string
	EncodedData string
	Header      []struct{ HeaderName, HeaderValue string }
}
type riskConfiguration struct {
	UserPoolId                              string
	ClientId                                string `json:",omitempty"`
	CompromisedCredentialsRiskConfiguration *struct {
		EventFilter []string `json:",omitempty"`
		Actions     struct{ EventAction string }
	} `json:",omitempty"`
	AccountTakeoverRiskConfiguration *struct {
		NotifyConfiguration json.RawMessage `json:",omitempty"`
		Actions             map[string]struct {
			EventAction string
			Notify      bool
		}
	} `json:",omitempty"`
	RiskExceptionConfiguration *struct {
		BlockedIPRangeList []string `json:",omitempty"`
		SkippedIPRangeList []string `json:",omitempty"`
	} `json:",omitempty"`
	LastModifiedDate *protocol.Time `json:",omitempty"`
}
type riskOutput struct{ RiskConfiguration *riskConfiguration }
type authEvent struct {
	EventId, EventType, EventResponse string
	CreationDate                      protocol.Time
	EventRisk                         struct {
		RiskDecision, RiskLevel        string
		CompromisedCredentialsDetected bool
	}
	EventContextData struct{ IpAddress, DeviceName string }
	EventFeedback    *struct {
		FeedbackValue, Provider string
		FeedbackDate            protocol.Time
	} `json:",omitempty"`
}
type storedAuthEvent struct {
	authEvent
	Username, Subject, FeedbackToken string
}
type eventInput struct {
	UserPoolId, Username, EventId, FeedbackValue, FeedbackToken, NextToken string
	MaxResults                                                             int
}
type eventList struct {
	AuthEvents []authEvent
	NextToken  string `json:",omitempty"`
}

func (s *Service) riskConfig(ctx context.Context, in *riskConfiguration, write bool) (*riskOutput, error) {
	sc, _, err := s.pool(ctx, in.UserPoolId)
	if err != nil {
		return nil, err
	}
	if in.ClientId != "" {
		if _, _, _, err := s.poolAndClient(ctx, in.UserPoolId, in.ClientId); err != nil {
			return nil, err
		}
	}
	if write {
		in.LastModifiedDate = protocol.TimePtr(s.now())
		if in.RiskExceptionConfiguration != nil {
			for _, list := range [][]string{in.RiskExceptionConfiguration.BlockedIPRangeList, in.RiskExceptionConfiguration.SkippedIPRangeList} {
				for _, value := range list {
					if _, err := netip.ParsePrefix(value); err != nil {
						return nil, invalidParam("Invalid IP address range: %s", value)
					}
				}
			}
		}
		if in.AccountTakeoverRiskConfiguration == nil && in.CompromisedCredentialsRiskConfiguration == nil && in.RiskExceptionConfiguration == nil {
			return &riskOutput{in}, delObj(ctx, sc.db, in.UserPoolId, "risk", in.ClientId)
		}
		return &riskOutput{in}, putObj(ctx, sc.db, in.UserPoolId, "risk", in.ClientId, in)
	}
	cfg, err := loadRisk(ctx, sc, in.UserPoolId, in.ClientId)
	if err != nil {
		return nil, err
	}
	if cfg == nil {
		return nil, notFound("Risk configuration does not exist.")
	}
	return &riskOutput{cfg}, nil
}

func loadRisk(ctx context.Context, sc scope, pool, client string) (*riskConfiguration, error) {
	cfg, err := getObj[riskConfiguration](ctx, sc.db, pool, "risk", client)
	if err != nil || cfg != nil || client == "" {
		return cfg, err
	}
	return getObj[riskConfiguration](ctx, sc.db, pool, "risk", "")
}

func riskMode(p *poolRecord) string {
	var cfg struct{ AdvancedSecurityMode string }
	json.Unmarshal(p.Pool.UserPoolAddOns, &cfg)
	return cfg.AdvancedSecurityMode
}

func inRanges(ip netip.Addr, ranges []string) bool {
	return slices.ContainsFunc(ranges, func(raw string) bool {
		prefix, err := netip.ParsePrefix(raw)
		return err == nil && prefix.Contains(ip)
	})
}

func compromised(password string) bool {
	return slices.Contains([]string{"password", "password123", "password123!", "password1!", "qwerty123", "letmein123", "12345678"}, strings.ToLower(password))
}

func (s *Service) rejectCompromised(ctx context.Context, sc scope, p *poolRecord, client, event, password string) error {
	if riskMode(p) != "ENFORCED" || !compromised(password) {
		return nil
	}
	cfg, err := loadRisk(ctx, sc, p.Pool.Id, client)
	if err != nil || cfg == nil || cfg.CompromisedCredentialsRiskConfiguration == nil {
		return err
	}
	cc := cfg.CompromisedCredentialsRiskConfiguration
	if cc.Actions.EventAction == "BLOCK" && (len(cc.EventFilter) == 0 || slices.Contains(cc.EventFilter, event)) {
		return invalidPassword("Password was found in a list of compromised credentials.")
	}
	return nil
}

func (s *Service) evaluateRisk(ctx context.Context, st *authState, valid bool) error {
	mode := riskMode(st.p)
	if st.sess.RiskEvent != "" || mode != "AUDIT" && mode != "ENFORCED" || st.u == nil {
		return nil
	}
	cfg, err := loadRisk(ctx, st.sc, st.p.Pool.Id, st.c.ClientId)
	if err != nil {
		return err
	}
	ip := st.sess.RiskIP
	var previousIp int
	if ip != "" {
		err = st.sc.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM cognito_objects WHERE pool_id=? AND kind=? AND json_extract(CAST(data AS TEXT),'$.EventContextData.IpAddress')=? AND json_extract(CAST(data AS TEXT),'$.EventResponse')='Pass')`,
			st.p.Pool.Id, "auth-event:"+st.u.sub(), ip).Scan(&previousIp)
		if err != nil {
			return err
		}
	}
	high := ip != "" && previousIp == 0 && !st.sess.DeviceVerified
	leaked := st.sess.RiskCompromised
	action := ""
	notify := false
	if cfg != nil {
		if high && cfg.AccountTakeoverRiskConfiguration != nil {
			highAction := cfg.AccountTakeoverRiskConfiguration.Actions["HighAction"]
			action, notify = highAction.EventAction, highAction.Notify
		}
		if leaked && cfg.CompromisedCredentialsRiskConfiguration != nil {
			cc := cfg.CompromisedCredentialsRiskConfiguration
			if (len(cc.EventFilter) == 0 || slices.Contains(cc.EventFilter, "SIGN_IN")) && cc.Actions.EventAction == "BLOCK" {
				action = "BLOCK"
			}
		}
		if ex := cfg.RiskExceptionConfiguration; ex != nil {
			addr, _ := netip.ParseAddr(ip)
			if inRanges(addr, ex.SkippedIPRangeList) {
				action = ""
			}
			if inRanges(addr, ex.BlockedIPRangeList) {
				action = "BLOCK"
				high = true
			}
		}
	}
	ev := storedAuthEvent{Username: st.u.Username, Subject: st.u.sub(), FeedbackToken: s.token(24),
		authEvent: authEvent{EventId: s.uuid(), EventType: "SignIn", CreationDate: protocol.At(s.now()), EventResponse: "InProgress"}}
	ev.EventRisk.RiskLevel = "Low"
	ev.EventRisk.RiskDecision = "NoRisk"
	if high || leaked {
		ev.EventRisk.RiskLevel, ev.EventRisk.RiskDecision = "High", "AccountTakeover"
	}
	ev.EventRisk.CompromisedCredentialsDetected = leaked
	ev.EventContextData.IpAddress, ev.EventContextData.DeviceName = ip, st.sess.DeviceKey
	blocked := mode == "ENFORCED" && action == "BLOCK"
	if blocked {
		ev.EventRisk.RiskDecision = "Block"
	}
	if blocked || !valid {
		ev.EventResponse = "Fail"
	}
	if err := putObj(ctx, st.sc.db, st.p.Pool.Id, "auth-event:"+st.u.sub(), ev.EventId, ev); err != nil {
		return err
	}
	if mode == "ENFORCED" && notify && st.u.verified("email") && st.u.Attrs["email"] != "" {
		message := awslocal.OutboxMessage{Kind: "email", ID: s.uuid(), Time: s.now().UTC(), Source: st.p.Pool.Arn,
			Destination: st.u.Attrs["email"], Subject: "Review your sign-in", Body: "We detected a sign-in from a new IP address and device.",
			Attributes: map[string]string{"Purpose": "RiskNotification", "UserPoolId": st.p.Pool.Id, "Username": st.u.Username,
				"EventId": ev.EventId, "FeedbackToken": ev.FeedbackToken},
		}
		if err := s.Record(ctx, st.sc.db, st.p.region(), message); err != nil {
			return err
		}
	}
	st.sess.RiskEvent = ev.EventId
	st.sess.RiskMFA = mode == "ENFORCED" && (action == "MFA_REQUIRED" || action == "MFA_IF_CONFIGURED" && (smsReady(st.u) || totpReady(st.u)))
	if blocked {
		return notAuthorized("Sign-in blocked by risk configuration.")
	}
	return nil
}

func (s *Service) riskPassed(ctx context.Context, st *authState) error {
	if st.sess.RiskEvent == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	kind := "auth-event:" + st.u.sub()
	ev, err := getObj[storedAuthEvent](ctx, st.sc.db, st.p.Pool.Id, kind, st.sess.RiskEvent)
	if err != nil || ev == nil {
		return err
	}
	ev.EventResponse = "Pass"
	return putObj(ctx, st.sc.db, st.p.Pool.Id, kind, ev.EventId, ev)
}

func (s *Service) listEvents(ctx context.Context, in *eventInput) (*eventList, error) {
	sc, p, u, err := s.adminUser(ctx, in.UserPoolId, in.Username)
	if err != nil {
		return nil, err
	}
	all, err := listObjs[storedAuthEvent](ctx, sc.db, p.Pool.Id, "auth-event:"+u.sub())
	if err != nil {
		return nil, err
	}
	slices.Reverse(all)
	page, next, err := paginate(all, in.MaxResults, in.NextToken)
	out := &eventList{AuthEvents: []authEvent{}, NextToken: next}
	for _, ev := range page {
		out.AuthEvents = append(out.AuthEvents, ev.authEvent)
	}
	return out, err
}

func (s *Service) eventFeedback(ctx context.Context, in *eventInput, admin bool) (*struct{}, error) {
	var sc scope
	var p *poolRecord
	var err error
	if admin {
		sc, p, err = s.pool(ctx, in.UserPoolId)
	} else {
		sc, p, err = s.findPool(ctx, in.UserPoolId)
	}
	if err != nil {
		return nil, err
	}
	u, err := s.requireUser(ctx, sc, p, in.Username)
	if err != nil {
		return nil, err
	}
	if in.FeedbackValue != "Valid" && in.FeedbackValue != "Invalid" {
		return nil, invalidParam("Invalid FeedbackValue.")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	kind := "auth-event:" + u.sub()
	ev, err := getObj[storedAuthEvent](ctx, sc.db, p.Pool.Id, kind, in.EventId)
	if err != nil {
		return nil, err
	}
	if ev == nil || !admin && subtle.ConstantTimeCompare([]byte(in.FeedbackToken), []byte(ev.FeedbackToken)) != 1 {
		return nil, notFound("Auth event does not exist.")
	}
	provider := "User"
	if admin {
		provider = "Admin"
	}
	ev.EventFeedback = &struct {
		FeedbackValue, Provider string
		FeedbackDate            protocol.Time
	}{in.FeedbackValue, provider, protocol.At(s.now())}
	return &struct{}{}, putObj(ctx, sc.db, p.Pool.Id, kind, ev.EventId, ev)
}

type remoteAddrKey struct{}

func requestIP(ctx context.Context, supplied ...*contextData) string {
	for _, v := range supplied {
		if v != nil {
			if ip, err := netip.ParseAddr(v.IpAddress); err == nil {
				return ip.String()
			}
		}
	}
	addr, _ := ctx.Value(remoteAddrKey{}).(string)
	host, _, _ := net.SplitHostPort(addr)
	return host
}

func (s *Service) registerRisk() {
	protocol.Register(s.table, "SetRiskConfiguration", func(ctx context.Context, in *riskConfiguration) (*riskOutput, error) {
		return s.riskConfig(ctx, in, true)
	})
	protocol.Register(s.table, "DescribeRiskConfiguration", func(ctx context.Context, in *riskConfiguration) (*riskOutput, error) {
		return s.riskConfig(ctx, in, false)
	})
	protocol.Register(s.table, "AdminListUserAuthEvents", s.listEvents)
	protocol.Register(s.table, "AdminUpdateAuthEventFeedback", func(ctx context.Context, in *eventInput) (*struct{}, error) { return s.eventFeedback(ctx, in, true) })
	protocol.Register(s.table, "UpdateAuthEventFeedback", func(ctx context.Context, in *eventInput) (*struct{}, error) { return s.eventFeedback(ctx, in, false) })
}
