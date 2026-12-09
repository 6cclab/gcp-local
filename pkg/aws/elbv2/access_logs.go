package elbv2

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
)

const accessLogInterval = 5 * time.Minute

type accessEntry struct {
	start, end                                                                        time.Time
	kind, balancer, client, target, group, request, agent, trace, domain, certificate string
	cipher, tlsVersion, backendStatus, actions, redirect, priority, connection        string
	status                                                                            int
	received, sent                                                                    int64
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func logAddress(s string) string {
	host, port, err := net.SplitHostPort(s)
	if err != nil {
		return dash(s)
	}
	return host + ":" + port
}

// accessLogLine emits the ALB access log fields in their documented order.
func accessLogLine(e accessEntry) string {
	q := func(s string) string { return strconv.Quote(dash(s)) }
	return strings.Join([]string{
		e.kind, e.end.UTC().Format(time.RFC3339Nano), e.balancer, logAddress(e.client), logAddress(e.target),
		"-1", "-1", "-1", strconv.Itoa(e.status), dash(e.backendStatus), strconv.FormatInt(e.received, 10), strconv.FormatInt(e.sent, 10),
		q(e.request), q(e.agent), dash(e.cipher), dash(e.tlsVersion), dash(e.group), q(e.trace), q(e.domain), q(e.certificate),
		dash(e.priority), e.start.UTC().Format(time.RFC3339Nano), q(e.actions), q(e.redirect), q(""), q(logAddress(e.target)),
		q(e.backendStatus), q(""), q(""), dash(e.connection), q(""), q(""), q(""), "127.0.0.1", "-", "-",
	}, " ") + "\n"
}

type logResponse struct {
	http.ResponseWriter
	status int
	bytes  int64
}

func (r *logResponse) Unwrap() http.ResponseWriter { return r.ResponseWriter }
func (r *logResponse) WriteHeader(code int) {
	if r.status == 0 && code >= 200 {
		r.status = code
	}
	r.ResponseWriter.WriteHeader(code)
}
func (r *logResponse) Write(p []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	n, err := r.ResponseWriter.Write(p)
	r.bytes += int64(n)
	return n, err
}

type logBatch struct {
	arn, account, region, bucket, prefix string
	end                                  time.Time
}
type logBuffer struct {
	key   string
	lines []string
}

func (s *Service) bufferAccessLog(l *socket, lb *resource, e accessEntry) {
	if lb.Attributes["access_logs.s3.enabled"] != "true" || lb.Attributes["access_logs.s3.bucket"] == "" {
		return
	}
	batch := logBatch{l.balancer, l.account, l.region, lb.Attributes["access_logs.s3.bucket"], lb.Attributes["access_logs.s3.prefix"],
		e.end.UTC().Truncate(accessLogInterval).Add(accessLogInterval)}
	s.logMu.Lock()
	defer s.logMu.Unlock()
	if s.accessLogs == nil {
		s.accessLogs = map[logBatch]*logBuffer{}
	}
	buffer := s.accessLogs[batch]
	if buffer == nil {
		prefix := strings.Trim(batch.prefix, "/")
		if prefix != "" {
			prefix += "/"
		}
		name := fmt.Sprintf("%s_elasticloadbalancing_%s_%s_%s_127.0.0.1_%s.log.gz",
			batch.account, batch.region, strings.ReplaceAll(e.balancer, "/", "."), batch.end.Format("20060102T1504Z"), id()[:8])
		buffer = &logBuffer{key: prefix + "AWSLogs/" + batch.account + "/elasticloadbalancing/" + batch.region + "/" + batch.end.Format("2006/01/02") + "/" + name}
		s.accessLogs[batch] = buffer
	}
	buffer.lines = append(buffer.lines, accessLogLine(e))
}

func (s *Service) flushAccessLogs(ctx context.Context, now time.Time) {
	if s.opts.Objects == nil || s.opts.Targets == nil {
		return
	}
	s.logMu.Lock()
	defer s.logMu.Unlock()
	for batch, buffer := range s.accessLogs {
		if now.Before(batch.end) {
			continue
		}
		var body bytes.Buffer
		zip := gzip.NewWriter(&body)
		for _, line := range buffer.lines {
			_, _ = zip.Write([]byte(line))
		}
		_ = zip.Close()
		target := "arn:aws:s3:::" + batch.bucket + "/" + buffer.key
		err := s.opts.Targets.Authorize(ctx, target, awslocal.Message{Source: batch.arn, SourceAccount: batch.account, Action: "s3:PutObject"})
		if err == nil {
			err = s.opts.Objects.PutObject(ctx, batch.account, batch.region, batch.bucket, buffer.key, body.Bytes())
		}
		if err == nil {
			delete(s.accessLogs, batch)
		} else {
			s.report(err)
		}
	}
}
