package compute

import (
	"cmp"
	"fmt"
	"math"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"

	"cloud.google.com/go/compute/apiv1/computepb"
	"github.com/6cclab/stackyard/pkg/gcp/iamcondition"
	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/common/types"
	celref "github.com/google/cel-go/common/types/ref"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

var armorEnv = func() *cel.Env {
	env, err := cel.NewEnv(
		cel.Variable("origin.ip", cel.StringType),
		cel.Variable("origin.region_code", cel.StringType),
		cel.Variable("request.path", cel.StringType),
		cel.Variable("request.headers", cel.MapType(cel.StringType, cel.StringType)),
		cel.Function("inIpRange", cel.Overload("armor_ip_range", []*cel.Type{cel.StringType, cel.StringType}, cel.BoolType,
			cel.BinaryBinding(func(ip, prefix celref.Val) celref.Val {
				return types.Bool(ipMatches(string(ip.(types.String)), string(prefix.(types.String))))
			}))),
		cel.Function("evaluatePreconfiguredWaf", cel.Overload("armor_waf", []*cel.Type{cel.StringType}, cel.BoolType,
			cel.UnaryBinding(func(celref.Val) celref.Val { return types.False })),
			cel.Overload("armor_waf_options", []*cel.Type{cel.StringType, cel.MapType(cel.StringType, cel.DynType)}, cel.BoolType,
				cel.BinaryBinding(func(celref.Val, celref.Val) celref.Val { return types.False }))),
	)
	if err != nil {
		panic(err)
	}
	return env
}()

func ipMatches(ip, prefix string) bool {
	if prefix == "*" {
		return true
	}
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return false
	}
	if network, err := netip.ParsePrefix(prefix); err == nil {
		return network.Contains(addr.Unmap())
	}
	other, err := netip.ParseAddr(prefix)
	return err == nil && addr.Unmap() == other.Unmap()
}

func prepareArmor(_, _ string, policy *computepb.SecurityPolicy) error {
	def(&policy.Type, "CLOUD_ARMOR")
	policy.LabelFingerprint = proto.String(fingerprint(&computepb.SecurityPolicy{Labels: policy.Labels}))
	seen := map[int32]bool{}
	for _, rule := range policy.Rules {
		priority := rule.GetPriority()
		if priority < 0 || seen[priority] {
			return status.Error(codes.InvalidArgument, "Security policy rule priorities must be unique non-negative integers.")
		}
		seen[priority] = true
		if expr := rule.GetMatch().GetExpr().GetExpression(); expr != "" {
			if _, err := iamcondition.CompileBoolean(armorEnv, expr); err != nil {
				return status.Error(codes.InvalidArgument, err.Error())
			}
		}
	}
	if !seen[math.MaxInt32] {
		policy.Rules = append(policy.Rules, &computepb.SecurityPolicyRule{
			Action: proto.String("allow"), Priority: proto.Int32(math.MaxInt32),
			Match: &computepb.SecurityPolicyRuleMatcher{VersionedExpr: proto.String("SRC_IPS_V1"),
				Config: &computepb.SecurityPolicyRuleMatcherConfig{SrcIpRanges: []string{"*"}}},
		})
	}
	slices.SortFunc(policy.Rules, func(a, b *computepb.SecurityPolicyRule) int { return cmp.Compare(a.GetPriority(), b.GetPriority()) })
	return nil
}

func armorRule(policy *computepb.SecurityPolicy, ip, path string, headers http.Header) *computepb.SecurityPolicyRule {
	lower := make(map[string]string, len(headers))
	for name, values := range headers {
		lower[strings.ToLower(name)] = strings.Join(values, ",")
	}
	var selected *computepb.SecurityPolicyRule
	for _, rule := range policy.Rules {
		if rule.GetPreview() || (selected != nil && selected.GetPriority() <= rule.GetPriority()) {
			continue
		}
		match := rule.GetMatch()
		if expr := match.GetExpr().GetExpression(); expr != "" {
			ast, err := iamcondition.CompileBoolean(armorEnv, expr)
			if err != nil {
				continue
			}
			program, err := armorEnv.Program(ast, cel.CostLimit(10000))
			if err != nil {
				continue
			}
			result, _, err := program.Eval(map[string]any{
				"origin.ip": ip, "origin.region_code": "", "request.path": path, "request.headers": lower,
			})
			if err == nil && result == types.True {
				selected = rule
			}
		} else if match.GetVersionedExpr() == "SRC_IPS_V1" {
			for _, prefix := range match.GetConfig().GetSrcIpRanges() {
				if ipMatches(ip, prefix) {
					selected = rule
					break
				}
			}
		}
	}
	return selected
}

type armorCounter struct {
	window, banWindow, bannedUntil time.Time
	count, banCount                int32
}

func armorRate(now time.Time, state armorCounter, rule *computepb.SecurityPolicyRule) (armorCounter, bool) {
	if now.Before(state.bannedUntil) {
		return state, true
	}
	if !state.bannedUntil.IsZero() {
		state = armorCounter{}
	}
	opts := rule.GetRateLimitOptions()
	rate, ban := opts.GetRateLimitThreshold(), opts.GetBanThreshold()
	if state.window.IsZero() || !now.Before(state.window.Add(time.Duration(rate.GetIntervalSec())*time.Second)) {
		state.window, state.count = now, 0
	}
	state.count++
	exceeded := rate.GetCount() > 0 && state.count > rate.GetCount()
	if rule.GetAction() == "rate_based_ban" {
		if ban != nil {
			if state.banWindow.IsZero() || !now.Before(state.banWindow.Add(time.Duration(ban.GetIntervalSec())*time.Second)) {
				state.banWindow, state.banCount = now, 0
			}
			state.banCount++
		}
		if exceeded && (ban == nil || state.banCount > ban.GetCount()) {
			state.bannedUntil = now.Add(time.Duration(opts.GetBanDurationSec()) * time.Second)
		}
	}
	return state, exceeded
}

type armorKey struct {
	policy   uint64
	priority int32
	value    string
}

func (s *Service) allowArmor(w http.ResponseWriter, req *http.Request, link string) bool {
	r, ok := parseRef(link)
	if !ok {
		return true
	}
	policy, err := s.securityPolicies.get(r.Project, r.region(), r.Name)
	if err != nil {
		lbError(w, http.StatusBadGateway, "The security policy is unavailable.")
		return false
	}
	ip, _, _ := net.SplitHostPort(req.RemoteAddr)
	rule := armorRule(policy, ip, req.URL.Path, req.Header)
	action, redirect := rule.GetAction(), rule.GetRedirectOptions()
	if action == "throttle" || action == "rate_based_ban" {
		opts := rule.GetRateLimitOptions()
		value := ""
		switch opts.GetEnforceOnKey() {
		case "IP", "USER_IP", "XFF_IP":
			value = ip
		case "HTTP_HEADER":
			value = req.Header.Get(opts.GetEnforceOnKeyName())
		case "HTTP_COOKIE":
			if c, err := req.Cookie(opts.GetEnforceOnKeyName()); err == nil {
				value = c.Value
			}
		case "HTTP_PATH":
			value = req.URL.Path
		}
		key := armorKey{policy.GetId(), rule.GetPriority(), value}
		now := s.opts.Now()
		s.traffic.mu.Lock()
		if s.traffic.armor == nil {
			s.traffic.armor = map[armorKey]armorCounter{}
		}
		state, exceeded := armorRate(now, s.traffic.armor[key], rule)
		s.traffic.armor[key] = state
		s.traffic.mu.Unlock()
		action = opts.GetConformAction()
		if exceeded {
			action, redirect = opts.GetExceedAction(), opts.GetExceedRedirectOptions()
		}
	}
	switch action {
	case "redirect":
		if target := redirect.GetTarget(); target != "" {
			http.Redirect(w, req, target, http.StatusFound)
		} else {
			lbError(w, http.StatusForbidden, "The security policy requires a challenge.")
		}
		return false
	case "deny(403)", "deny(404)", "deny(429)", "deny(502)":
		code, _ := strconv.Atoi(action[5:8])
		lbError(w, code, fmt.Sprintf("Cloud Armor: %s", http.StatusText(code)))
		return false
	default:
		return true
	}
}
