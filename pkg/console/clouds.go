package console

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/github/githublocal"
	"github.com/6cclab/stackyard/pkg/local"
)

// Cloud is one of the consoles, as the picker in the top bar lists it.
type Cloud struct {
	Name    string `json:"name"`          // gcp, aws or github
	Title   string `json:"title"`         // GCP, AWS or GitHub
	Current bool   `json:"current"`       // the console that answered
	Running bool   `json:"running"`       // whether its binary is up
	URL     string `json:"url,omitempty"` // its console, when it's up
	Command string `json:"command"`       // what starts it
	// Scopes is where its console can open, as that console's own API
	// lists them: GCP's {"projects", "default"}, AWS's {"accounts",
	// "defaultAccount", "defaultRegion"}, GitHub's {"repositories"}.
	// Absent while it isn't running.
	Scopes  json.RawMessage `json:"scopes,omitempty"`
	Prefix  string          `json:"-"` // where its console is served
	scopes  string          // the console API path that lists them
	state   func() (*local.RunState, error)
	service string // the run state's service that serves the console
	health  string // that service's health path
}

// knownClouds are the consoles: GCP, AWS, then GitHub.
func knownClouds() []Cloud {
	return []Cloud{
		{Name: "gcp", Title: "GCP", Command: "stackyard gcp start", Prefix: "/_gcp-local/", scopes: "projects", state: gcplocal.ReadRunState, service: "gateway", health: gcplocal.HealthPath},
		{Name: "aws", Title: "AWS", Command: "stackyard aws start", Prefix: awslocal.ConsolePrefix, scopes: "accounts", state: func() (*local.RunState, error) {
			return local.ReadRunState(awslocal.RunStatePath())
		}, service: "edge", health: awslocal.HealthPath},
		{Name: "github", Title: "GitHub", Command: "stackyard github start", Prefix: githublocal.ConsolePrefix, scopes: "repositories", state: githublocal.ReadRunState,
			service: githublocal.ServerService, health: githublocal.HealthPath},
	}
}

// Clouds answers GET api/v1/clouds: every cloud, this one with the URL the
// request came in on, the others with the URL in their run state when their
// health endpoint answers with the pid recorded there (a pid alone may
// belong to something else by now).
type Clouds struct {
	// Self is the cloud this console is for: gcp, aws or github.
	Self string
	// SelfScopes lists this cloud's projects or accounts, in the shape its
	// console API answers them.
	SelfScopes func() (any, error)
	// Known replaces the clouds' definitions; tests set it.
	known []Cloud
	// on says whether a cloud is turned on in stackyard's config; tests
	// replace it.
	on func(cloud string) bool
}

// List describes every cloud people use here: this one, the ones running,
// and the ones turned on (`stackyard config clouds`), so a cloud nobody
// turned on stays out of the way. host is how the request reached this
// console (r.Host), scheme is http or https. front is the address of
// stackyard's console when the request came through it (FrontHeader): every
// running cloud's URL is then there, so links stay on that one address.
func (c *Clouds) List(ctx context.Context, scheme, host, front string) []Cloud {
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
			if c.SelfScopes != nil {
				if v, err := c.SelfScopes(); err == nil {
					cl.Scopes, _ = json.Marshal(v)
				}
			}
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
				cl.Scopes = fetchScopes(ctx, cl.URL+"api/v1/"+cl.scopes)
			}
		}()
	}
	wg.Wait()
	if front != "" {
		for i := range clouds {
			if clouds[i].Running {
				clouds[i].URL = front + clouds[i].Prefix
			}
		}
	}
	on := c.on
	if on == nil {
		on = turnedOn
	}
	shown := clouds[:0]
	for _, cl := range clouds {
		if cl.Current || cl.Running || on(cl.Name) {
			shown = append(shown, cl)
		}
	}
	return shown
}

// turnedOn reads stackyard's config; an unreadable one turns on only gcp,
// as no config does.
func turnedOn(cloud string) bool {
	cfg, err := local.ReadStackyardConfig()
	if err != nil {
		return cloud == "gcp"
	}
	return cfg.On(cloud)
}

// fetchScopes reads another console's list of projects or accounts, or
// nothing if it doesn't answer with JSON.
func fetchScopes(ctx context.Context, url string) json.RawMessage {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil
	}
	res, err := healthClient.Do(req)
	if err != nil {
		return nil
	}
	defer res.Body.Close()
	var raw json.RawMessage
	if res.StatusCode != http.StatusOK || json.NewDecoder(res.Body).Decode(&raw) != nil {
		return nil
	}
	return raw
}

// ServeHTTP writes the list.
func (c *Clouds) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	WriteJSON(w, c.List(r.Context(), scheme, r.Host, r.Header.Get(FrontHeader)))
}
