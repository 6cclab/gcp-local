// Package dynamodb runs Amazon's DynamoDB Local in Docker behind the edge,
// and adds what it lacks: tags, point-in-time recovery settings, resource
// policies and Kinesis destinations, which the AWS provider reads. Tables,
// items, queries, transactions, TTL and streams are DynamoDB Local's own;
// aws-local proxies them.
//
// DynamoDB Local starts with the first request, so a stack that doesn't
// use DynamoDB doesn't pay for it. Its data lives under the state
// directory and survives restarts.
package dynamodb

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/local"
)

// DefaultImage is DynamoDB Local, pinned so every run uses the same one.
const DefaultImage = "amazon/dynamodb-local:3.3.2"

const (
	// TargetPrefix and StreamsPrefix are the X-Amz-Target prefixes the
	// edge routes here.
	TargetPrefix  = "DynamoDB_20120810"
	StreamsPrefix = "DynamoDBStreams_20120810"

	localPort  = "8000"
	dataMount  = "/data"
	jsonType   = "application/x-amz-json-1.0"
	maxRequest = 32 << 20
)

// KindDynamoDB labels DynamoDB Local's container.
const KindDynamoDB = "dynamodb"

// Options wires the service to the rest of aws-local.
type Options struct {
	Runtime containers.Runtime
	// Image replaces DefaultImage.
	Image string
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

// Service is DynamoDB Local and the operations aws-local adds to it.
type Service struct {
	metricSink      awslocal.MetricSink
	iteratorMu      sync.Mutex
	iterators       map[string]iteratorResource
	iteratorCleanup time.Time
	opts            Options
	stateDir        string
	stateKey        string
	dbs             *awslocal.DBs
	local           *protocol.Table // the operations served here, not by DynamoDB Local
	table           *protocol.Table // the console's: local ones plus forwarded ones
	client          *http.Client

	// DynamoDB Local: ready closes once it answers (addr set) or fails to
	// start (startErr set).
	startOnce sync.Once
	ready     chan struct{}
	addr      string
	startErr  error
	// launched is set once start asks the runtime for the container, so
	// Close removes it even if DynamoDB Local never answered: stopping
	// mid-start, or a start that failed after Docker created the container.
	launched bool

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// Open opens the service. DynamoDB Local starts with the first request.
func Open(stateDir string, opts Options) (*Service, error) {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Image == "" {
		opts.Image = DefaultImage
	}
	if err := os.MkdirAll(DataDir(stateDir), 0o755); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &Service{
		opts: opts, stateDir: stateDir, stateKey: local.StateKey(stateDir),
		dbs:    awslocal.NewDBs(stateDir, "dynamodb", migrations),
		client: &http.Client{Timeout: 5 * time.Minute},
		ready:  make(chan struct{}), ctx: ctx, cancel: cancel,
	}
	s.local = protocol.NewTable("dynamodb")
	s.registerLocal(s.local)
	s.table = s.newConsoleTable()
	if opts.Runtime != nil {
		opts.Runtime.StopAll(ctx, s.containerLabels()) // a leftover from a crash
	}
	return s, nil
}

// DataDir is where DynamoDB Local keeps its databases, one file per account
// and region ("ACCOUNT_REGION.db").
func DataDir(stateDir string) string { return filepath.Join(stateDir, "dynamodb") }

func (s *Service) containerLabels() map[string]string {
	return map[string]string{containers.LabelState: s.stateKey, containers.LabelKind: KindDynamoDB}
}

func (s *Service) containerName() string { return "aws-local-dynamodb-" + s.stateKey }

// Close stops DynamoDB Local. Its data stays on disk.
func (s *Service) Close() error {
	s.cancel()
	s.wg.Wait()
	if s.opts.Runtime != nil && s.launched {
		stop, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		s.opts.Runtime.Stop(stop, s.containerName())
	}
	return s.dbs.Close()
}

// Table is the operation table the console calls.
func (s *Service) Table() *protocol.Table { return s.table }

// wait starts DynamoDB Local if it isn't running and waits for it.
func (s *Service) wait(ctx context.Context) error {
	s.startOnce.Do(func() {
		if s.ctx.Err() != nil {
			s.startErr = errors.New("aws-local is stopping")
			close(s.ready)
			return
		}
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			if err := s.start(); err != nil {
				if s.ctx.Err() == nil {
					log.Printf("dynamodb: %v", err)
				}
				s.startErr = fmt.Errorf("DynamoDB isn't running: %v", err)
			}
			close(s.ready)
		}()
	})
	select {
	case <-s.ready:
		return s.startErr
	case <-ctx.Done():
		return errors.New("DynamoDB is still starting. The first start pulls the DynamoDB Local image, which can take a few minutes")
	}
}

func (s *Service) start() error {
	rt := s.opts.Runtime
	if rt == nil {
		return errors.New("it needs Docker, and no container runtime is set up")
	}
	var pullLog bytes.Buffer
	if err := rt.Pull(s.ctx, s.opts.Image, &pullLog); err != nil {
		return fmt.Errorf("the image %s couldn't be pulled: %v", s.opts.Image, err)
	}
	c := containers.Container{
		Image: s.opts.Image, Name: s.containerName(), Port: localPort, Labels: s.containerLabels(),
		Args:   []string{"-jar", "DynamoDBLocal.jar", "-dbPath", dataMount},
		Mounts: map[string]string{DataDir(s.stateDir): dataMount},
		// Kept after it exits, so a failed start can say what it printed;
		// Close removes it, and the next start removes a crash's leftover.
		KeepOnExit: true,
	}
	if runtime.GOOS == "linux" {
		// Docker Desktop and OrbStack map file ownership on mounts; Linux
		// doesn't, so the image's user (uid 1000) can't write a state
		// directory someone else owns. Running as the host's user doesn't
		// work either: the jar is in /home/dynamodblocal, which only uid 1000
		// can enter. Root can do both. DynamoDB Local writes one plain file
		// per account and Region, which the host can still read and, since
		// it owns the directory, delete; rootless Docker and Podman map root
		// to the host's user anyway.
		c.User = "0:0"
	}
	s.launched = true
	addr, err := rt.Start(s.ctx, c)
	if err != nil {
		return fmt.Errorf("DynamoDB Local couldn't start: %v", err)
	}
	backstop := time.NewTimer(2 * time.Minute)
	defer backstop.Stop()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		if _, status, err := s.send(s.ctx, addr, TargetPrefix+".ListTables", awslocal.DefaultAccount, awslocal.DefaultRegion, []byte(`{"Limit":1}`)); err == nil && status == http.StatusOK {
			s.addr = addr
			return nil
		}
		select {
		case <-tick.C:
		case <-backstop.C:
			return errors.New("DynamoDB Local didn't answer within 2 minutes")
		case <-s.ctx.Done():
			return s.ctx.Err()
		}
	}
}

// send posts one call to DynamoDB Local as account in region.
func (s *Service) send(ctx context.Context, addr, target, account, region string, body []byte) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+addr+"/", bytes.NewReader(body))
	if err != nil {
		return nil, 0, err
	}
	now := s.opts.Now().UTC()
	req.Header.Set("Content-Type", jsonType)
	req.Header.Set("X-Amz-Target", target)
	req.Header.Set("X-Amz-Date", now.Format("20060102T150405Z"))
	req.Header.Set("Authorization", authorization(account, region, now.Format("20060102")))
	req.Header.Set("Accept-Encoding", "identity")
	res, err := s.client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer res.Body.Close()
	data, err := io.ReadAll(res.Body)
	return data, res.StatusCode, err
}

// forward sends a call to DynamoDB Local for the caller, with ARNs in the
// caller's form on both sides. A failed call comes back as its status and
// error body, not as an error; err is for DynamoDB Local being unreachable.
func (s *Service) forward(ctx context.Context, target string, body []byte) ([]byte, int, error) {
	if err := s.wait(ctx); err != nil {
		return nil, 0, protocol.Errorf(http.StatusServiceUnavailable, "ServiceUnavailable", "%s", err.Error())
	}
	c := protocol.CallerFrom(ctx)
	data, status, err := s.send(ctx, s.addr, target, c.Account, c.Region, toLocal(body, c.Account, c.Region))
	if err != nil {
		return nil, 0, protocol.Errorf(http.StatusServiceUnavailable, "ServiceUnavailable", "DynamoDB Local didn't answer: %v", err)
	}
	return fromLocal(data, c.Account, c.Region), status, nil
}

// call forwards an operation and turns a failure into an error, for
// aws-local's own code and the console.
func (s *Service) call(ctx context.Context, target string, body []byte) ([]byte, error) {
	data, status, err := s.forward(ctx, target, body)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		code, msg := localError(data)
		return nil, protocol.Errorf(status, code, "%s", msg)
	}
	return data, nil
}

// Handler serves DynamoDB and DynamoDB Streams calls.
func (s *Service) Handler() http.Handler {
	local := protocol.JSONHandler(s.local, TargetPrefix, "1.0")
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		target := r.Header.Get("X-Amz-Target")
		prefix, op, _ := strings.Cut(target, ".")
		if prefix == TargetPrefix {
			if _, ok := s.local.Op(op); ok {
				local.ServeHTTP(w, r)
				return
			}
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, maxRequest))
		if err != nil {
			protocol.WriteJSONError(w, jsonType, protocol.Errorf(http.StatusBadRequest, "SerializationException", "Couldn't read the request: %v", err))
			return
		}
		var fields map[string]any
		if protocol.HasAuthorizer(r.Context()) {
			if err := json.Unmarshal(body, &fields); err != nil {
				protocol.WriteJSONError(w, jsonType, protocol.Errorf(http.StatusBadRequest, "SerializationException", "Couldn't decode %s: %v", op, err))
				return
			}
			if err := s.authorizeForwarded(prefix, op, fields); err != nil {
				protocol.WriteJSONError(w, jsonType, protocol.AsError(err))
				return
			}
			if err := protocol.Authorize(r.Context(), op, fields); err != nil {
				protocol.WriteJSONError(w, jsonType, protocol.AsError(err))
				return
			}
		}
		data, status, err := s.serveForwarded(r.Context(), prefix, op, target, body)
		if err != nil {
			protocol.WriteJSONError(w, jsonType, protocol.AsError(err))
			return
		}
		if fields != nil && status == http.StatusOK {
			s.recordIterator(prefix, op, fields, data)
		}
		w.Header().Set("Content-Type", jsonType)
		w.Header().Set("X-Amzn-Requestid", protocol.RequestID())
		w.Header().Set("X-Amz-Crc32", crc(data))
		w.WriteHeader(status)
		w.Write(data)
	})
}

// serveForwarded forwards a call, with what aws-local adds around
// DynamoDB Local's own handling of it.
func (s *Service) serveForwarded(ctx context.Context, prefix, op, target string, body []byte) ([]byte, int, error) {
	if prefix != TargetPrefix {
		return s.forward(ctx, target, body)
	}
	data, status, err := s.forwardOp(ctx, op, target, body)
	if err == nil && status == http.StatusOK {
		switch op {
		case "CreateTable", "DescribeTable", "UpdateTable", "DeleteTable":
			data = withWarmThroughput(data)
		}
	}
	return data, status, err
}

// forwardOp forwards a DynamoDB call, keeping what DynamoDB Local refuses
// or forgets.
func (s *Service) forwardOp(ctx context.Context, op, target string, body []byte) ([]byte, int, error) {
	switch op {
	case "GetItem", "BatchGetItem", "Query", "Scan", "TransactGetItems":
		if s.metricSink != nil {
			return s.forwardReadMetrics(ctx, target, body)
		}
	case "CreateTable":
		// DynamoDB Local refuses tags; they're kept here.
		stripped, tags, err := withoutField(body, "Tags")
		if err != nil {
			return nil, 0, protocol.Errorf(http.StatusBadRequest, "SerializationException", "The request body isn't valid JSON: %v", err)
		}
		data, status, err := s.forward(ctx, target, stripped)
		if err == nil && status == http.StatusOK && len(tags) > 0 {
			var name struct{ TableName string }
			json.Unmarshal(body, &name)
			var list []tag
			json.Unmarshal(tags, &list)
			err = s.addTags(ctx, name.TableName, list)
		}
		return data, status, err
	case "DeleteTable":
		data, status, err := s.forward(ctx, target, body)
		if err == nil && status == http.StatusOK {
			var name struct{ TableName string }
			json.Unmarshal(body, &name)
			err = s.forget(ctx, name.TableName)
		}
		return data, status, err
	}
	return s.forward(ctx, target, body)
}

func (s *Service) SetMetricSink(sink awslocal.MetricSink) { s.metricSink = sink }
