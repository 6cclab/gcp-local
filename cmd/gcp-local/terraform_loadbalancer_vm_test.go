package main

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

func init() {
	examples = append(examples, example{
		dir: "loadbalancer-vm", files: []string{"main.tf"}, resources: 22,
		imports: []importCheck{
			{"google_compute_instance_group.web", "projects/my-project/zones/europe-west1-b/instanceGroups/lb-vm-group", []string{`"http"`}},
			{"google_compute_health_check.web", "projects/my-project/global/healthChecks/lb-vm-health", []string{`"/health"`}},
			{"google_compute_backend_service.web", "projects/my-project/global/backendServices/lb-vm-backend", []string{`"GENERATED_COOKIE"`}},
			{"google_compute_url_map.web", "projects/my-project/global/urlMaps/lb-vm-web", []string{`"/inventory/{item}"`}},
			{"google_compute_ssl_certificate.web", "projects/my-project/global/sslCertificates/lb-vm-cert", []string{"lb-vm-cert", "expire_time", "(sensitive value)"}},
			{"google_compute_target_https_proxy.web", "projects/my-project/global/targetHttpsProxies/lb-vm-proxy", []string{"lb-vm-cert"}},
			{"google_compute_global_forwarding_rule.web", "projects/my-project/global/forwardingRules/lb-vm-https", []string{"lb-vm-proxy"}},
		},
		leftURL: func(base int) string {
			return fmt.Sprintf("http://localhost:%d/compute/v1/projects/my-project/global/urlMaps", base+8)
		},
		listKey:    "items",
		afterApply: checkVMForwardingRule,
	})
}

func checkVMForwardingRule(t *testing.T, base int, output func(string) string) {
	t.Helper()
	list, err := http.Get(fmt.Sprintf("http://localhost:%d/_gcp-local/load-balancers?project=my-project", base+8))
	if err != nil {
		t.Fatal(err)
	}
	defer list.Body.Close()
	var service struct {
		LoadBalancers []struct{ ForwardingRule, URL string }
	}
	if err := json.NewDecoder(list.Body).Decode(&service); err != nil {
		t.Fatal(err)
	}
	var endpoint string
	for _, lb := range service.LoadBalancers {
		if lb.ForwardingRule == "lb-vm-https" {
			endpoint = lb.URL
		}
	}
	if endpoint == "" {
		t.Fatal("VM forwarding rule has no listener")
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM([]byte(strings.ReplaceAll(output("certificate"), "|", "\n"))) {
		t.Fatal("invalid Terraform certificate output")
	}
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots}}}
	defer client.CloseIdleConnections()
	req, err := http.NewRequest(http.MethodOptions, endpoint+"/tenant/items/one", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Origin", "https://shop.example.com")
	req.Header.Set("Access-Control-Request-Method", "GET")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 204 || resp.Header.Get("Access-Control-Allow-Origin") != "https://shop.example.com" {
		t.Fatalf("preflight returned %d with headers %v", resp.StatusCode, resp.Header)
	}
}
