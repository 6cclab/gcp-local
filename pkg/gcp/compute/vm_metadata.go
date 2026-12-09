package compute

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/protobuf/proto"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/iamcheck"
)

const metadataRoot = "/computeMetadata/v1/"

type metadataTree map[string]any

func vmAccountTree(account *computepb.ServiceAccount) metadataTree {
	scopes := make([]any, 0, len(account.Scopes))
	for _, scope := range account.Scopes {
		scopes = append(scopes, scope)
	}
	return metadataTree{"email": account.GetEmail(), "aliases": []any{"default"}, "scopes": scopes, "token": metadataToken(account.GetEmail())}
}

type metadataToken string

func vmMetadataTree(project string, vm *computepb.Instance) metadataTree {
	number := gcplocal.ProjectNumber(project)
	attributes := metadataTree{}
	for _, item := range vm.GetMetadata().GetItems() {
		attributes[item.GetKey()] = item.GetValue()
	}
	accounts := metadataTree{}
	for i, account := range vm.ServiceAccounts {
		entry := vmAccountTree(account)
		if i == 0 {
			accounts["default"] = entry
		}
		accounts[account.GetEmail()] = entry
	}
	networks := metadataTree{}
	for i, nic := range vm.NetworkInterfaces {
		entry := metadataTree{
			"ip": nic.GetNetworkIP(), "network": relative(nic.GetNetwork()), "subnetwork": relative(nic.GetSubnetwork()),
		}
		if len(nic.AccessConfigs) != 0 {
			access := metadataTree{}
			for j, config := range nic.AccessConfigs {
				access[strconv.Itoa(j)] = metadataTree{"external-ip": config.GetNatIP(), "type": config.GetType()}
			}
			entry["access-configs"] = access
		}
		networks[strconv.Itoa(i)] = entry
	}
	hostname := vm.GetHostname()
	if hostname == "" {
		hostname = vm.GetName() + "." + resourceName(vm.GetZone()) + ".c." + project + ".internal"
	}
	return metadataTree{
		"project": metadataTree{"project-id": project, "numeric-project-id": number, "attributes": metadataTree{}},
		"instance": metadataTree{
			"id": strconv.FormatUint(vm.GetId(), 10), "name": vm.GetName(), "hostname": hostname,
			"zone":         "projects/" + number + "/zones/" + resourceName(vm.GetZone()),
			"machine-type": "projects/" + number + "/machineTypes/" + resourceName(vm.GetMachineType()),
			"attributes":   attributes, "network-interfaces": networks, "service-accounts": accounts,
		},
	}
}

func metadataJSON(v any) any {
	dir, ok := v.(metadataTree)
	if !ok {
		return v
	}
	visible := metadataTree{}
	for key, value := range dir {
		if _, secret := value.(metadataToken); !secret {
			visible[key] = metadataJSON(value)
		}
	}
	return visible
}

func (s *Service) vmMetadata(project string, container *vmContainer) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Metadata-Flavor", "Google")
		if req.Header.Get("Metadata-Flavor") != "Google" || req.Header.Get("X-Forwarded-For") != "" {
			http.Error(w, "Metadata-Flavor: Google is required", http.StatusForbidden)
			return
		}
		if req.URL.Path == "/" && req.Method == http.MethodGet {
			fmt.Fprintln(w, "computeMetadata/")
			return
		}
		path, ok := strings.CutPrefix(req.URL.Path, metadataRoot)
		if !ok {
			http.NotFound(w, req)
			return
		}
		vm := container.metadata.Load()
		if key, ok := strings.CutPrefix(path, "instance/guest-attributes/"); ok {
			if !strings.EqualFold(metadataValue(vm, "enable-guest-attributes"), "true") {
				http.NotFound(w, req)
				return
			}
			container.serveGuestAttribute(w, req, key)
			return
		}
		if req.Method != http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var value any = vmMetadataTree(project, vm)
		if path = strings.Trim(path, "/"); path != "" {
			for _, segment := range strings.Split(path, "/") {
				dir, ok := value.(metadataTree)
				if !ok {
					value = nil
					break
				}
				value = dir[segment]
			}
		}
		switch value := value.(type) {
		case metadataTree:
			if req.URL.Query().Get("recursive") == "true" {
				w.Header().Set("Content-Type", "application/json")
				json.NewEncoder(w).Encode(metadataJSON(value))
				return
			}
			var names []string
			for name, child := range value {
				if _, ok := child.(metadataTree); ok {
					name += "/"
				}
				names = append(names, name)
			}
			slices.Sort(names)
			fmt.Fprintln(w, strings.Join(names, "\n"))
		case string:
			fmt.Fprint(w, value)
		case []any:
			for _, line := range value {
				fmt.Fprintln(w, line)
			}
		case metadataToken:
			s.writeVMToken(w, req, string(value))
		default:
			http.NotFound(w, req)
		}
	})
}

func (s *Service) writeVMToken(w http.ResponseWriter, req *http.Request, email string) {
	if s.opts.VM.Tokens == nil || s.opts.VM.Account == nil {
		http.NotFound(w, req)
		return
	}
	canonical, ok := s.opts.VM.Account("projects/-/serviceAccounts/" + email)
	if !ok {
		http.NotFound(w, req)
		return
	}
	token, _, err := s.opts.VM.Tokens.Issue(resourceName(canonical), iamcheck.TokenLifetime)
	if err != nil {
		http.Error(w, "Could not issue service account token", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"access_token": token, "expires_in": int(iamcheck.TokenLifetime.Seconds()), "token_type": "Bearer"})
}

func (c *vmContainer) serveGuestAttribute(w http.ResponseWriter, req *http.Request, key string) {
	namespace, name, ok := strings.Cut(key, "/")
	if !ok || namespace == "" || name == "" || strings.Contains(name, "/") {
		http.Error(w, "A guest attribute needs a namespace and key", http.StatusBadRequest)
		return
	}
	switch req.Method {
	case http.MethodPut:
		const maxGuestAttribute = 256 << 10
		value, err := io.ReadAll(http.MaxBytesReader(w, req.Body, maxGuestAttribute))
		if err != nil {
			http.Error(w, "Could not read guest attribute", http.StatusBadRequest)
			return
		}
		c.guestMu.Lock()
		c.guest[key] = string(value)
		c.guestMu.Unlock()
	case http.MethodGet:
		c.guestMu.Lock()
		value, found := c.guest[key]
		c.guestMu.Unlock()
		if !found {
			http.NotFound(w, req)
			return
		}
		fmt.Fprint(w, value)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (c *vmContainer) guestAttributes(path, key string) []*computepb.GuestAttributesEntry {
	c.guestMu.Lock()
	defer c.guestMu.Unlock()
	var keys []string
	for k := range c.guest {
		namespace, name, _ := strings.Cut(k, "/")
		match := path == "" || strings.TrimSuffix(path, "/") == namespace || path == k
		if match && (key == "" || name == key) {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	var items []*computepb.GuestAttributesEntry
	for _, k := range keys {
		namespace, name, _ := strings.Cut(k, "/")
		items = append(items, &computepb.GuestAttributesEntry{Namespace: proto.String(namespace), Key: proto.String(name), Value: proto.String(c.guest[k])})
	}
	return items
}
