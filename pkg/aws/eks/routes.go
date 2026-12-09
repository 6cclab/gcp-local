package eks

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

type route struct {
	operation, method, path string
	status                  int
	query                   map[string]string
}

var routes = []route{
	{"AssociateAccessPolicy", "POST", "/clusters/{clusterName}/access-entries/{principalArn}/access-policies", 200, nil},
	{"AssociateEncryptionConfig", "POST", "/clusters/{clusterName}/encryption-config/associate", 200, nil},
	{"CreateAccessEntry", "POST", "/clusters/{clusterName}/access-entries", 200, nil},
	{"CreateAddon", "POST", "/clusters/{clusterName}/addons", 200, nil},
	{"CreateCluster", "POST", "/clusters", 200, nil},
	{"CreateFargateProfile", "POST", "/clusters/{clusterName}/fargate-profiles", 200, nil},
	{"CreateNodegroup", "POST", "/clusters/{clusterName}/node-groups", 200, nil},
	{"CreatePodIdentityAssociation", "POST", "/clusters/{clusterName}/pod-identity-associations", 200, nil},
	{"DeleteAccessEntry", "DELETE", "/clusters/{clusterName}/access-entries/{principalArn}", 200, nil},
	{"DeleteAddon", "DELETE", "/clusters/{clusterName}/addons/{addonName}", 200, map[string]string{"preserve": "preserve"}},
	{"DeleteCluster", "DELETE", "/clusters/{name}", 200, nil},
	{"DeleteFargateProfile", "DELETE", "/clusters/{clusterName}/fargate-profiles/{fargateProfileName}", 200, nil},
	{"DeleteNodegroup", "DELETE", "/clusters/{clusterName}/node-groups/{nodegroupName}", 200, nil},
	{"DeletePodIdentityAssociation", "DELETE", "/clusters/{clusterName}/pod-identity-associations/{associationId}", 200, nil},
	{"DescribeAccessEntry", "GET", "/clusters/{clusterName}/access-entries/{principalArn}", 200, nil},
	{"DescribeAddon", "GET", "/clusters/{clusterName}/addons/{addonName}", 200, nil},
	{"DescribeAddonVersions", "GET", "/addons/supported-versions", 200, map[string]string{"kubernetesVersion": "kubernetesVersion", "maxResults": "maxResults", "nextToken": "nextToken", "addonName": "addonName", "types": "types", "publishers": "publishers", "owners": "owners"}},
	{"DescribeCluster", "GET", "/clusters/{name}", 200, nil},
	{"DescribeClusterVersions", "GET", "/cluster-versions", 200, map[string]string{"clusterType": "clusterType", "maxResults": "maxResults", "nextToken": "nextToken", "defaultOnly": "defaultOnly", "includeAll": "includeAll", "clusterVersions": "clusterVersions", "status": "status", "versionStatus": "versionStatus"}},
	{"DescribeFargateProfile", "GET", "/clusters/{clusterName}/fargate-profiles/{fargateProfileName}", 200, nil},
	{"DescribeNodegroup", "GET", "/clusters/{clusterName}/node-groups/{nodegroupName}", 200, nil},
	{"DescribePodIdentityAssociation", "GET", "/clusters/{clusterName}/pod-identity-associations/{associationId}", 200, nil},
	{"DescribeUpdate", "GET", "/clusters/{name}/updates/{updateId}", 200, map[string]string{"nodegroupName": "nodegroupName", "addonName": "addonName", "capabilityName": "capabilityName"}},
	{"DisassociateAccessPolicy", "DELETE", "/clusters/{clusterName}/access-entries/{principalArn}/access-policies/{policyArn}", 200, nil},
	{"ListAccessEntries", "GET", "/clusters/{clusterName}/access-entries", 200, map[string]string{"associatedPolicyArn": "associatedPolicyArn", "maxResults": "maxResults", "nextToken": "nextToken"}},
	{"ListAccessPolicies", "GET", "/access-policies", 200, map[string]string{"maxResults": "maxResults", "nextToken": "nextToken"}},
	{"ListAddons", "GET", "/clusters/{clusterName}/addons", 200, map[string]string{"maxResults": "maxResults", "nextToken": "nextToken"}},
	{"ListAssociatedAccessPolicies", "GET", "/clusters/{clusterName}/access-entries/{principalArn}/access-policies", 200, map[string]string{"maxResults": "maxResults", "nextToken": "nextToken"}},
	{"ListClusters", "GET", "/clusters", 200, map[string]string{"maxResults": "maxResults", "nextToken": "nextToken", "include": "include"}},
	{"ListFargateProfiles", "GET", "/clusters/{clusterName}/fargate-profiles", 200, map[string]string{"maxResults": "maxResults", "nextToken": "nextToken"}},
	{"ListNodegroups", "GET", "/clusters/{clusterName}/node-groups", 200, map[string]string{"maxResults": "maxResults", "nextToken": "nextToken"}},
	{"ListPodIdentityAssociations", "GET", "/clusters/{clusterName}/pod-identity-associations", 200, map[string]string{"namespace": "namespace", "serviceAccount": "serviceAccount", "maxResults": "maxResults", "nextToken": "nextToken"}},
	{"ListTagsForResource", "GET", "/tags/{resourceArn}", 200, nil},
	{"ListUpdates", "GET", "/clusters/{name}/updates", 200, map[string]string{"nodegroupName": "nodegroupName", "addonName": "addonName", "capabilityName": "capabilityName", "nextToken": "nextToken", "maxResults": "maxResults"}},
	{"TagResource", "POST", "/tags/{resourceArn}", 200, nil},
	{"UntagResource", "DELETE", "/tags/{resourceArn}", 200, map[string]string{"tagKeys": "tagKeys"}},
	{"UpdateAccessEntry", "POST", "/clusters/{clusterName}/access-entries/{principalArn}", 200, nil},
	{"UpdateAddon", "POST", "/clusters/{clusterName}/addons/{addonName}/update", 200, nil},
	{"UpdateClusterConfig", "POST", "/clusters/{name}/update-config", 200, nil},
	{"UpdateClusterVersion", "POST", "/clusters/{name}/updates", 200, nil},
	{"UpdateNodegroupConfig", "POST", "/clusters/{clusterName}/node-groups/{nodegroupName}/update-config", 200, nil},
	{"UpdateNodegroupVersion", "POST", "/clusters/{clusterName}/node-groups/{nodegroupName}/update-version", 200, nil},
	{"UpdatePodIdentityAssociation", "POST", "/clusters/{clusterName}/pod-identity-associations/{associationId}", 200, nil},
}

func (s *Service) register() {
	for _, r := range routes {
		protocol.Register(s.table, r.operation, func(ctx context.Context, in *Document) (*Document, error) {
			s.mu.Lock()
			defer s.mu.Unlock()
			out, err := s.call(ctx, r.operation, *in)
			if out == nil {
				out = Document{}
			}
			return &out, err
		})
	}
}

func (s *Service) Handler() http.Handler {
	mux := http.NewServeMux()
	for _, route := range routes {
		mux.HandleFunc(route.method+" "+route.path, func(w http.ResponseWriter, r *http.Request) {
			in := Document{}
			dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
			if err := dec.Decode(&in); err != nil && err != io.EOF || in == nil {
				protocol.WriteJSONError(w, "application/json", protocol.AsError(invalid("Invalid request body.")))
				return
			}
			for _, part := range strings.Split(route.path, "/") {
				if name, ok := strings.CutPrefix(part, "{"); ok {
					name = strings.TrimSuffix(name, "}")
					in[name] = r.PathValue(name)
				}
			}
			for key, values := range r.URL.Query() {
				name, ok := route.query[key]
				if !ok {
					continue
				}
				switch name {
				case "maxResults":
					n, err := strconv.Atoi(values[0])
					if err != nil || n < 1 {
						protocol.WriteJSONError(w, "application/json", protocol.AsError(invalid("Invalid maxResults.")))
						return
					}
					in[name] = float64(n)
				case "tagKeys":
					in[name] = values
				default:
					in[name] = values[0]
				}
			}
			op, _ := s.table.Op(route.operation)
			out, err := op.Call(r.Context(), &in)
			if err != nil {
				protocol.WriteJSONError(w, "application/json", protocol.AsError(err))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("x-amzn-requestid", protocol.RequestID())
			w.WriteHeader(route.status)
			if route.status != http.StatusNoContent {
				_ = json.NewEncoder(w).Encode(out)
			}
		})
	}
	return mux
}
