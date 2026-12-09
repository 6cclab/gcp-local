package functions

import (
	"context"
	"strconv"

	"cloud.google.com/go/functions/apiv2/functionspb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/gcp/logging"
)

func functionLimits(sc *functionspb.ServiceConfig) (int64, string, error) {
	var memory int64
	var cpus string
	if value := sc.GetAvailableMemory(); value != "" {
		q, err := resource.ParseQuantity(value)
		if err != nil || q.Sign() <= 0 || q.Value() <= 0 {
			return 0, "", status.Errorf(codes.InvalidArgument, "Invalid available memory %q.", value)
		}
		memory = q.Value()
	}
	if value := sc.GetAvailableCpu(); value != "" {
		q, err := resource.ParseQuantity(value)
		if err != nil || q.Sign() <= 0 {
			return 0, "", status.Errorf(codes.InvalidArgument, "Invalid available CPU %q.", value)
		}
		cpus = strconv.FormatFloat(q.AsApproximateFloat64(), 'f', -1, 64)
	}
	minimum, maximum, concurrency := sc.GetMinInstanceCount(), sc.GetMaxInstanceCount(), sc.GetMaxInstanceRequestConcurrency()
	if maximum == 0 {
		maximum = 100
	}
	if minimum < 0 || maximum < 0 || minimum > maximum {
		return 0, "", status.Error(codes.InvalidArgument, "Minimum instance count must be between zero and maximum instance count.")
	}
	if concurrency < 0 || concurrency > 1000 {
		return 0, "", status.Error(codes.InvalidArgument, "Maximum instance request concurrency must be between 1 and 1000.")
	}
	return memory, cpus, nil
}

func (s *Service) instanceRequest(n functionName, rec *record) containers.Request {
	sc := rec.fn.GetServiceConfig()
	memory, cpus, _ := functionLimits(sc)
	return containers.Request{
		Label:        "Function " + n.ID,
		Version:      sc.GetRevision(),
		Concurrency:  int(sc.GetMaxInstanceRequestConcurrency()),
		MaxInstances: int(sc.GetMaxInstanceCount()),
		MinInstances: int(sc.GetMinInstanceCount()),
		Container: func(ctx context.Context) (containers.Container, error) {
			env, err := s.containerEnv(ctx, n, rec.fn)
			if err != nil {
				return containers.Container{}, err
			}
			c := containers.Container{
				Image: rec.image, Name: containerName(s.stateKey, n), Env: env,
				Labels:   map[string]string{containers.LabelState: s.stateKey, containers.LabelKind: containers.KindFunction, "gcp-local.function": n.String()},
				Platform: "linux/amd64", // the buildpacks builder only makes amd64 images
				Memory:   memory, CPUs: cpus,
			}
			if s.opts.Logs != nil {
				src := functionSource(n, rec.fn)
				c.Stdout = logging.OutputWriter(s.opts.Logs, s.opts.Now, src, "stdout")
				c.Stderr = logging.OutputWriter(s.opts.Logs, s.opts.Now, src, "stderr")
			}
			return c, nil
		},
	}
}

func (s *Service) warmInstances(ctx context.Context) {
	s.mu.Lock()
	pending := map[string]containers.Request{}
	for _, db := range s.dbs {
		records, _ := s.listLocked(db, "")
		for _, rec := range records {
			if rec.fn.State != functionspb.Function_ACTIVE || rec.image == "" || rec.fn.GetServiceConfig().GetMinInstanceCount() == 0 {
				continue
			}
			if n, err := parseFunctionName(rec.fn.Name); err == nil {
				pending[n.String()] = s.instanceRequest(n, rec)
			}
		}
	}
	s.mu.Unlock()
	for name, req := range pending {
		_ = s.pool.Warm(ctx, name, req)
	}
}
