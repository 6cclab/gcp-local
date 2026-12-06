package elbv2

import (
	"crypto/tls"
	"crypto/x509"
	"net/http/httptest"
	"slices"
	"testing"
)

func TestTLSPolicy(t *testing.T) {
	for _, tt := range []struct {
		name     string
		version  uint16
		rsa, cbc bool
	}{
		{"ELBSecurityPolicy-2016-08", tls.VersionTLS10, true, true},
		{"ELBSecurityPolicy-TLS-1-1-2017-01", tls.VersionTLS11, true, true},
		{"ELBSecurityPolicy-FS-1-2-Res-2020-10", tls.VersionTLS12, false, false},
		{"ELBSecurityPolicy-TLS13-1-2-2021-06", tls.VersionTLS12, false, true},
		{"ELBSecurityPolicy-TLS13-1-3-2021-06", tls.VersionTLS13, false, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			config := tlsPolicy(tt.name)
			if config.MinVersion != tt.version ||
				slices.Contains(config.CipherSuites, tls.TLS_RSA_WITH_AES_128_GCM_SHA256) != tt.rsa ||
				slices.Contains(config.CipherSuites, tls.TLS_ECDHE_RSA_WITH_AES_128_CBC_SHA) != tt.cbc {
				t.Fatalf("policy: version %#x and ciphers %v", config.MinVersion, config.CipherSuites)
			}
		})
	}
}

func TestChooseCertificate(t *testing.T) {
	server := httptest.NewTLSServer(nil)
	t.Cleanup(server.Close)
	fallback := server.TLS.Certificates[0]
	fallback.Leaf = &x509.Certificate{DNSNames: []string{"default.example.test"}}
	extra := fallback
	extra.Leaf = &x509.Certificate{DNSNames: []string{"*.alt.example.test"}}
	for _, test := range []struct {
		name string
		want *tls.Certificate
	}{
		{"", &fallback},
		{"default.example.test", &fallback},
		{"api.alt.example.test", &extra},
		{"a.b.alt.example.test", &fallback},
		{"unrelated.example.test", &fallback},
	} {
		hello := &tls.ClientHelloInfo{ServerName: test.name, SupportedVersions: []uint16{tls.VersionTLS13},
			SignatureSchemes: []tls.SignatureScheme{tls.PSSWithSHA256, tls.ECDSAWithP256AndSHA256}}
		if got := chooseCertificate(hello, &fallback, []*tls.Certificate{&fallback, &extra}); got != test.want {
			t.Errorf("SNI %q selected %v", test.name, got.Leaf.DNSNames)
		}
	}
}
