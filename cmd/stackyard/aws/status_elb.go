package aws

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"

	"github.com/6cclab/stackyard/pkg/aws/elbv2"
)

func elbEndpoints(ctx context.Context, edgeURL string) ([]elbv2.Endpoint, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, edgeURL+elbv2.EndpointsPath, nil)
	if err != nil {
		return nil, err
	}
	res, err := healthClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("load balancer listener list returned HTTP %d", res.StatusCode)
	}
	var endpoints []elbv2.Endpoint
	err = json.NewDecoder(res.Body).Decode(&endpoints)
	return endpoints, err
}

func printELBEndpoints(ctx context.Context, out io.Writer, edgeURL string) {
	endpoints, err := elbEndpoints(ctx, edgeURL)
	if err != nil {
		fmt.Fprintf(out, "ELB listeners:  %v\n", err)
		return
	}
	for _, endpoint := range endpoints {
		fmt.Fprintf(out, "ELB listener:   %s  %s (%s)\n", endpoint.URL, endpoint.DNSName, endpoint.ListenerArn)
	}
}
