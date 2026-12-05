package stack

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"

	"gcp-local/pkg/aws/cognito"
	"gcp-local/pkg/aws/elbv2"
	"gcp-local/pkg/aws/lambda"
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
