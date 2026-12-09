// Package stack opens every aws-local service and puts them behind one edge.
// The aws-local binary, its console and the end-to-end tests all build the
// stack here, so they run the same wiring.
//
// Each service wires itself in from its own file in this package (iam.go,
// sqs.go, ...), registering an opener in init. The order number sets the
// order they open in and are listed in: a service that sends to another
// opens after it.
package stack

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/edge"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
	"github.com/6cclab/stackyard/pkg/containers"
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

	cfg      *awslocal.Config
	opts     Options
	closers  []func() error
	tickers  []Ticker
	services map[string]any

	endpointMu sync.Mutex
	endpoint   string
}

// Options are what tests replace.
type Options struct {
	// Now is the services' clock; nil is time.Now.
	Now func() time.Time
	// Runtime runs the containers DynamoDB and Lambda need; nil is Docker.
	Runtime containers.Runtime
	// CloudFormationRandom supplies CloudFormation resource and request IDs.
	CloudFormationRandom io.Reader
	// SchedulerRandom picks a delay in nanoseconds below the supplied bound.
	SchedulerRandom func(int64) int64
}

type opener struct {
	name  string
	order int
	open  func(s *Stack) error
}

var openers []opener

// register adds a service. Called from init in each service's file.
func register(name string, order int, open func(s *Stack) error) {
	openers = append(openers, opener{name, order, open})
	sort.SliceStable(openers, func(i, j int) bool { return openers[i].order < openers[j].order })
}

// Services lists the services this build emulates, by SigV4 signing name.
func Services() []string {
	names := make([]string, len(openers))
	for i, o := range openers {
		names[i] = o.name
	}
	return names
}

// Open opens the state under cfg.StateDir and registers every service.
func Open(cfg *awslocal.Config, opts Options) (_ *Stack, err error) {
	for _, d := range cfg.Disabled {
		if !slices.Contains(Services(), d) {
			return nil, fmt.Errorf("disabled_services: aws-local has no service %q", d)
		}
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Runtime == nil {
		opts.Runtime = &containers.Docker{}
	}
	s := &Stack{Tables: map[string]*protocol.Table{}, Targets: awslocal.NewTargets(), cfg: cfg, opts: opts, services: map[string]any{}}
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
	if cfg.VerifySignatures {
		s.Edge.VerifySignatures(opts.Now)
	}
	for _, name := range cfg.Disabled {
		s.Edge.Disable(name)
	}
	for _, o := range openers {
		if err := o.open(s); err != nil {
			return nil, fmt.Errorf("open %s: %w", o.name, err)
		}
	}
	s.enableIAM()
	s.wireSSM()
	if svc, ok := Lookup[interface{ Resume(string) error }](s, "cloudformation"); ok {
		if err := svc.Resume(s.StateDir()); err != nil {
			return nil, fmt.Errorf("resume CloudFormation: %w", err)
		}
	}
	return s, nil
}

// StateDir is where services keep their state.
func (s *Stack) StateDir() string { return s.cfg.StateDir }

// Now is the services' clock.
func (s *Stack) Now() time.Time { return s.opts.Now() }

// Clock is the services' clock as a function.
func (s *Stack) Clock() func() time.Time { return s.opts.Now }

// Add serves a service on the edge and lists its operations for the console.
// A JSON protocol service also gives its X-Amz-Target prefixes.
func (s *Stack) Add(service string, t *protocol.Table, h http.Handler, targetPrefixes ...string) {
	s.Tables[service] = t
	s.Edge.Handle(service, h, targetPrefixes...)
}

// SetEndpoint records the edge's URL once it's listening.
func (s *Stack) SetEndpoint(url string) {
	s.endpointMu.Lock()
	defer s.endpointMu.Unlock()
	s.endpoint = url
}

// Endpoint is the edge's URL, for services that hand it to code they run
// (Lambda functions). It's empty until the edge listens: services read it
// when they need it, not when they open.
func (s *Stack) Endpoint() string {
	s.endpointMu.Lock()
	defer s.endpointMu.Unlock()
	return s.endpoint
}

// Runtime runs the services' containers.
func (s *Stack) Runtime() containers.Runtime { return s.opts.Runtime }

// Provide records an opened service, for services that open after it.
func (s *Stack) Provide(name string, svc any) { s.services[name] = svc }

// Get returns a service an earlier opener provided. It panics when there is
// none: openers run in a fixed order, so that's a wiring mistake.
func Get[T any](s *Stack, name string) T {
	svc, ok := s.services[name].(T)
	if !ok {
		panic(fmt.Sprintf("stack: %s isn't open yet, or isn't a %T", name, svc))
	}
	return svc
}

// Lookup returns a service some opener provided, and whether it is there
// and is a T. Call it when a request arrives, not when a service opens:
// openers run in a fixed order, so a service opening earlier may not see
// one that opens later.
func Lookup[T any](s *Stack, name string) (T, bool) {
	svc, ok := s.services[name].(T)
	return svc, ok
}

// OnClose closes something when the stack closes, last added first.
func (s *Stack) OnClose(f func() error) { s.closers = append(s.closers, f) }

// OnTick runs t's timed work on the stack's ticks.
func (s *Stack) OnTick(t Ticker) { s.tickers = append(s.tickers, t) }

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
			s.Tick(ctx)
		}
	}
}

// Tick runs every service's timed work once, on the service clock. Tests
// step the clock and call it.
func (s *Stack) Tick(ctx context.Context) {
	for _, tk := range s.tickers {
		tk.Tick(ctx)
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
