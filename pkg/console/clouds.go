package console

import (
	"context"
	"net/http"
	"sync"

	"gcp-local/pkg/aws/awslocal"
	"gcp-local/pkg/gcp/gcplocal"
	"gcp-local/pkg/local"
)

// Cloud is one of the two consoles, as the picker in the top bar lists it.
type Cloud struct {
	Name    string `json:"name"`          // gcp or aws
	Title   string `json:"title"`         // GCP or AWS
	Current bool   `json:"current"`       // the console that answered
	Running bool   `json:"running"`       // whether its binary is up
	URL     string `json:"url,omitempty"` // its console, when it's up
	Command string `json:"command"`       // what starts it
	Prefix  string `json:"-"`             // where its console is served
	state   func() (*local.RunState, error)
	service string // the run state's service that serves the console
	health  string // that service's health path
}

// knownClouds are the two consoles, GCP first.
func knownClouds() []Cloud {
	return []Cloud{
		{Name: "gcp", Title: "GCP", Command: "gcp-local start", Prefix: "/_gcp-local/", state: gcplocal.ReadRunState, service: "gateway", health: gcplocal.HealthPath},
		{Name: "aws", Title: "AWS", Command: "aws-local start", Prefix: awslocal.ConsolePrefix, state: func() (*local.RunState, error) {
			return local.ReadRunState(awslocal.RunStatePath())
		}, service: "edge", health: awslocal.HealthPath},
	}
}

// Clouds answers GET api/v1/clouds: both clouds, this one with the URL the
// request came in on, the other with the URL in its run state when its
// health endpoint answers with the pid recorded there (a pid alone may
// belong to something else by now).
type Clouds struct {
	// Self is the cloud this console is for: gcp or aws.
	Self string
	// Known replaces the two clouds' definitions; tests set it.
	known []Cloud
}

// List describes both clouds. host is how the request reached this console
// (r.Host), scheme is http or https.
func (c *Clouds) List(ctx context.Context, scheme, host string) []Cloud {
	clouds := c.known
	if clouds == nil {
		clouds = knownClouds()
	}
	var wg sync.WaitGroup
	for i := range clouds {
		cl := &clouds[i]
		cl.Current = cl.Name == c.Self
		if cl.Current {
			cl.Running, cl.URL = true, scheme+"://"+host+cl.Prefix
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			rs, err := cl.state()
			if err != nil || rs == nil {
				return
			}
			base := rs.URL(cl.service)
			if base == "" {
				return
			}
			if h, ok := ProbeHealth(ctx, base+cl.health); ok && h.PID == rs.PID {
				cl.Running, cl.URL = true, base+cl.Prefix
			}
		}()
	}
	wg.Wait()
	return clouds
}

// ServeHTTP writes the list.
func (c *Clouds) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	WriteJSON(w, c.List(r.Context(), scheme, r.Host))
}
