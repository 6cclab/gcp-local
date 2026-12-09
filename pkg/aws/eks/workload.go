package eks

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	admission "k8s.io/api/admission/v1"
	authentication "k8s.io/api/authentication/v1"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/containers/k3s"
)

const dockerHost = "host.docker.internal"
const admissionPrefix = "/_aws-local/eks/admission/"
const podAudience = "pods.eks.amazonaws.com"
const tokenDirectory = "/var/run/secrets/eks.amazonaws.com/serviceaccount"
const tokenFile = tokenDirectory + "/token"
const tokenVolume = "aws-local-eks-token"

var namespaceName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

type workloadBridge struct {
	http, https                      *http.Server
	edgeURL, admissionURL, issuerURL string
	ca                               []byte
	installed                        map[string]bool
}

func (s *Service) startBridge() error {
	if s.bridge != nil {
		return nil
	}
	edge, err := url.Parse(s.opts.Endpoint())
	if err != nil || edge.Host == "" {
		return fmt.Errorf("aws-local edge address is unavailable")
	}
	plain, err := s.listenBridge("workload-port")
	if err != nil {
		return err
	}
	secure, err := s.listenBridge("issuer-port")
	if err != nil {
		plain.Close()
		return err
	}
	cert, err := admissionCertificate()
	if err != nil {
		plain.Close()
		secure.Close()
		return err
	}
	server := func(h http.Handler) *http.Server {
		return &http.Server{Handler: h, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 30 * time.Second}
	}
	proxy := httputil.NewSingleHostReverseProxy(edge)
	plainServer := server(proxy)
	secureMux := http.NewServeMux()
	secureMux.HandleFunc("POST "+admissionPrefix+"{id}", s.admit)
	secureMux.HandleFunc("GET "+issuerPrefix+"{id}/.well-known/openid-configuration", s.discovery)
	secureMux.HandleFunc("GET "+issuerPrefix+"{id}/openid/v1/jwks", s.issuerKeys)
	tlsServer := server(secureMux)
	tlsServer.TLSConfig = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}
	s.bridge = &workloadBridge{http: plainServer, https: tlsServer, ca: cert.Certificate[0],
		edgeURL: "http://" + bridgeAddress(plain), admissionURL: "https://" + bridgeAddress(secure), issuerURL: "https://127.0.0.1:" + strconv.Itoa(secure.Addr().(*net.TCPAddr).Port), installed: map[string]bool{}}
	go func() { _ = plainServer.Serve(plain) }()
	go func() { _ = tlsServer.ServeTLS(secure, "", "") }()
	return nil
}

// Keep in-cluster credentials and issuer URLs stable across emulator restarts.
func (s *Service) listenBridge(filename string) (net.Listener, error) {
	dir := filepath.Join(s.dir, "eks")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, filename)
	port := "0"
	raw, err := os.ReadFile(path)
	if err == nil {
		if n, err := strconv.ParseUint(strings.TrimSpace(string(raw)), 10, 16); err == nil && n != 0 {
			port = strconv.FormatUint(n, 10)
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	listener, err := net.Listen("tcp4", net.JoinHostPort("0.0.0.0", port))
	if err != nil {
		return nil, fmt.Errorf("listen for EKS %s on port %s: %w", filename, port, err)
	}
	if port == "0" {
		if err := os.WriteFile(path, []byte(strconv.Itoa(listener.Addr().(*net.TCPAddr).Port)), 0600); err != nil {
			listener.Close()
			return nil, err
		}
	}
	return listener, nil
}

func bridgeAddress(l net.Listener) string {
	return net.JoinHostPort(dockerHost, strconv.Itoa(l.Addr().(*net.TCPAddr).Port))
}

func admissionCertificate() (tls.Certificate, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	now := time.Now()
	cert := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: dockerHost}, DNSNames: []string{dockerHost, "localhost"}, IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)},
		NotBefore: now.Add(-time.Minute), NotAfter: now.AddDate(1, 0, 0), IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, &key.PublicKey, key)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, err
}

func (s *Service) installAdmission(ctx context.Context, c Document) error {
	id := c.str("_id")
	if s.bridge.installed[id] {
		return nil
	}
	caBundle := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: s.bridge.ca})
	webhook := Document{"name": "pods.eks.aws-local", "admissionReviewVersions": []string{"v1"}, "sideEffects": "None",
		"timeoutSeconds": 5, "failurePolicy": "Fail", "namespaceSelector": Document{"matchExpressions": []Document{
			{"key": "kubernetes.io/metadata.name", "operator": "NotIn", "values": []string{"kube-system"}},
		}},
		"clientConfig": Document{"url": s.bridge.admissionURL + admissionPrefix + id, "caBundle": caBundle},
		"rules":        []Document{{"operations": []string{"CREATE"}, "apiGroups": []string{""}, "apiVersions": []string{"v1"}, "resources": []string{"pods"}}}}
	err := s.applyManifest(ctx, c, Document{"apiVersion": "admissionregistration.k8s.io/v1", "kind": "MutatingWebhookConfiguration",
		"metadata": Document{"name": "aws-local-eks"}, "webhooks": []Document{webhook}})
	if err == nil {
		s.bridge.installed[id] = true
	}
	return err
}

type locatedCluster struct {
	scope   scope
	data    Document
	account string
}

func (s *Service) clusterByID(ctx context.Context, id string) (locatedCluster, error) {
	if len(id) != 36 {
		return locatedCluster{}, fmt.Errorf("invalid cluster ID")
	}
	accounts, err := awslocal.ListAccounts(s.dir)
	if err != nil {
		return locatedCluster{}, err
	}
	for _, account := range accounts {
		clusters, err := s.allClusters(ctx, account)
		if err != nil {
			return locatedCluster{}, err
		}
		for _, c := range clusters {
			if c.str("_id") != id || c.str("status") == "DELETING" {
				continue
			}
			sc, err := s.scope(account, c.str("_region"), c.str("name"))
			return locatedCluster{sc, c, account}, err
		}
	}
	return locatedCluster{}, fmt.Errorf("cluster does not exist")
}

func (s *Service) AuxiliaryHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+issuerPrefix+"{id}/.well-known/openid-configuration", s.discovery)
	mux.HandleFunc("GET "+issuerPrefix+"{id}/openid/v1/jwks", s.issuerKeys)
	mux.HandleFunc("POST "+webhookPrefix+"{id}/{secret}", func(w http.ResponseWriter, r *http.Request) {
		c, err := s.clusterByID(r.Context(), r.PathValue("id"))
		if err != nil || c.data.str("_webhookSecret") != r.PathValue("secret") {
			http.NotFound(w, r)
			return
		}
		s.tokenReview(w, r, c)
	})
	mux.HandleFunc("GET "+credentialsPrefix+"{id}/v1/credentials", s.podCredentials)
	return mux
}

func (s *Service) OIDCDiscovery(issuer string) string {
	u, err := url.Parse(issuer)
	if err != nil || u.Scheme != "https" || !strings.HasPrefix(u.Path, issuerPrefix) {
		return ""
	}
	id := strings.TrimPrefix(u.Path, issuerPrefix)
	c, err := s.clusterByID(context.Background(), id)
	if err != nil || c.data.obj("identity").obj("oidc").str("issuer") != issuer {
		return ""
	}
	return strings.TrimSuffix(s.opts.Endpoint(), "/") + u.Path + "/.well-known/openid-configuration"
}

func (s *Service) discovery(w http.ResponseWriter, r *http.Request) {
	c, err := s.clusterByID(r.Context(), r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	issuer := c.data.obj("identity").obj("oidc").str("issuer")
	jwks := issuer + "/openid/v1/jwks"
	if r.TLS == nil {
		jwks = strings.TrimSuffix(s.opts.Endpoint(), "/") + issuerPrefix + r.PathValue("id") + "/openid/v1/jwks"
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(Document{"issuer": issuer, "jwks_uri": jwks, "response_types_supported": []string{"id_token"},
		"subject_types_supported": []string{"public"}, "id_token_signing_alg_values_supported": []string{"RS256"}})
}

func (s *Service) issuerKeys(w http.ResponseWriter, r *http.Request) {
	c, err := s.clusterByID(r.Context(), r.PathValue("id"))
	if err != nil || s.runtime == nil {
		http.NotFound(w, r)
		return
	}
	raw, err := k3s.JSONWebKeys(r.Context(), s.runtime, s.runtimeName(c.data)+"-server")
	if err != nil {
		http.Error(w, "cluster issuer keys are unavailable", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(raw)
}

func (s *Service) findAssociation(ctx context.Context, c locatedCluster, ns, sa string) (Document, error) {
	docs, err := c.scope.list(ctx, association.kind)
	if err != nil {
		return nil, err
	}
	for _, d := range docs {
		if d.str("namespace") == ns && d.str("serviceAccount") == sa {
			return d, nil
		}
	}
	return nil, nil
}

func (s *Service) podCredentials(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	c, err := s.clusterByID(ctx, r.PathValue("id"))
	if err != nil || s.opts.RoleCredentials == nil || s.runtime == nil {
		http.NotFound(w, r)
		return
	}
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if len(token) == 0 || len(token) > 16<<10 {
		http.Error(w, "missing pod identity token", http.StatusUnauthorized)
		return
	}
	review := authentication.TokenReview{TypeMeta: metav1.TypeMeta{APIVersion: "authentication.k8s.io/v1", Kind: "TokenReview"},
		Spec: authentication.TokenReviewSpec{Token: token, Audiences: []string{podAudience}}}
	raw, _ := json.Marshal(review)
	result, err := s.kubectlInput(ctx, s.runtimeName(c.data)+"-server", raw, "create", "--raw", "/apis/authentication.k8s.io/v1/tokenreviews", "-f", "-")
	var checked authentication.TokenReview
	if err != nil || json.Unmarshal(result, &checked) != nil || !checked.Status.Authenticated || len(checked.Status.Audiences) != 1 || checked.Status.Audiences[0] != podAudience {
		http.Error(w, "invalid pod identity token", http.StatusUnauthorized)
		return
	}
	fields := strings.Split(checked.Status.User.Username, ":")
	if len(fields) != 4 || fields[0] != "system" || fields[1] != "serviceaccount" {
		http.Error(w, "invalid service account identity", http.StatusUnauthorized)
		return
	}
	association, err := s.findAssociation(ctx, c, fields[2], fields[3])
	if err != nil || association == nil {
		http.Error(w, "pod identity association was not found", http.StatusForbidden)
		return
	}
	credentials, err := s.opts.RoleCredentials(ctx, association.str("roleArn"), c.data.str("arn"), c.account)
	if err != nil {
		http.Error(w, "pod identity could not assume the associated role", http.StatusForbidden)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(credentials)
}

func (s *Service) admit(w http.ResponseWriter, r *http.Request) {
	id, ok := strings.CutPrefix(r.URL.Path, admissionPrefix)
	if !ok || r.Method != http.MethodPost {
		http.NotFound(w, r)
		return
	}
	var review admission.AdmissionReview
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20)).Decode(&review) != nil || review.Request == nil {
		http.Error(w, "invalid AdmissionReview", http.StatusBadRequest)
		return
	}
	c, err := s.clusterByID(r.Context(), id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	patch, err := s.podPatch(r.Context(), c, review.Request)
	if err != nil {
		http.Error(w, "pod identity configuration is unavailable", http.StatusInternalServerError)
		return
	}
	response := &admission.AdmissionResponse{UID: review.Request.UID, Allowed: true}
	if len(patch) > 0 {
		patchType := admission.PatchTypeJSONPatch
		response.PatchType = &patchType
		response.Patch, _ = json.Marshal(patch)
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(admission.AdmissionReview{TypeMeta: review.TypeMeta, Response: response})
}

func (s *Service) podPatch(ctx context.Context, c locatedCluster, request *admission.AdmissionRequest) ([]Document, error) {
	var pod core.Pod
	if err := json.Unmarshal(request.Object.Raw, &pod); err != nil {
		return nil, err
	}
	sa := pod.Spec.ServiceAccountName
	if sa == "" {
		sa = "default"
	}
	raw, err := k3s.Kubectl(ctx, s.runtime, s.runtimeName(c.data)+"-server", "-n", request.Namespace, "get", "serviceaccount", sa, "-o", "json")
	if err != nil {
		return nil, err
	}
	var account core.ServiceAccount
	if err := json.Unmarshal(raw, &account); err != nil {
		return nil, err
	}
	assoc, err := s.findAssociation(ctx, c, request.Namespace, sa)
	if err != nil {
		return nil, err
	}
	env := map[string]string{"AWS_ENDPOINT_URL": s.bridge.edgeURL, "AWS_REGION": c.data.str("_region"), "AWS_DEFAULT_REGION": c.data.str("_region")}
	audience := ""
	if role := account.Annotations["eks.amazonaws.com/role-arn"]; role != "" {
		audience = "sts.amazonaws.com"
		env["AWS_ROLE_ARN"], env["AWS_WEB_IDENTITY_TOKEN_FILE"] = role, tokenFile
	} else if assoc != nil {
		audience = podAudience
		env["AWS_CONTAINER_CREDENTIALS_FULL_URI"] = "http://127.0.0.1:2703" + credentialsPrefix + c.data.str("_id") + "/v1/credentials"
		env["AWS_CONTAINER_AUTHORIZATION_TOKEN_FILE"] = tokenFile
	}
	add := func(path string, v any) Document { return Document{"op": "add", "path": path, "value": v} }
	var patch []Document
	hosts, err := s.runtime.Exec(ctx, s.runtimeName(c.data)+"-server", "cat", "/etc/hosts")
	if err != nil {
		return nil, err
	}
	hostIP := ""
	for _, line := range strings.Split(string(hosts), "\n") {
		fields := strings.Fields(line)
		if len(fields) > 1 && slices.Contains(fields[1:], dockerHost) && net.ParseIP(fields[0]) != nil {
			hostIP = fields[0]
			break
		}
	}
	if hostIP == "" {
		return nil, fmt.Errorf("cannot resolve %s in the k3s node", dockerHost)
	}
	hasAlias := slices.ContainsFunc(pod.Spec.HostAliases, func(alias core.HostAlias) bool {
		return slices.Contains(alias.Hostnames, dockerHost)
	})
	if !hasAlias {
		alias := core.HostAlias{IP: hostIP, Hostnames: []string{dockerHost}}
		if pod.Spec.HostAliases == nil {
			patch = append(patch, add("/spec/hostAliases", []core.HostAlias{alias}))
		} else {
			patch = append(patch, add("/spec/hostAliases/-", alias))
		}
	}
	if audience != "" {
		for _, v := range pod.Spec.Volumes {
			if v.Name == tokenVolume {
				return nil, fmt.Errorf("reserved volume name %s", tokenVolume)
			}
		}
		volume := core.Volume{Name: tokenVolume, VolumeSource: core.VolumeSource{Projected: &core.ProjectedVolumeSource{
			Sources: []core.VolumeProjection{{ServiceAccountToken: &core.ServiceAccountTokenProjection{Audience: audience, Path: "token"}}},
		}}}
		if pod.Spec.Volumes == nil {
			patch = append(patch, add("/spec/volumes", []core.Volume{volume}))
		} else {
			patch = append(patch, add("/spec/volumes/-", volume))
		}
	}
	inject := func(path string, containers []core.Container) {
		for i, container := range containers {
			base := path + "/" + strconv.Itoa(i)
			values := []core.EnvVar{}
			for _, key := range []string{"AWS_ENDPOINT_URL", "AWS_REGION", "AWS_DEFAULT_REGION", "AWS_ROLE_ARN", "AWS_WEB_IDENTITY_TOKEN_FILE", "AWS_CONTAINER_CREDENTIALS_FULL_URI", "AWS_CONTAINER_AUTHORIZATION_TOKEN_FILE"} {
				if value, ok := env[key]; ok {
					found := false
					for _, existing := range container.Env {
						if existing.Name == key {
							found = true
							break
						}
					}
					if !found {
						values = append(values, core.EnvVar{Name: key, Value: value})
					}
				}
			}
			if container.Env == nil {
				patch = append(patch, add(base+"/env", values))
			} else {
				for _, value := range values {
					patch = append(patch, add(base+"/env/-", value))
				}
			}
			if audience != "" {
				mount := core.VolumeMount{Name: tokenVolume, MountPath: tokenDirectory, ReadOnly: true}
				if container.VolumeMounts == nil {
					patch = append(patch, add(base+"/volumeMounts", []core.VolumeMount{mount}))
				} else {
					patch = append(patch, add(base+"/volumeMounts/-", mount))
				}
			}
		}
	}
	inject("/spec/containers", pod.Spec.Containers)
	inject("/spec/initContainers", pod.Spec.InitContainers)
	if audience == podAudience {
		edge, _ := url.Parse(s.bridge.edgeURL)
		policy := core.ContainerRestartPolicyAlways
		proxy := core.Container{Name: "aws-local-pod-identity", Image: "alpine/socat:1.8.0.3",
			Args:          []string{"TCP-LISTEN:2703,bind=127.0.0.1,fork,reuseaddr", "TCP:" + dockerHost + ":" + edge.Port()},
			RestartPolicy: &policy}
		if pod.Spec.InitContainers == nil {
			patch = append(patch, add("/spec/initContainers", []core.Container{proxy}))
		} else {
			patch = append(patch, add("/spec/initContainers/0", proxy))
		}
	}
	return patch, nil
}
