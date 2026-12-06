package awslocal

import (
	"context"
	"time"
)

// LogEvent is an event read from a service's CloudWatch Logs storage.
type LogEvent struct {
	Group, Message string
	Timestamp      time.Time
}

type LogEventReader interface {
	ReadLogEvents(ctx context.Context, account, region string, start, end time.Time, visit func(LogEvent)) error
}
