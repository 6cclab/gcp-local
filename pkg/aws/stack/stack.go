// Package stack opens every aws-local service and puts them behind one edge.
// The aws-local binary, its console and the end-to-end tests all build the
// stack here, so they run the same wiring.
package stack

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"gcp-local/pkg/aws/awslocal"
	"gcp-local/pkg/aws/edge"
	"gcp-local/pkg/aws/iam"
	"gcp-local/pkg/aws/protocol"
	"gcp-local/pkg/aws/sts"
)

// Stack is the running services.
type Stack struct {
	Edge  *edge.Edge
	Creds *awslocal.Credentials
	// Tables are the services' operations by signing name, which the
	// console calls.
	Tables map[string]*protocol.Table
	// Targets carries messages between services (SNS to SQS, EventBridge
	// to Lambda); each service registers as the receiver for its ARNs.
	Targets *awslocal.Targets

	closers []func() error
	tickers []Ticker
}

// Options are what tests replace.
type Options struct {
	// Now is the services' clock; nil is time.Now.
	Now func() time.Time
}

// Open opens the state under cfg.StateDir and registers every service.
func Open(cfg *awslocal.Config, opts Options) (_ *Stack, err error) {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	s := &Stack{Tables: map[string]*protocol.Table{}, Targets: awslocal.NewTargets()}
	defer func() {
		if err != nil {
			s.Close()
		}
	}()
	if s.Creds, err = awslocal.OpenCredentials(cfg.StateDir); err != nil {
		return nil, fmt.Errorf("open credentials: %w", err)
	}
	s.closers = append(s.closers, s.Creds.Close)
	s.Edge = edge.New(s.Creds, cfg.DefaultRegion)
	for _, name := range cfg.Disabled {
		s.Edge.Disable(name)
	}

	idm := iam.Open(cfg.StateDir, s.Creds, opts.Now)
	s.closers = append(s.closers, idm.Close)
	s.add("iam", idm.Table(), idm.Handler())

	tokens := sts.New(s.Creds, idm.RoleID, opts.Now)
	s.add("sts", tokens.Table(), tokens.Handler())
	s.Edge.UnsignedActions("sts", sts.UnsignedActions...)
	return s, nil
}

func (s *Stack) add(service string, t *protocol.Table, h http.Handler, targetPrefixes ...string) {
	s.Tables[service] = t
	s.Edge.Handle(service, h, targetPrefixes...)
}

// Ticker is a service with timed work: SQS delays and visibility timeouts,
// scheduled rules, Firehose buffers. Tick does whatever is due on the
// service's clock. The stack calls it every TickEvery; tests step the clock
// and call it themselves.
type Ticker interface {
	Tick(ctx context.Context)
}

// TickEvery is how often the stack runs the services' timed work.
const TickEvery = time.Second

// Run ticks every Ticker service until ctx ends.
func (s *Stack) Run(ctx context.Context) {
	t := time.NewTicker(TickEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			for _, tk := range s.tickers {
				tk.Tick(ctx)
			}
		}
	}
}

// Close closes every service, last opened first.
func (s *Stack) Close() error {
	var errs []error
	for i := len(s.closers) - 1; i >= 0; i-- {
		errs = append(errs, s.closers[i]())
	}
	s.closers = nil
	return errors.Join(errs...)
}
