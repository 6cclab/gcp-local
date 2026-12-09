package eks

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"

	authentication "k8s.io/api/authentication/v1"
	"sigs.k8s.io/yaml"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
	"github.com/6cclab/stackyard/pkg/containers/k3s"
)

const tokenPrefix = "k8s-aws-v1."

// TokenRequest reconstructs the signed request without contacting STS.
func TokenRequest(token, cluster string) (*http.Request, error) {
	invalid := errors.New("invalid EKS authentication token")
	encoded, ok := strings.CutPrefix(token, tokenPrefix)
	if !ok || len(encoded) > 4096 {
		return nil, invalid
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(encoded)
	if err != nil {
		return nil, invalid
	}
	u, err := url.Parse(string(raw))
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" ||
		u.User != nil || u.Fragment != "" || u.Path != "/" || u.RawPath != "" {
		return nil, invalid
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return nil, invalid
	}
	for key, values := range q {
		if len(values) != 1 {
			return nil, invalid
		}
		switch key {
		case "Action", "Version", "X-Amz-Algorithm", "X-Amz-Credential", "X-Amz-Date", "X-Amz-Expires", "X-Amz-SignedHeaders", "X-Amz-Signature", "X-Amz-Security-Token":
		default:
			return nil, invalid
		}
	}
	expires, err := strconv.Atoi(q.Get("X-Amz-Expires"))
	if err != nil || expires < 1 || expires > 900 {
		return nil, invalid
	}
	if q.Get("Action") != "GetCallerIdentity" || q.Get("Version") != "2011-06-15" || q.Get("X-Amz-Algorithm") != "AWS4-HMAC-SHA256" ||
		q.Get("X-Amz-Signature") == "" || q.Get("X-Amz-SignedHeaders") != "host;x-k8s-aws-id" {
		return nil, invalid
	}
	r := &http.Request{Method: http.MethodGet, URL: u, Host: u.Host, Header: make(http.Header)}
	r.Header.Set("x-k8s-aws-id", cluster)
	return r, nil
}

func samePrincipal(principal, caller string) bool {
	if principal == caller {
		return true
	}
	role := strings.SplitN(principal, ":", 6)
	assumed := strings.SplitN(caller, ":", 6)
	if len(role) != 6 || len(assumed) != 6 || role[1] != assumed[1] || role[2] != "iam" || assumed[2] != "sts" || role[4] != assumed[4] ||
		!strings.HasPrefix(role[5], "role/") {
		return false
	}
	resource := strings.Split(assumed[5], "/")
	return len(resource) == 3 && resource[0] == "assumed-role" && resource[1] == path.Base(role[5])
}

func (s *Service) tokenReview(w http.ResponseWriter, r *http.Request, c locatedCluster) {
	var in authentication.TokenReview
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&in) != nil {
		http.Error(w, "invalid TokenReview", http.StatusBadRequest)
		return
	}
	out := authentication.TokenReview{TypeMeta: in.TypeMeta}
	if request, err := TokenRequest(in.Spec.Token, c.data.str("name")); err == nil && s.opts.VerifyToken != nil {
		if caller, err := s.opts.VerifyToken(request); err == nil {
			if info, ok := s.kubeUser(r.Context(), c, caller); ok {
				out.Status = authentication.TokenReviewStatus{Authenticated: true, User: info, Audiences: in.Spec.Audiences}
			}
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

func (s *Service) kubeUser(ctx context.Context, c locatedCluster, caller protocol.Caller) (authentication.UserInfo, bool) {
	result := authentication.UserInfo{Username: caller.Arn, UID: caller.UserID}
	config := c.data.obj("accessConfig")
	if bootstrap, _ := config["bootstrapClusterCreatorAdminPermissions"].(bool); bootstrap && samePrincipal(c.data.str("_creator"), caller.Arn) {
		result.Groups = []string{"system:masters"}
		return result, true
	}
	mode := config.str("authenticationMode")
	if mode == "API" || mode == "API_AND_CONFIG_MAP" {
		entries, err := c.scope.list(ctx, access.kind)
		if err != nil {
			return result, false
		}
		for _, entry := range entries {
			principal := entry.str("principalArn")
			if !samePrincipal(principal, caller.Arn) {
				continue
			}
			result.Username = expandUsername(entry.str("username"), caller)
			for _, g := range entry.array("kubernetesGroups") {
				if group, ok := g.(string); ok {
					result.Groups = append(result.Groups, group)
				}
			}
			policies, err := c.scope.get(ctx, "access-policy", principal)
			if err == nil {
				for policy := range policies {
					result.Groups = append(result.Groups, policyGroup(c.data, principal, policy, policies.obj(policy).obj("accessScope")))
				}
			}
			return result, true
		}
	}
	if mode != "API" {
		return s.configMapUser(ctx, c, caller, result)
	}
	return result, false
}

func expandUsername(name string, caller protocol.Caller) string {
	return strings.NewReplacer("{{AccountID}}", caller.Account, "{{SessionName}}", path.Base(caller.Arn), "{{SessionNameRaw}}", path.Base(caller.Arn)).Replace(name)
}

func (s *Service) configMapUser(ctx context.Context, c locatedCluster, caller protocol.Caller, result authentication.UserInfo) (authentication.UserInfo, bool) {
	raw, err := k3s.Kubectl(ctx, s.runtime, s.runtimeName(c.data)+"-server", "-n", "kube-system", "get", "configmap", "aws-auth", "-o", "json")
	if err != nil {
		return result, false
	}
	var config struct{ Data map[string]string }
	if json.Unmarshal(raw, &config) != nil {
		return result, false
	}
	for _, key := range []string{"mapRoles", "mapUsers"} {
		var entries []struct {
			RoleArn, UserArn, Username string
			Groups                     []string
		}
		if yaml.Unmarshal([]byte(config.Data[key]), &entries) != nil {
			continue
		}
		for _, entry := range entries {
			if !samePrincipal(entry.RoleArn, caller.Arn) && !samePrincipal(entry.UserArn, caller.Arn) {
				continue
			}
			result.Username, result.Groups = expandUsername(entry.Username, caller), entry.Groups
			if result.Username == "" {
				result.Username = caller.Arn
			}
			return result, true
		}
	}
	var accounts []string
	if yaml.Unmarshal([]byte(config.Data["mapAccounts"]), &accounts) == nil && slices.Contains(accounts, caller.Account) {
		return result, true
	}
	return result, false
}

const accessPolicyPrefix = "arn:aws:eks::aws:cluster-access-policy/"

var clusterRoles = map[string]string{
	"AmazonEKSClusterAdminPolicy": "cluster-admin",
	"AmazonEKSAdminPolicy":        "admin",
	"AmazonEKSEditPolicy":         "edit",
	"AmazonEKSViewPolicy":         "view",
	"AmazonEKSAdminViewPolicy":    "view",
}

func accessPolicies() []Document {
	out := []Document{}
	for _, p := range []string{"AmazonEKSAdminPolicy", "AmazonEKSAdminViewPolicy", "AmazonEKSClusterAdminPolicy", "AmazonEKSEditPolicy", "AmazonEKSViewPolicy"} {
		out = append(out, Document{"name": p, "arn": accessPolicyPrefix + p})
	}
	return out
}

func policyGroup(c Document, principal, policy string, scope Document) string {
	raw, _ := json.Marshal(scope)
	sum := sha256.Sum256([]byte(c.str("_id") + "\x00" + principal + "\x00" + policy + "\x00" + string(raw)))
	return fmt.Sprintf("aws-local-eks-%x", sum[:12])
}

func (s *Service) accessPolicy(ctx context.Context, sc scope, op string, in Document) (Document, error) {
	principal := in.str("principalArn")
	if _, err := sc.get(ctx, access.kind, principal); err != nil {
		return nil, err
	}
	policies, err := sc.get(ctx, "access-policy", principal)
	if err != nil {
		if protocol.AsError(err).Status != 404 {
			return nil, err
		}
		policies = Document{}
	}
	p := in.str("policyArn")
	switch op {
	case "ListAssociatedAccessPolicies":
		keys := make([]string, 0, len(policies))
		for p := range policies {
			keys = append(keys, p)
		}
		slices.Sort(keys)
		values := []Document{}
		for _, p := range keys {
			values = append(values, policies.obj(p))
		}
		out := page(in, "associatedAccessPolicies", values)
		out["clusterName"], out["principalArn"] = sc.cluster, principal
		return out, nil
	case "DisassociateAccessPolicy":
		if _, ok := policies[p]; !ok {
			return nil, protocol.Errorf(404, "ResourceNotFoundException", "No association found for policy: %s.", p)
		}
		delete(policies, p)
		return nil, sc.save(ctx, "access-policy", principal, policies)
	}
	role := clusterRoles[strings.TrimPrefix(p, accessPolicyPrefix)]
	if !strings.HasPrefix(p, accessPolicyPrefix) || role == "" {
		return nil, invalid("Unknown access policy: %s.", p)
	}
	c, err := sc.get(ctx, cluster.kind, sc.cluster)
	if err != nil {
		return nil, err
	}
	if c.str("status") != "ACTIVE" {
		return nil, conflict("Cluster %s is not active.", sc.cluster)
	}
	scope := in.obj("accessScope")
	group := policyGroup(c, principal, p, scope)
	switch scope.str("type") {
	case "cluster":
		if err := s.bind(ctx, c, group, role, ""); err != nil {
			return nil, err
		}
	case "namespace":
		namespaces := scope.array("namespaces")
		if len(namespaces) == 0 {
			return nil, invalid("The access scope requires at least one namespace.")
		}
		for _, value := range namespaces {
			ns, ok := value.(string)
			if !ok || !namespaceName.MatchString(ns) {
				return nil, invalid("The access scope requires explicit Kubernetes namespace names.")
			}
			if err := s.bind(ctx, c, group, role, ns); err != nil {
				return nil, err
			}
		}
	default:
		return nil, invalid("The access scope type must be cluster or namespace.")
	}
	stamp := s.stamp()
	entry := Document{"policyArn": p, "accessScope": scope, "associatedAt": stamp, "modifiedAt": stamp}
	policies[p] = entry
	return Document{"clusterName": sc.cluster, "principalArn": principal, "associatedAccessPolicy": entry}, sc.save(ctx, "access-policy", principal, policies)
}

func (s *Service) bind(ctx context.Context, c Document, group, role, namespace string) error {
	kind := "ClusterRoleBinding"
	metadata := Document{"name": group}
	if namespace != "" {
		kind = "RoleBinding"
		metadata["namespace"] = namespace
	}
	return s.applyManifest(ctx, c, Document{"apiVersion": "rbac.authorization.k8s.io/v1", "kind": kind, "metadata": metadata,
		"subjects": []Document{{"kind": "Group", "name": group, "apiGroup": "rbac.authorization.k8s.io"}},
		"roleRef":  Document{"kind": "ClusterRole", "name": role, "apiGroup": "rbac.authorization.k8s.io"}})
}
