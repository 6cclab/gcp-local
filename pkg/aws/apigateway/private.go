package apigateway

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/apigateway/internal/gateway"
)

// Private REST APIs (endpointConfiguration.types PRIVATE) answer only requests
// that come through a VPC endpoint. Locally that is a request with an
// x-apigw-api-id header, or one to the {api-id}-{vpce-id}.execute-api host
// form or the {vpce-id}.execute-api.REGION.vpce.localhost name. The endpoint
// the request names has to exist in EC2, and the API's resource policy has to
// allow execute-api:Invoke, with aws:SourceVpce and aws:SourceVpc taken from
// that endpoint. Other condition keys aren't evaluated: a statement with one
// doesn't apply.

// checkEndpoint refuses a request the API's endpoint settings don't allow.
func (inv *invocation) checkEndpoint(ep gateway.Endpoint) bool {
	api := inv.snap.api
	if infoOf(inv.r).target == nil && boolean(api, "disableExecuteApiEndpoint") {
		writeMessage(inv.w, 403, "Forbidden")
		return false
	}
	if !slices.Contains(strList(obj(api, "endpointConfiguration"), "types"), "PRIVATE") {
		return true
	}
	if !ep.ViaVPCEndpoint || infoOf(inv.r).target != nil {
		writeMessage(inv.w, 403, "Forbidden")
		return false
	}
	var vpc string
	if ep.VPCE != "" {
		if lookup := inv.s.opts.VPCEndpoint; lookup != nil {
			id, ok := lookup(inv.loc.account, inv.loc.region, ep.VPCE)
			if !ok {
				writeMessage(inv.w, 403, "Forbidden")
				return false
			}
			vpc = id
		}
		inv.vpce = ep.VPCE
	}
	arn := fmt.Sprintf("arn:aws:execute-api:%s:%s:%s/%s/%s/%s", inv.loc.region, inv.loc.account, inv.apiID, inv.stageName, inv.httpMethod, strings.TrimPrefix(inv.path, "/"))
	context := map[string]string{"aws:sourcevpce": ep.VPCE, "aws:sourcevpc": vpc}
	if evaluateResourcePolicy(str(api, "policy"), arn, context) != verdictAllow {
		inv.fail("ACCESS_DENIED", "User: anonymous is not authorized to perform: execute-api:Invoke on resource: "+arn+
			" with an explicit deny in a resource-based policy or because no resource-based policy allows the execute-api:Invoke action")
		return false
	}
	return true
}

// evaluateResourcePolicy checks an API's resource policy for
// execute-api:Invoke on arn: an explicit Deny wins, then a matching Allow;
// anything else is denied. Principals aren't checked. context maps lowercase
// condition keys to the request's values.
func evaluateResourcePolicy(policy string, arn string, context map[string]string) policyVerdict {
	var p struct{ Statement any }
	if json.Unmarshal([]byte(policy), &p) != nil {
		return verdictImplicitDeny
	}
	var statements []any
	switch s := p.Statement.(type) {
	case []any:
		statements = s
	case map[string]any:
		statements = []any{s}
	}
	// "execute-api:/stage/*" stands for this API's methods.
	parts := strings.SplitN(arn, ":", 6)
	apiPrefix := strings.Join(parts[:5], ":") + ":" + strings.SplitN(parts[5], "/", 2)[0]
	verdict := verdictImplicitDeny
	for _, raw := range statements {
		st, _ := raw.(map[string]any)
		if !anyMatch(st["Action"], "execute-api:Invoke", true) {
			continue
		}
		if !resourceMatches(st["Resource"], arn, apiPrefix) {
			continue
		}
		if !conditionsHold(st["Condition"], context) {
			continue
		}
		switch st["Effect"] {
		case "Deny":
			return verdictExplicitDeny
		case "Allow":
			verdict = verdictAllow
		}
	}
	return verdict
}

func resourceMatches(value any, arn, apiPrefix string) bool {
	var patterns []string
	switch v := value.(type) {
	case string:
		patterns = []string{v}
	case []any:
		for _, x := range v {
			if p, ok := x.(string); ok {
				patterns = append(patterns, p)
			}
		}
	}
	for _, p := range patterns {
		if rest, ok := strings.CutPrefix(p, "execute-api:/"); ok {
			p = apiPrefix + "/" + rest
		}
		if wildcard(p, arn) {
			return true
		}
	}
	return false
}

// conditionsHold evaluates the string conditions of a statement.
func conditionsHold(value any, context map[string]string) bool {
	conditions, _ := value.(map[string]any)
	for op, raw := range conditions {
		op = strings.TrimSuffix(op[strings.LastIndex(op, ":")+1:], "IfExists")
		keys, _ := raw.(map[string]any)
		for key, want := range keys {
			have, known := context[strings.ToLower(key)]
			var wanted []string
			switch w := want.(type) {
			case string:
				wanted = []string{w}
			case []any:
				for _, x := range w {
					wanted = append(wanted, fmt.Sprint(x))
				}
			}
			negated := strings.HasPrefix(op, "StringNot")
			matched := false
			for _, w := range wanted {
				switch op {
				case "StringEquals", "StringNotEquals":
					matched = matched || have == w
				case "StringEqualsIgnoreCase", "StringNotEqualsIgnoreCase":
					matched = matched || strings.EqualFold(have, w)
				case "StringLike", "StringNotLike":
					matched = matched || wildcard(w, have)
				default:
					return false // an operator or key aws-local can't evaluate
				}
			}
			if !known {
				return false
			}
			if have == "" {
				// The request carries no value for the key: only a negated
				// operator holds.
				if !negated {
					return false
				}
				continue
			}
			if matched == negated {
				return false
			}
		}
	}
	return true
}
