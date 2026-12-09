package ec2

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/containers/vm"
	"github.com/6cclab/stackyard/pkg/local"
)

type guest struct {
	name, scripts   string
	metadata, edge  *http.Server
	metadataEnabled atomic.Bool
	profileName     atomic.Pointer[string]
}

func (s *Service) console(id string) *vm.Console {
	if s.consoles[id] == nil {
		s.consoles[id] = &vm.Console{}
	}
	return s.consoles[id]
}

func (s *Service) startGuest(sc scope, v instanceRecord) error {
	r := s.options.Runtime
	if r == nil || s.guests[v.InstanceId] != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if docker, ok := r.(*containers.Docker); ok {
		if err := docker.Available(ctx); err != nil {
			return nil
		}
	}
	metadata, err := vm.ListenMetadata(ctx, r, "")
	if err != nil {
		return err
	}
	g := &guest{name: "aws-local-ec2-" + local.StateKey(s.stateDir) + "-" + v.InstanceId}
	g.metadataEnabled.Store(v.MetadataOptions.HttpEndpoint != "disabled")
	g.profileName.Store(ptr(v.ProfileName))
	g.metadata = &http.Server{Handler: s.metadata(sc, v, g), ReadHeaderTimeout: 5 * time.Second}
	go g.metadata.Serve(metadata)
	defer func() {
		if s.guests[v.InstanceId] == nil {
			g.close()
		}
	}()
	env := map[string]string{"AWS_REGION": sc.region, "AWS_DEFAULT_REGION": sc.region, "AWS_EC2_METADATA_SERVICE_ENDPOINT": guestURL(metadata)}
	if s.options.Endpoint != nil {
		target, err := url.Parse(s.options.Endpoint())
		if err != nil {
			return err
		}
		if target.Host != "" {
			listener, err := vm.ListenMetadata(ctx, r, "")
			if err != nil {
				return err
			}
			proxy := httputil.NewSingleHostReverseProxy(target)
			// Keep the request Host because SigV4 includes it.
			g.edge = &http.Server{Handler: proxy, ReadHeaderTimeout: 5 * time.Second}
			go g.edge.Serve(listener)
			env["AWS_ENDPOINT_URL"] = guestURL(listener)
		}
	}
	if len(v.UserScript) > 0 && !v.Booted || v.PublicKey != "" {
		root, err := filepath.Abs(s.stateDir)
		if err != nil {
			return err
		}
		g.scripts, err = os.MkdirTemp(root, ".ec2-startup-")
		if err != nil {
			return err
		}
		if v.PublicKey != "" {
			if err := os.WriteFile(filepath.Join(g.scripts, "authorized_keys"), []byte(v.PublicKey+"\n"), 0600); err != nil {
				return err
			}
			const installKey = "#!/bin/sh\ninstall -d -m 700 /root/.ssh\ninstall -m 600 /run/local-vm/startup/authorized_keys /root/.ssh/authorized_keys\n"
			if err := os.WriteFile(filepath.Join(g.scripts, "10-install-key"), []byte(installKey), 0700); err != nil {
				return err
			}
		}
		if len(v.UserScript) > 0 && !v.Booted {
			script := v.UserScript
			if !strings.HasPrefix(string(script), "#!") {
				script = append([]byte("#!/bin/sh\n"), script...)
			}
			if err := os.WriteFile(filepath.Join(g.scripts, "20-user-data"), script, 0700); err != nil {
				return err
			}
		}
	}
	console := s.console(v.InstanceId)
	err = vm.Start(ctx, r, containers.Container{Name: g.name, Image: v.Distribution, Env: env, Stdout: console, Stderr: console,
		Labels: map[string]string{containers.LabelState: local.StateKey(s.stateDir), containers.LabelKind: "ec2-vm", "aws-local.account": sc.account}},
		s.volumeName(v.BootVolume), g.scripts, "/run/local-vm/startup:ro")
	if err != nil {
		return err
	}
	s.guests[v.InstanceId] = g
	return nil
}

func guestURL(listener net.Listener) string {
	return "http://" + net.JoinHostPort(vm.GuestHost, strconv.Itoa(listener.Addr().(*net.TCPAddr).Port))
}
func (g *guest) close() {
	g.metadata.Close()
	if g.edge != nil {
		g.edge.Close()
	}
	if g.scripts != "" {
		os.RemoveAll(g.scripts)
	}
}
func (s *Service) stopGuest(id string) error {
	g := s.guests[id]
	if g == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := vm.Stop(ctx, s.options.Runtime, g.name); err != nil {
		return err
	}
	g.close()
	delete(s.guests, id)
	return nil
}

func (s *Service) metadata(sc scope, v instanceRecord, g *guest) http.Handler {
	var mu sync.Mutex
	tokens := map[string]time.Time{}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !g.metadataEnabled.Load() {
			http.NotFound(w, r)
			return
		}
		if r.URL.Path == "/latest/api/token" {
			if r.Method != http.MethodPut {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			if r.Header.Get("X-Forwarded-For") != "" {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			ttl, err := strconv.Atoi(r.Header.Get("X-aws-ec2-metadata-token-ttl-seconds"))
			if err != nil || ttl < 1 || ttl > 21600 {
				http.Error(w, "Invalid token TTL", http.StatusBadRequest)
				return
			}
			token := id("token") + id("")
			mu.Lock()
			now := s.now()
			for key, expiry := range tokens {
				if !now.Before(expiry) {
					delete(tokens, key)
				}
			}
			if len(tokens) >= 4096 {
				mu.Unlock()
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			tokens[token] = now.Add(time.Duration(ttl) * time.Second)
			mu.Unlock()
			w.Header().Set("X-aws-ec2-metadata-token-ttl-seconds", strconv.Itoa(ttl))
			fmt.Fprint(w, token)
			return
		}
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		mu.Lock()
		exp := tokens[r.Header.Get("X-aws-ec2-metadata-token")]
		mu.Unlock()
		if exp.IsZero() || !s.now().Before(exp) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/latest/meta-data/instance-id":
			fmt.Fprint(w, v.InstanceId)
		case "/latest/meta-data/placement/region":
			fmt.Fprint(w, sc.region)
		case "/latest/meta-data/placement/availability-zone":
			fmt.Fprint(w, v.Placement.AvailabilityZone)
		case "/latest/user-data":
			if len(v.UserScript) == 0 {
				http.NotFound(w, r)
				return
			}
			w.Write(v.UserScript)
		case "/latest/dynamic/instance-identity/document":
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]string{"instanceId": v.InstanceId, "region": sc.region, "accountId": sc.account, "availabilityZone": v.Placement.AvailabilityZone, "imageId": v.ImageId, "instanceType": v.InstanceType, "privateIp": v.PrivateIpAddress})
		default:
			const rolePath = "/latest/meta-data/iam/security-credentials"
			if r.URL.Path != rolePath && !strings.HasPrefix(r.URL.Path, rolePath+"/") {
				http.NotFound(w, r)
				return
			}
			p, err := resolveProfile(s, sc.account, val(g.profileName.Load()))
			if err != nil || p.RoleName == "" {
				http.NotFound(w, r)
				return
			}
			if r.URL.Path == rolePath || r.URL.Path == rolePath+"/" {
				fmt.Fprintln(w, p.RoleName)
				return
			}
			if r.URL.Path != rolePath+"/"+p.RoleName || s.options.Credentials == nil {
				http.NotFound(w, r)
				return
			}
			c, err := s.options.Credentials(callerFor(sc), p.RoleArn, instanceARN(sc, v.InstanceId), sc.account)
			if err != nil {
				http.Error(w, "Could not issue instance profile credentials", http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"Code": "Success", "Type": "AWS-HMAC", "LastUpdated": s.now().UTC(), "AccessKeyId": c.AccessKeyID, "SecretAccessKey": c.SecretAccessKey, "Token": c.Token, "Expiration": c.Expiration.UTC()})
		}
	})
}
