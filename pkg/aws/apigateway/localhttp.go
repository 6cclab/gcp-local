package apigateway

import (
	"context"
	"encoding/base64"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/apigateway/internal/gateway"
	"github.com/6cclab/stackyard/pkg/aws/logs"
)

func allowedIP(ip net.IP) bool { return gateway.AllowedIP(ip) }

func b64decode(s string) ([]byte, error) {
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		b, err = base64.RawStdEncoding.DecodeString(strings.TrimRight(s, "="))
	}
	return b, err
}

// ---- logs ----

// finish writes the request's access and execution logs.
func (inv *invocation) finish() {
	inv.s.requestMetrics(inv.r.Context(), inv.loc, "ApiName", str(inv.snap.api, "name"), inv.stageName, inv.w.status, inv.started)

	if inv.s.opts.Logs == nil {
		return
	}
	ctx := context.WithoutCancel(inv.r.Context())
	now := inv.s.now()
	if a := obj(inv.stage, "accessLogSettings"); a != nil && str(a, "destinationArn") != "" {
		if group, ok := gateway.LogGroupOf(str(a, "destinationArn")); ok {
			format := str(a, "format")
			if format == "" {
				format = "$context.identity.sourceIp $context.identity.caller $context.identity.user [$context.requestTime] \"$context.httpMethod $context.resourcePath $context.protocol\" $context.status $context.responseLength $context.requestId"
			}
			line := formatAccessLog(format, inv.contextValue)
			inv.s.writeLog(ctx, inv.loc, group, inv.apiID+"_"+inv.stageName, now, line)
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
			inv.s.writeLog(ctx, inv.loc, group, "execution", now, l)
		}
	}
}

func (s *Service) writeLog(ctx context.Context, loc location, group, stream string, at time.Time, line string) {
	err := s.opts.Logs.Write(ctx, loc.account, loc.region, group, stream, []logs.Event{{Timestamp: at, Message: line}})
	if err != nil {
		fmt.Printf("apigateway: write to log group %s: %v\n", group, err)
	}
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

func formatAccessLog(format string, lookup func(string) (string, bool)) string {
	return gateway.FormatAccessLog(format, lookup)
}
