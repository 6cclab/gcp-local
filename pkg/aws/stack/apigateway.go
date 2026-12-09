package stack

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"

	"github.com/6cclab/stackyard/pkg/aws/acm"
	"github.com/6cclab/stackyard/pkg/aws/apigateway"
	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/ec2"
	"github.com/6cclab/stackyard/pkg/aws/lambda"
	"github.com/6cclab/stackyard/pkg/aws/logs"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

// lambdaCaller invokes a Lambda function for API Gateway through Lambda's own
// handler, in-process, so a function's error comes back with its payload (the
// Lambda service's InvokeTarget turns that into a bare error).
type lambdaCaller struct{ h http.Handler }

func (l lambdaCaller) Invoke(ctx context.Context, functionARN string, payload []byte) ([]byte, string, error) {
	arn, err := awslocal.ParseARN(functionARN)
	if err != nil {
		return nil, "", err
	}
	ctx = protocol.WithCaller(ctx, protocol.Caller{Account: arn.Account, Region: arn.Region})
	req := httptest.NewRequest(http.MethodPost, "/2015-03-31/functions/"+url.PathEscape(functionARN)+"/invocations", bytes.NewReader(payload)).WithContext(ctx)
	rec := httptest.NewRecorder()
	l.h.ServeHTTP(rec, req)
	res := rec.Result()
	body, _ := io.ReadAll(res.Body)
	if res.StatusCode >= 300 {
		var e struct{ Message string }
		_ = json.Unmarshal(body, &e)
		return nil, "", fmt.Errorf("Lambda answered %d: %s", res.StatusCode, e.Message)
	}
	return body, res.Header.Get("X-Amz-Function-Error"), nil
}

func init() {
	// API Gateway opens after Lambda. It looks up Lambda, Cognito and the
	// edge when a request arrives, not here.
	register("apigateway", 64, func(s *Stack) error {
		svc := apigateway.Open(s.StateDir(), apigateway.Options{
			Now: s.Clock(), Endpoint: s.Endpoint, Logs: Get[*logs.Service](s, "logs"),
			Lambda: func() apigateway.Lambda {
				if l, ok := Lookup[*lambda.Service](s, "lambda"); ok {
					return lambdaCaller{l.Handler()}
				}
				return nil
			},
			Verifier: func() awslocal.TokenVerifier {
				if v, ok := Lookup[awslocal.TokenVerifier](s, "cognito-idp"); ok {
					return v
				}
				return nil
			},
			Edge: func() http.Handler { return s.Edge },
			// VPC links reach aws-local's load balancers and Cloud Map services.
			Targets: s.privateTargets,
			// ACM certificates are publicly trusted in AWS: API Gateway trusts
			// the account's local ACM CA, which signs them here.
			TrustedRoots: func(account string) []*x509.Certificate {
				if a, ok := Lookup[*acm.Service](s, "acm"); ok && s.cfg.Enabled("acm") {
					if ca, err := a.AuthorityCertificate(account); err == nil && ca != nil {
						return []*x509.Certificate{ca}
					}
				}
				return nil
			},
			// A private API checks the VPC endpoint a request names against EC2.
			// Without EC2 there is nothing to check against: any endpoint is accepted.
			VPCEndpoint: func(account, region, id string) (string, bool) {
				if e, ok := Lookup[*ec2.Service](s, "ec2"); ok {
					return e.VPCEndpointVPC(account, region, id)
				}
				return "", true
			},
		})
		s.OnClose(svc.Close)
		s.Add("apigateway", svc.Table(), svc.Handler())
		s.Provide("apigateway-shared", svc)
		s.Provide("apigateway", svc)
		return nil
	})
}

func init() {
	register("apigatewayv2", 65, func(s *Stack) error {
		svc := Get[*apigateway.Service](s, "apigateway-shared")
		s.Add("apigatewayv2", svc.HTTPTable(), svc.HTTPHandler())
		s.Provide("apigatewayv2", svc)
		s.OnTick(svc)
		svc.RegisterGateways(s.Edge, !slices.Contains(s.cfg.Disabled, "apigateway"), !slices.Contains(s.cfg.Disabled, "apigatewayv2"))
		return nil
	})
}
