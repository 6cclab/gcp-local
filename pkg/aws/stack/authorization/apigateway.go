package authorization

import (
	"net/url"
	"regexp"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

var uriParam = regexp.MustCompile(`\{([^}+]+)\+?\}`)

// APIGatewayResource is the resource an API Gateway management call acts on:
// arn:aws:apigateway:REGION::PATH, the operation's URI with its path
// parameters filled in from the request. API Gateway ARNs have no account.
// Tag operations act on the tagged resource's own ARN.
func APIGatewayResource(service, operation string, caller protocol.Caller, fields map[string]any) (string, bool) {
	route, ok := apiGatewayRoutes[service][operation]
	if !ok {
		return "", false
	}
	byName := make(map[string]string, len(fields))
	for key, value := range fields {
		if text, ok := value.(string); ok {
			byName[strings.ToLower(key)] = text
		}
	}
	path, _, _ := strings.Cut(route.URI, "?")
	if strings.HasPrefix(path, "/tags/") {
		if arn := byName["resourcearn"]; arn != "" {
			return arn, true
		}
		if arn := byName["resource_arn"]; arn != "" {
			return arn, true
		}
	}
	path = uriParam.ReplaceAllStringFunc(path, func(m string) string {
		name := uriParam.FindStringSubmatch(m)[1]
		value := byName[strings.ToLower(name)]
		if value == "" {
			return "*"
		}
		return url.PathEscape(value)
	})
	return "arn:aws:apigateway:" + caller.Region + "::" + path, true
}
