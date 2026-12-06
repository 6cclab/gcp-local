package compute

import (
	"slices"

	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// prepareHealthCheck validates the protocol and fills the probe defaults.
func prepareHealthCheck(_, _ string, h *computepb.HealthCheck) error {
	type protocol struct {
		name  string
		block proto.Message
		port  int32
	}
	protocols := []protocol{
		{"TCP", h.TcpHealthCheck, 80},
		{"SSL", h.SslHealthCheck, 443},
		{"HTTP", h.HttpHealthCheck, 80},
		{"HTTPS", h.HttpsHealthCheck, 443},
		{"HTTP2", h.Http2HealthCheck, 443},
		{"GRPC", h.GrpcHealthCheck, 0},
		{"GRPC_WITH_TLS", h.GrpcTlsHealthCheck, 0},
	}
	var selected protocol
	for _, p := range protocols {
		if !p.block.ProtoReflect().IsValid() {
			continue
		}
		if selected.name != "" {
			return status.Error(codes.InvalidArgument, "Specify exactly one protocol-specific health check block.")
		}
		selected = p
	}
	if selected.name == "" {
		return status.Error(codes.InvalidArgument, "Specify exactly one protocol-specific health check block.")
	}
	if h.GetType() != "" && h.GetType() != selected.name {
		return status.Errorf(codes.InvalidArgument, "Health check type %s doesn't match the %s health check block.", h.GetType(), selected.name)
	}
	h.Type = proto.String(selected.name)
	defInt(&h.CheckIntervalSec, 5)
	defInt(&h.TimeoutSec, 5)
	defInt(&h.HealthyThreshold, 2)
	defInt(&h.UnhealthyThreshold, 2)
	if h.GetCheckIntervalSec() < 1 || h.GetTimeoutSec() < 1 || h.GetHealthyThreshold() < 1 || h.GetUnhealthyThreshold() < 1 {
		return status.Error(codes.InvalidArgument, "Health check intervals, timeouts and thresholds must be positive.")
	}
	if h.GetTimeoutSec() > h.GetCheckIntervalSec() {
		return status.Error(codes.InvalidArgument, "Health check timeoutSec must not exceed checkIntervalSec.")
	}

	block := selected.block.ProtoReflect()
	fields := block.Descriptor().Fields()
	port := fields.ByName("port")
	if selected.port != 0 && !block.Has(port) && strField(selected.block, "port_specification") != "USE_SERVING_PORT" {
		block.Set(port, protoreflect.ValueOfInt32(selected.port))
	}
	if fields.ByName("request_path") != nil && strField(selected.block, "request_path") == "" {
		setStr(selected.block, "request_path", "/")
	}
	if fields.ByName("proxy_header") != nil && strField(selected.block, "proxy_header") == "" {
		setStr(selected.block, "proxy_header", "NONE")
	}
	return nil
}

func prepareSSLPolicy(_, _ string, p *computepb.SslPolicy) error {
	def(&p.Profile, "COMPATIBLE")
	def(&p.MinTlsVersion, "TLS_1_0")
	switch p.GetMinTlsVersion() {
	case "TLS_1_0", "TLS_1_1", "TLS_1_2", "TLS_1_3":
	default:
		return status.Errorf(codes.InvalidArgument, "Invalid minimum TLS version %q.", p.GetMinTlsVersion())
	}
	if p.GetMinTlsVersion() == "TLS_1_3" && p.GetProfile() != "RESTRICTED" {
		return status.Error(codes.InvalidArgument, "A minimum TLS version of 1.3 requires the RESTRICTED profile.")
	}
	if p.GetProfile() == "FIPS_202205" && p.GetMinTlsVersion() != "TLS_1_2" {
		return status.Error(codes.InvalidArgument, "The FIPS_202205 profile requires a minimum TLS version of 1.2.")
	}
	if p.GetProfile() == "CUSTOM" {
		if len(p.CustomFeatures) == 0 {
			return status.Error(codes.InvalidArgument, "Specify at least one custom feature for the CUSTOM SSL policy profile.")
		}
		available := sslProfileFeatures("COMPATIBLE")
		for _, feature := range p.CustomFeatures {
			if !slices.Contains(available, feature) {
				return status.Errorf(codes.InvalidArgument, "Unknown custom SSL policy feature %q. Use a feature returned by listAvailableFeatures.", feature)
			}
		}
		p.EnabledFeatures = slices.Clone(p.CustomFeatures)
		return nil
	}
	if len(p.CustomFeatures) != 0 {
		return status.Error(codes.InvalidArgument, "Custom features can only be specified with the CUSTOM SSL policy profile.")
	}
	p.EnabledFeatures = sslProfileFeatures(p.GetProfile())
	if p.EnabledFeatures == nil {
		return status.Errorf(codes.InvalidArgument, "Unknown SSL policy profile %q.", p.GetProfile())
	}
	return nil
}

// sslProfileFeatures follows the "Cipher suites for TLS 1.2 and earlier"
// table at https://cloud.google.com/load-balancing/docs/ssl-policies-concepts
// (read 2026-12-04). Profiles only choose TLS 1.2-and-earlier suites, so the
// minimum TLS version doesn't change the list.
func sslProfileFeatures(profile string) []string {
	features := []string{
		"TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305_SHA256",
		"TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305_SHA256",
		"TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256",
		"TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256",
		"TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384",
		"TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384",
		"TLS_ECDHE_ECDSA_WITH_AES_128_CBC_SHA",
		"TLS_ECDHE_RSA_WITH_AES_128_CBC_SHA",
		"TLS_ECDHE_ECDSA_WITH_AES_256_CBC_SHA",
		"TLS_ECDHE_RSA_WITH_AES_256_CBC_SHA",
		"TLS_RSA_WITH_AES_128_GCM_SHA256",
		"TLS_RSA_WITH_AES_256_GCM_SHA384",
		"TLS_RSA_WITH_AES_128_CBC_SHA",
		"TLS_RSA_WITH_AES_256_CBC_SHA",
		"TLS_RSA_WITH_3DES_EDE_CBC_SHA",
	}
	switch profile {
	case "COMPATIBLE":
		return features
	case "MODERN":
		return features[:10]
	case "RESTRICTED":
		return features[:6]
	case "FIPS_202205":
		return features[2:6]
	default:
		return nil
	}
}

func availableSSLFeatures() (*computepb.SslPoliciesListAvailableFeaturesResponse, error) {
	return &computepb.SslPoliciesListAvailableFeaturesResponse{
		Features: sslProfileFeatures("COMPATIBLE"),
	}, nil
}

func mergeSSLPolicyPatch(dst, patch protoreflect.Message) {
	current := dst.Interface().(*computepb.SslPolicy)
	next := patch.Interface().(*computepb.SslPolicy)
	// Switching to a predefined profile drops the old custom features. New
	// custom features in the request still reach prepareSSLPolicy for validation.
	if next.GetProfile() != "" && next.GetProfile() != "CUSTOM" {
		current.CustomFeatures = nil
	}
	mergePatch(dst, patch)
}
