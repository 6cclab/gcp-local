package apigateway

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"regexp"
	"strings"
	"syscall"
	"time"

	"gcp-local/pkg/aws/logs"
)

// networkRuleError is an HTTP integration refused by aws-local's network
// rule: a call from a local run may only reach this machine and private
// networks.
type networkRuleError struct{ host, ip string }

func (e *networkRuleError) Error() string {
	return fmt.Sprintf("aws-local only lets API Gateway integrations call local and private addresses, and %s is %s, which isn't one.", e.host, e.ip)
}

// allowedIP reports whether an integration may connect to ip: loopback,
// private (10/8, 172.16/12, 192.168/16, fc00::/7), link-local and unspecified
// addresses.
func allowedIP(ip net.IP) bool {
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsUnspecified()
}

// newLocalClient makes the HTTP client integrations use. The rule is checked
// on the address each connection is made to, after DNS, so a name can't
// point past it. Redirects aren't followed: the backend's answer is the
// response.
func newLocalClient() *http.Client {
	dialer := &net.Dialer{
		Timeout: 10 * time.Second,
		Control: func(network, address string, _ syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return err
			}
			if ip := net.ParseIP(host); ip == nil || !allowedIP(ip) {
				return &networkRuleError{host: host, ip: host}
			}
			return nil
		},
	}
	return &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				return dialer.DialContext(ctx, network, addr)
			},
			TLSHandshakeTimeout: 10 * time.Second,
			DisableKeepAlives:   true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func b64decode(s string) ([]byte, error) {
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		b, err = base64.RawStdEncoding.DecodeString(strings.TrimRight(s, "="))
	}
	return b, err
}

// ---- logs ----

var contextRef = regexp.MustCompile(`\$\{?context\.([A-Za-z0-9_.]+)\}?`)

// formatAccessLog fills an accessLogSettings format: $context.name and
// ${context.name} become the request's values, "-" when there is none.
func formatAccessLog(format string, lookup func(string) (string, bool)) string {
	return contextRef.ReplaceAllStringFunc(format, func(m string) string {
		name := contextRef.FindStringSubmatch(m)[1]
		if v, ok := lookup(name); ok && v != "" {
			return v
		}
		return "-"
	})
}

// finish writes the request's access and execution logs.
func (inv *invocation) finish() {
	if inv.s.opts.Logs == nil {
		return
	}
	ctx := context.WithoutCancel(inv.r.Context())
	now := inv.s.now()
	if a := obj(inv.stage, "accessLogSettings"); a != nil && str(a, "destinationArn") != "" {
		if group, ok := logGroupOf(str(a, "destinationArn")); ok {
			format := str(a, "format")
			if format == "" {
				format = "$context.identity.sourceIp $context.identity.caller $context.identity.user [$context.requestTime] \"$context.httpMethod $context.resourcePath $context.protocol\" $context.status $context.responseLength $context.requestId"
			}
			line := formatAccessLog(format, inv.contextValue)
			inv.writeLog(ctx, group, inv.apiID+"_"+inv.stageName, now, line)
		}
	}
	level := inv.methodLogLevel()
	if level == "INFO" || level == "ERROR" && inv.w.status >= 400 {
		group := "API-Gateway-Execution-Logs_" + inv.apiID + "/" + inv.stageName
		lines := []string{
			fmt.Sprintf("(%s) Starting execution for request: %s", inv.requestID, inv.requestID),
			fmt.Sprintf("(%s) HTTP Method: %s, Resource Path: %s", inv.requestID, inv.httpMethod, inv.path),
		}
		if inv.errorType != "" {
			lines = append(lines, fmt.Sprintf("(%s) Gateway response type: %s with status code: %d", inv.requestID, inv.errorType, inv.w.status))
		}
		lines = append(lines, fmt.Sprintf("(%s) Method completed with status: %d", inv.requestID, inv.w.status))
		for _, l := range lines {
			inv.writeLog(ctx, group, "execution", now, l)
		}
	}
}

func (inv *invocation) writeLog(ctx context.Context, group, stream string, at time.Time, line string) {
	err := inv.s.opts.Logs.Write(ctx, inv.loc.account, inv.loc.region, group, stream, []logs.Event{{Timestamp: at, Message: line}})
	if err != nil {
		fmt.Printf("apigateway: write to log group %s: %v\n", group, err)
	}
}

// logGroupOf is the log group a CloudWatch Logs ARN names.
func logGroupOf(arn string) (string, bool) {
	parts := strings.SplitN(arn, ":", 7)
	if len(parts) < 7 || parts[2] != "logs" || parts[5] != "log-group" {
		return "", false
	}
	return strings.TrimSuffix(parts[6], ":*"), true
}

// methodLogLevel is the stage's logging level for the method: its own
// setting, else the one for every method.
func (inv *invocation) methodLogLevel() string {
	settings := obj(inv.stage, "methodSettings")
	for _, key := range []string{strings.TrimPrefix(inv.resource.Path, "/") + "/" + inv.httpMethod, "*/*"} {
		if s := obj(settings, key); s != nil {
			if l := str(s, "loggingLevel"); l != "" && l != "OFF" {
				return l
			}
		}
	}
	return ""
}

var _ = json.Marshal
