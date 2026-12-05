package awslocal

import (
	"context"
	"fmt"
	"strings"
	"sync"
)

// Message is what one service hands another: an SNS notification for a
// queue, an EventBridge event for a Lambda function, an S3 event for a topic.
type Message struct {
	// Body is the payload, as the target receives it: the SQS message body,
	// the Lambda event, the Firehose record.
	Body []byte
	// Attributes are message attributes where the target has them (SQS, SNS).
	Attributes map[string]string
	// Source is the ARN of the sender, for targets that record it
	// (SQS's SenderId, an SNS subscription's topic).
	Source        string
	SourceAccount string
	RoleARN       string
	Action        string
	// GroupID and DeduplicationID are for FIFO queues and topics.
	GroupID         string
	DeduplicationID string
}

// Receiver takes messages sent to a resource it holds, named by ARN.
type Receiver interface {
	Receive(ctx context.Context, arn string, m Message) error
}

// Targets routes messages between services by the service in the target's
// ARN (arn:aws:SERVICE:region:account:...). Each service registers itself as
// a receiver and holds the Targets to send. A service that isn't running
// makes delivery to its resources fail with an error naming it.
type Targets struct {
	mu        sync.RWMutex
	receivers map[string]Receiver
	authorize func(context.Context, string, Message) error
}

// NewTargets returns an empty router.
func NewTargets() *Targets { return &Targets{receivers: map[string]Receiver{}} }

// Register makes r the receiver for ARNs of service ("sqs", "sns", "lambda").
func (t *Targets) Register(service string, r Receiver) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.receivers[service] = r
}

// SetAuthorizer installs the delivery authorization hook.
func (t *Targets) SetAuthorizer(authorize func(context.Context, string, Message) error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.authorize = authorize
}

// Authorize checks a delivery without invoking the target.
func (t *Targets) Authorize(ctx context.Context, arn string, m Message) error {
	t.mu.RLock()
	authorize := t.authorize
	t.mu.RUnlock()
	if authorize == nil {
		return nil
	}
	return authorize(ctx, arn, m)
}

// Send delivers m to the resource arn names.
func (t *Targets) Send(ctx context.Context, arn string, m Message) error {
	a, err := ParseARN(arn)
	if err != nil {
		return err
	}
	t.mu.RLock()
	r, ok := t.receivers[a.Service]
	t.mu.RUnlock()
	if !ok {
		return fmt.Errorf("can't deliver to %s: aws-local doesn't run %s", arn, a.Service)
	}
	if err := t.Authorize(ctx, arn, m); err != nil {
		return err
	}
	return r.Receive(ctx, arn, m)
}

// ARN is a parsed Amazon Resource Name.
type ARN struct {
	Partition, Service, Region, Account, Resource string
}

func (a ARN) String() string {
	return strings.Join([]string{"arn", a.Partition, a.Service, a.Region, a.Account, a.Resource}, ":")
}

// ParseARN splits arn:PARTITION:SERVICE:REGION:ACCOUNT:RESOURCE.
func ParseARN(s string) (ARN, error) {
	parts := strings.SplitN(s, ":", 6)
	if len(parts) != 6 || parts[0] != "arn" || parts[2] == "" {
		return ARN{}, fmt.Errorf("%q isn't an ARN", s)
	}
	return ARN{Partition: parts[1], Service: parts[2], Region: parts[3], Account: parts[4], Resource: parts[5]}, nil
}

// MakeARN builds an ARN in the aws partition.
func MakeARN(service, region, account, resource string) string {
	return ARN{Partition: "aws", Service: service, Region: region, Account: account, Resource: resource}.String()
}
