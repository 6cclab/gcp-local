package functions

import (
	"context"
	"net/http"
	"testing"
	"time"

	"cloud.google.com/go/functions/apiv2/functionspb"
	"cloud.google.com/go/iam/apiv1/iampb"

	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/gcp/iamcheck"
	"github.com/6cclab/stackyard/pkg/gcp/oidc"
	"github.com/6cclab/stackyard/pkg/gcp/run"
)

func receive[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(30 * time.Second):
		t.Fatal("timed out waiting for request")
		var zero T
		return zero
	}
}

func TestFunctionAdmission(t *testing.T) {
	waiting := make(chan chan time.Time, 1)
	e := newEnvWith(t, func(_ string, opts *Options) {
		opts.After = func(d time.Duration) <-chan time.Time {
			if d != 10*time.Second {
				t.Errorf("pending duration: %s", d)
			}
			expire := make(chan time.Time, 1)
			waiting <- expire
			return expire
		}
	})
	entered, release := make(chan struct{}, 2), make(chan struct{})
	e.rt.Handler = func(c containers.Container) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			entered <- struct{}{}
			select {
			case <-release:
			case <-r.Context().Done():
			}
			w.WriteHeader(http.StatusNoContent)
		})
	}
	f := httpFunction(e.upload(map[string]string{"index.js": "x"}))
	sc := f.ServiceConfig
	sc.MinInstanceCount, sc.MaxInstanceCount, sc.MaxInstanceRequestConcurrency = 1, 1, 2
	sc.AvailableMemory, sc.AvailableCpu = "512Mi", "500m"
	deployed := e.deploy("limited", f)
	e.svc.Tick(context.Background())
	e.rt.Mu.Lock()
	started := append([]containers.Container(nil), e.rt.Started...)
	e.rt.Mu.Unlock()
	if len(started) != 1 || started[0].Memory != 512*1024*1024 || started[0].CPUs != "0.5" {
		t.Fatalf("warm container limits: %+v", started)
	}
	results := make(chan int, 3)
	call := func() {
		res, err := http.Get(deployed.Url)
		if err != nil {
			results <- 0
			return
		}
		res.Body.Close()
		results <- res.StatusCode
	}
	go call()
	go call()
	receive(t, entered)
	receive(t, entered)
	go call()
	receive(t, waiting) <- e.svc.opts.Now().Add(10 * time.Second)
	if code := receive(t, results); code != http.StatusTooManyRequests {
		t.Errorf("over capacity: %d", code)
	}
	close(release)
	for range 2 {
		if code := receive(t, results); code != http.StatusNoContent {
			t.Errorf("admitted request: %d", code)
		}
	}
}

func TestFunctionIngressAndInvoker(t *testing.T) {
	var signer *oidc.Signer
	e := newEnvWith(t, func(dir string, opts *Options) {
		var err error
		signer, err = oidc.Open(dir, opts.Now)
		if err != nil {
			t.Fatal(err)
		}
		opts.Invoker = iamcheck.New(iamcheck.Options{StateDir: dir})
		t.Cleanup(func() { opts.Invoker.Close() })
		opts.IDTokens, opts.InternalKey = signer, "internal-test-key"
	})
	f := httpFunction(e.upload(map[string]string{"index.js": "x"}))
	f.ServiceConfig.IngressSettings = functionspb.ServiceConfig_ALLOW_INTERNAL_ONLY
	deployed := e.deploy("private", f)
	const email = "caller@my-project.iam.gserviceaccount.com"
	if _, err := e.svc.SetIamPolicy(context.Background(), &iampb.SetIamPolicyRequest{Resource: deployed.ServiceConfig.Service, Policy: &iampb.Policy{
		Bindings: []*iampb.Binding{{Role: "roles/run.invoker", Members: []string{"serviceAccount:" + email}}},
	}}); err != nil {
		t.Fatal(err)
	}
	internal := run.InternalClient(nil, e.svc.opts.InternalKey, e.srv.URL)
	token := signer.IDToken(email, deployed.Url, e.svc.opts.Now())
	call := func(client *http.Client, url, host, token string, want int) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, url, nil)
		req.Host = host
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if res.StatusCode != want {
			t.Errorf("%s got %d, want %d", url, res.StatusCode, want)
		}
	}
	call(http.DefaultClient, deployed.Url, "", token, http.StatusNotFound)
	call(internal, deployed.Url, "", "", http.StatusForbidden)
	call(internal, deployed.Url, "", token, http.StatusOK)
	n, _ := parseFunctionName(deployed.Name)
	host := functionHost(n)
	call(internal, e.srv.URL+"/hello", host, signer.IDToken(email, "https://"+host, e.svc.opts.Now()), http.StatusOK)
}
