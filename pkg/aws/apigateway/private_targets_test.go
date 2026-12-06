package apigateway

import (
	"net/url"
	"testing"
)

func TestPickInstance(t *testing.T) {
	instances := []Instance{{ID: "c"}, {ID: "a"}, {ID: "b"}}
	for _, tc := range []struct {
		random float64
		want   string
	}{{0, "a"}, {0.32, "a"}, {0.34, "b"}, {0.5, "b"}, {0.67, "c"}, {0.999, "c"}, {1, "c"}, {-1, "a"}} {
		got, ok := pickInstance(instances, func() float64 { return tc.random })
		if !ok || got.ID != tc.want {
			t.Errorf("random %v picked %q, want %q", tc.random, got.ID, tc.want)
		}
	}
	if _, ok := pickInstance(nil, func() float64 { return 0 }); ok {
		t.Error("picked an instance from none")
	}
	if instances[0].ID != "c" {
		t.Error("the caller's list was reordered")
	}
}

func TestListenerOnPort(t *testing.T) {
	listeners := []Listener{{ARN: "http", Port: 80}, {ARN: "tcp", Port: 8080}}
	if l, ok := listenerOnPort(listeners, 8080); !ok || l.ARN != "tcp" {
		t.Errorf("port 8080 = %+v %v", l, ok)
	}
	if _, ok := listenerOnPort(listeners, 443); ok {
		t.Error("found a listener on 443")
	}
	if _, ok := listenerOnPort(nil, 80); ok {
		t.Error("found a listener on a load balancer with none")
	}
}

func TestURIPort(t *testing.T) {
	for uri, want := range map[string]int{
		"http://host/x": 80, "https://host/x": 443, "http://host:8080/x": 8080, "https://host:8443": 8443, "http://[::1]:9000/": 9000,
	} {
		u, err := url.Parse(uri)
		if err != nil {
			t.Fatal(err)
		}
		if got := uriPort(u); got != want {
			t.Errorf("%s = %d, want %d", uri, got, want)
		}
	}
}

func TestPrivateKind(t *testing.T) {
	for uri, want := range map[string]string{
		"arn:aws:elasticloadbalancing:us-east-1:000000000000:listener/net/nlb/abc/def":  "listener",
		"arn:aws:elasticloadbalancing:us-east-1:000000000000:listener/app/alb/abc/def":  "listener",
		"arn:aws:elasticloadbalancing:us-east-1:000000000000:loadbalancer/net/nlb/abc":  "",
		"arn:aws:servicediscovery:us-east-1:000000000000:service/srv-0123456789abcdef":  "cloudmap",
		"arn:aws:servicediscovery:us-east-1:000000000000:namespace/ns-0123456789abcdef": "",
		"http://10.0.0.1:8080": "", "": "",
	} {
		if got := privateKind(uri); got != want {
			t.Errorf("%q = %q, want %q", uri, got, want)
		}
	}
}
