package stack

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/acm"
	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/cognito"
	"github.com/6cclab/stackyard/pkg/aws/ec2"
	"github.com/6cclab/stackyard/pkg/aws/elbv2"
	"github.com/6cclab/stackyard/pkg/aws/lambda"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
	"github.com/6cclab/stackyard/pkg/aws/s3"
)

func init() {
	register(elbv2.Name, 74, func(s *Stack) error {
		opts := elbv2.Options{Targets: s.Targets, PortBase: 48000}
		if l := Get[*lambda.Service](s, "lambda"); !slices.Contains(s.cfg.Disabled, "lambda") {
			opts.Lambda = lambdaCaller{l.Handler()}
		}
		if c := Get[*cognito.Service](s, "cognito-idp"); !slices.Contains(s.cfg.Disabled, "cognito-idp") {
			opts.Cognito = c
		}
		if s.cfg.Enabled("ec2") {
			opts.Instances = Get[*ec2.Service](s, "ec2")
		}
		if s.cfg.Enabled("acm") {
			opts.Certificate = Get[*acm.Service](s, "acm").Certificate
		}
		if s.cfg.Enabled("s3") {
			opts.Objects = Get[*s3.Service](s, "s3")
		}
		svc := elbv2.Open(s.StateDir(), s.Clock(), opts)
		s.OnClose(svc.Close)
		s.Add(elbv2.Name, svc.Table(), svc.Handler())
		s.Provide(elbv2.Name, svc)
		if slices.Contains(s.cfg.Disabled, elbv2.Name) {
			return nil
		}
		if err := svc.Restore(context.Background()); err != nil {
			return err
		}
		s.OnTick(svc)
		s.Edge.HandlePathPrefix(elbv2.AuthKeysPath, http.HandlerFunc(svc.AuthKey))
		s.Edge.HandlePath(func(path string) bool { return path == elbv2.EndpointsPath }, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet {
				w.Header().Set("Allow", http.MethodGet)
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(svc.Endpoints())
		}))
		return nil
	})
}

func (s *Stack) registerTargets(ctx context.Context, c protocol.Caller, owner string, wanted []awslocal.TargetRegistration) (time.Time, error) {
	if !s.cfg.Enabled(elbv2.Name) {
		return time.Time{}, nil
	}
	return Get[*elbv2.Service](s, elbv2.Name).ReconcileTargets(ctx, c, owner, wanted)
}

func (s *Stack) targetHealth(ctx context.Context, c protocol.Caller, owner string) (bool, bool) {
	if !s.cfg.Enabled(elbv2.Name) {
		return true, false
	}
	return Get[*elbv2.Service](s, elbv2.Name).RegisteredTargetHealth(ctx, c, owner)
}
