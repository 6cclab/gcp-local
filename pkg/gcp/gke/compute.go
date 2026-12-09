package gke

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"

	pb "cloud.google.com/go/container/apiv1/containerpb"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

const computeRoot = "https://www.googleapis.com/compute/v1/"

func groupName(c *pb.Cluster, p *pb.NodePool) string {
	return "gke-" + c.Name + "-" + p.Name + "-" + shortHash(c.Id+"/"+p.Name)
}

func groupURLs(project string, c *pb.Cluster, p *pb.NodePool) []string {
	var urls []string
	for _, location := range p.Locations {
		zone := location
		if last := zone[strings.LastIndex(zone, "-")+1:]; len(last) != 1 {
			zone += "-a"
		}
		urls = append(urls, computeRoot+"projects/"+project+"/zones/"+zone+"/instanceGroupManagers/"+groupName(c, p))
	}
	return urls
}

type instanceGroup struct {
	Name          string `json:"name"`
	SelfLink      string `json:"selfLink"`
	InstanceGroup string `json:"instanceGroup"`
	TargetSize    int32  `json:"targetSize"`
	Zone          string `json:"zone"`
}

func (s *Service) groups(project, zone string) []instanceGroup {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []instanceGroup
	p := s.projects[project]
	if p == nil {
		return out
	}
	prefix := computeRoot + "projects/" + project + "/zones/" + zone + "/"
	for _, c := range p.Clusters {
		for _, pool := range c.Spec.NodePools {
			for _, link := range pool.InstanceGroupUrls {
				if name, ok := strings.CutPrefix(link, prefix+"instanceGroupManagers/"); ok {
					out = append(out, instanceGroup{
						Name: name, SelfLink: link, InstanceGroup: prefix + "instanceGroups/" + name,
						TargetSize: nodePoolSize(c, pool), Zone: strings.TrimSuffix(prefix, "/"),
					})
				}
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// ComputeHandler serves read-only views of the instance group managers owned
// by GKE. The Google provider reads their requested size when refreshing a pool.
func (s *Service) ComputeHandler(next http.Handler) http.Handler {
	mux := http.NewServeMux()
	const path = "/compute/v1/projects/{project}/zones/{zone}/instanceGroupManagers"
	get := func(w http.ResponseWriter, r *http.Request) {
		project, _ := gcplocal.ResolveProject(s.dir, r.PathValue("project"))
		groups := s.groups(project, r.PathValue("zone"))
		if name := r.PathValue("name"); name != "" {
			for _, g := range groups {
				if g.Name == name {
					w.Header().Set("Content-Type", "application/json")
					json.NewEncoder(w).Encode(g)
					return
				}
			}
			if !strings.HasPrefix(name, "gke-") {
				next.ServeHTTP(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{
				"code": 404, "status": "NOT_FOUND", "message": fmt.Sprintf("Instance group manager %s was not found.", name),
			}})
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(struct {
			Kind  string          `json:"kind"`
			Items []instanceGroup `json:"items,omitempty"`
		}{"compute#instanceGroupManagerList", groups})
	}
	mux.HandleFunc("GET "+path, get)
	mux.HandleFunc("GET "+path+"/{name}", get)
	mux.Handle("/", next)
	return mux
}

func nodePoolSize(c *clusterState, pool *pb.NodePool) int32 {
	if count, ok := c.PoolCounts[pool.Name]; ok && pool.GetAutoscaling().GetEnabled() {
		return count
	}
	return pool.InitialNodeCount
}
