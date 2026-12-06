package elbv2

import (
	"cmp"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

func stringsIn(v any) []string {
	var out []string
	if list, ok := v.([]any); ok {
		for _, entry := range list {
			if s, ok := entry.(string); ok {
				out = append(out, s)
			}
		}
	}
	return out
}

func records(list []any) []fields {
	out := make([]fields, 0, len(list))
	for _, v := range list {
		if item, ok := v.(map[string]any); ok {
			out = append(out, item)
		}
	}
	return out
}

func glob(pattern, value string, fold bool) bool {
	pattern = regexp.QuoteMeta(pattern)
	pattern = strings.NewReplacer(`\*`, ".*", `\?`, ".").Replace(pattern)
	if fold {
		pattern = "(?i)" + pattern
	}
	ok, _ := regexp.MatchString("^(?:"+pattern+")$", value)
	return ok
}

func anyMatch(values, regex []string, value string, fold bool) bool {
	for _, s := range values {
		if glob(s, value, fold) {
			return true
		}
	}
	for _, s := range regex {
		if fold {
			s = "(?i)" + s
		}
		if ok, _ := regexp.MatchString(s, value); ok {
			return true
		}
	}
	return false
}

var conditionConfigs = map[string]string{
	"host-header": "HostHeaderConfig", "path-pattern": "PathPatternConfig", "http-header": "HttpHeaderConfig",
	"http-request-method": "HttpRequestMethodConfig", "query-string": "QueryStringConfig", "source-ip": "SourceIpConfig",
}

func conditionValues(c fields) (fields, []string, []string) {
	config := c.obj(conditionConfigs[c.str("Field")])
	if config == nil {
		config = c
	}
	return config, stringsIn(config["Values"]), stringsIn(config["RegexValues"])
}

func validateConditions(list []any) error {
	if len(list) == 0 {
		return invalid("At least one condition is required")
	}
	seen := map[string]bool{}
	for _, c := range records(list) {
		name := c.str("Field")
		if conditionConfigs[name] == "" {
			return invalid("Unsupported condition field '%s'", name)
		}
		if name != "http-header" && name != "query-string" && seen[name] {
			return invalid("Condition field '%s' may only be specified once", name)
		}
		seen[name] = true
		config, values, regex := conditionValues(c)
		if name == "query-string" {
			if len(config.list("Values")) == 0 {
				return invalid("A query-string condition requires a value")
			}
			for _, v := range records(config.list("Values")) {
				if v.str("Value") == "" {
					return invalid("A query-string condition requires a value")
				}
			}
			continue
		}
		if len(values)+len(regex) == 0 {
			return invalid("Condition '%s' requires values", name)
		}
		if name == "http-header" && config.str("HttpHeaderName") == "" {
			return invalid("An HTTP header name is required")
		}
		for _, expr := range regex {
			if _, err := regexp.Compile(expr); err != nil {
				return invalid("Invalid regular expression '%s'", expr)
			}
		}
		if name == "source-ip" {
			for _, v := range values {
				if _, err := netip.ParsePrefix(v); err != nil {
					return invalid("Invalid CIDR '%s'", v)
				}
			}
		}
	}
	return nil
}

func matches(c fields, r *http.Request) bool {
	config, values, regex := conditionValues(c)
	switch c.str("Field") {
	case "host-header":
		host := strings.ToLower(r.Host)
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		return anyMatch(values, regex, host, true) || anyMatch(values, regex, strings.TrimSuffix(host, ".localhost"), true)
	case "path-pattern":
		return anyMatch(values, regex, r.URL.Path, false)
	case "http-header":
		headers := r.Header.Values(config.str("HttpHeaderName"))
		if strings.EqualFold(config.str("HttpHeaderName"), "host") {
			headers = []string{r.Host}
		}
		return slices.ContainsFunc(headers, func(value string) bool { return anyMatch(values, regex, value, true) })
	case "http-request-method":
		return slices.Contains(values, r.Method)
	case "query-string":
		query := r.URL.Query()
		for _, pair := range records(config.list("Values")) {
			for key, entries := range query {
				if pattern := pair.str("Key"); pattern != "" && !glob(pattern, key, true) {
					continue
				}
				if slices.ContainsFunc(entries, func(value string) bool { return glob(pair.str("Value"), value, true) }) {
					return true
				}
			}
		}
	case "source-ip":
		host, _, _ := net.SplitHostPort(r.RemoteAddr)
		ip, _ := netip.ParseAddr(host)
		for _, value := range values {
			if prefix, err := netip.ParsePrefix(value); err == nil && prefix.Contains(ip.Unmap()) {
				return true
			}
		}
	}
	return false
}

func (q session) actions(listener *resource, r *http.Request) []fields {
	actions, _ := q.matchedActions(listener, r)
	return actions
}

func (q session) matchedActions(listener *resource, r *http.Request) ([]fields, string) {
	rules := q.items.sorted("Rule")
	slices.SortStableFunc(rules, func(a, b *resource) int { return cmp.Compare(rulePriority(a), rulePriority(b)) })
	for _, rule := range rules {
		if rule.Parent != listener.ARN {
			continue
		}
		if !slices.ContainsFunc(records(rule.Data.list("Conditions")), func(c fields) bool { return !matches(c, r) }) {
			return orderedActions(rule.Data.list("Actions")), rule.Data.str("Priority")
		}
	}
	return orderedActions(listener.Data.list("DefaultActions")), "0"
}

func orderedActions(raw []any) []fields {
	actions := records(raw)
	slices.SortStableFunc(actions, func(a, b fields) int { return cmp.Compare(a.num("Order"), b.num("Order")) })
	return actions
}

type weightedGroup struct {
	arn    string
	weight int
}

func groups(a fields) []weightedGroup {
	var out []weightedGroup
	for _, g := range records(a.obj("ForwardConfig").list("TargetGroups")) {
		weight := 1
		if _, ok := g["Weight"]; ok {
			weight = g.num("Weight")
		}
		out = append(out, weightedGroup{g.str("TargetGroupArn"), weight})
	}
	if len(out) == 0 && a.str("TargetGroupArn") != "" {
		out = append(out, weightedGroup{a.str("TargetGroupArn"), 1})
	}
	return out
}

func references(actions []any, arn string) bool {
	for _, a := range records(actions) {
		if slices.ContainsFunc(groups(a), func(g weightedGroup) bool { return g.arn == arn }) {
			return true
		}
	}
	return false
}

func (q session) validateActions(raw []any, network bool) error {
	actions := orderedActions(raw)
	if len(actions) == 0 {
		return invalid("At least one action is required")
	}
	seen := map[int]bool{}
	for i, a := range actions {
		last := i == len(actions)-1
		if len(actions) > 1 {
			order := a.num("Order")
			if order < 1 || order > 50000 || seen[order] {
				return invalid("Each action requires a unique order")
			}
			seen[order] = true
		}
		typ := a.str("Type")
		if network && typ != "forward" {
			return fault("InvalidLoadBalancerAction", "Network load balancers only support forward actions")
		}
		switch typ {
		case "forward":
			targets := groups(a)
			if !last || len(targets) == 0 {
				return fault("InvalidLoadBalancerAction", "Forward must be the final action and specify a target group")
			}
			for _, g := range targets {
				group, err := q.get("TargetGroup", g.arn)
				if err != nil {
					return err
				}
				if g.weight < 0 || g.weight > 999 {
					return invalid("Target group weight must be between 0 and 999")
				}
				if network && (httpProtocol(group.Data.str("Protocol")) || group.Data.str("TargetType") == "lambda") ||
					!network && group.Data.str("TargetType") != "lambda" && !httpProtocol(group.Data.str("Protocol")) {
					return fault("IncompatibleProtocols", "The target group protocol is incompatible with the listener")
				}
			}
			if arn := a.str("TargetGroupArn"); arn != "" && (len(targets) != 1 || targets[0].arn != arn) {
				return invalid("TargetGroupArn must match ForwardConfig")
			}
		case "redirect":
			config := a.obj("RedirectConfig")
			status := config.str("StatusCode")
			if !last || status != "HTTP_301" && status != "HTTP_302" {
				return fault("InvalidLoadBalancerAction", "Redirect must be the final action and specify HTTP_301 or HTTP_302")
			}
		case "fixed-response":
			n, _ := strconv.Atoi(a.obj("FixedResponseConfig").str("StatusCode"))
			if !last || n < 200 || n >= 600 || n >= 300 && n < 400 {
				return fault("InvalidLoadBalancerAction", "Fixed response must be the final action and specify a 2XX, 4XX or 5XX status code")
			}
		case "authenticate-cognito", "authenticate-oidc":
			if last || i != 0 {
				return fault("InvalidLoadBalancerAction", "Authentication must precede the routing action")
			}
			if err := validateAuth(a); err != nil {
				return err
			}
		default:
			return fault("InvalidLoadBalancerAction", "Unsupported action type '%s'", typ)
		}
	}
	return nil
}

func redirect(w http.ResponseWriter, r *http.Request, d fields) {
	host, port, err := net.SplitHostPort(r.Host)
	if err != nil {
		host, port = r.Host, ""
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	sub := strings.NewReplacer("#{protocol}", scheme, "#{host}", host, "#{port}", port, "#{path}", strings.TrimPrefix(r.URL.Path, "/"), "#{query}", r.URL.RawQuery)
	value := func(key, fallback string) string {
		if v := d.str(key); v != "" {
			return sub.Replace(v)
		}
		return fallback
	}
	newScheme := strings.ToLower(value("Protocol", scheme))
	newHost := value("Host", host)
	newPort := value("Port", port)
	if newPort != "" && !(newScheme == "http" && newPort == "80" || newScheme == "https" && newPort == "443") {
		newHost = net.JoinHostPort(newHost, newPort)
	} else if strings.Contains(newHost, ":") && !strings.HasPrefix(newHost, "[") {
		newHost = "[" + newHost + "]"
	}
	location := url.URL{Scheme: newScheme, Host: newHost, Path: value("Path", r.URL.Path), RawQuery: value("Query", r.URL.RawQuery)}
	n, _ := strconv.Atoi(strings.TrimPrefix(d.str("StatusCode"), "HTTP_"))
	http.Redirect(w, r, location.String(), n)
}
