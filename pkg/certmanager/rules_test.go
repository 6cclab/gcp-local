package certmanager

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"math/big"
	"strings"
	"testing"
	"time"

	pb "cloud.google.com/go/certificatemanager/apiv1/certificatemanagerpb"
	"google.golang.org/protobuf/proto"
)

func TestDomains(t *testing.T) {
	for _, tc := range []struct {
		domain          string
		wildcard, valid bool
	}{
		{"example.com", false, true}, {"Example.COM.", false, true},
		{"*.example.com", true, true}, {"*.example.com", false, false},
		{"www.*.example.com", true, false}, {"example", true, false},
		{"example..com", true, false}, {"-example.com", true, false},
		{"example_.com", true, false}, {"127.0.0.1", true, false},
		{strings.Repeat("a", 64) + ".com", false, false},
	} {
		if got := validDomain(tc.domain, tc.wildcard); got != tc.valid {
			t.Errorf("validDomain(%q, %t) = %t, want %t", tc.domain, tc.wildcard, got, tc.valid)
		}
	}
	for _, tc := range []struct {
		domain, authorization string
		covered               bool
	}{
		{"Example.com", "example.com.", true},
		{"*.example.com", "example.com", true},
		{"www.example.com", "example.com", false},
		{"example.com", "example.net", false},
	} {
		if got := domainCovered(tc.domain, tc.authorization); got != tc.covered {
			t.Errorf("domainCovered(%q, %q) = %t, want %t", tc.domain, tc.authorization, got, tc.covered)
		}
	}
}

func TestDNSRecord(t *testing.T) {
	for _, tc := range []struct {
		domain string
		mode   pb.DnsAuthorization_Type
		prefix string
	}{
		{"example.com", pb.DnsAuthorization_TYPE_UNSPECIFIED, "_acme-challenge."},
		{"example.com.", pb.DnsAuthorization_PER_PROJECT_RECORD, "_acme-challenge_"},
		{"", pb.DnsAuthorization_FIXED_RECORD, ""},
		{"*.example.com", pb.DnsAuthorization_FIXED_RECORD, ""},
		{"example.com", pb.DnsAuthorization_Type(99), ""},
	} {
		a := &pb.DnsAuthorization{Name: "projects/test-project/locations/global/dnsAuthorizations/auth", Domain: tc.domain, Type: tc.mode}
		err := dnsRecord(a, "test-project")
		if tc.prefix == "" {
			if err == nil {
				t.Errorf("dnsRecord(%q, %v) accepted invalid input", tc.domain, tc.mode)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		r := a.DnsResourceRecord
		if r.Type != "CNAME" || !strings.HasPrefix(r.Name, tc.prefix) || !strings.HasSuffix(r.Name, ".example.com.") ||
			!strings.HasSuffix(r.Data, ".authorize.certificatemanager.goog.") {
			t.Fatalf("unexpected DNS record %v", r)
		}
		if tc.mode == pb.DnsAuthorization_TYPE_UNSPECIFIED && a.Type != pb.DnsAuthorization_FIXED_RECORD {
			t.Errorf("default type = %v", a.Type)
		}
		if err := dnsRecord(a, "test-project"); err != nil || !proto.Equal(a.DnsResourceRecord, r) {
			t.Errorf("record changed for same authorization: %v, %v", a.DnsResourceRecord, err)
		}
		a.Name += "2"
		if err := dnsRecord(a, "test-project"); err != nil || a.DnsResourceRecord.Data == r.Data {
			t.Errorf("different authorizations share a record target: %v, %v", a.DnsResourceRecord, err)
		}
	}
}

func TestManagedOutputs(t *testing.T) {
	for _, tc := range []struct {
		domains []string
		valid   bool
	}{
		{nil, false}, {[]string{"invalid"}, false}, {[]string{"example.com", "*.example.com"}, true},
	} {
		m := &pb.Certificate_ManagedCertificate{Domains: tc.domains}
		err := managedOutputs(m)
		if (err == nil) != tc.valid {
			t.Fatalf("managedOutputs(%v): %v", tc.domains, err)
		}
		if tc.valid {
			if m.State != pb.Certificate_ManagedCertificate_ACTIVE || len(m.AuthorizationAttemptInfo) != len(tc.domains) {
				t.Fatalf("managed output: %v", m)
			}
			for i, a := range m.AuthorizationAttemptInfo {
				if a.Domain != tc.domains[i] || a.State != pb.Certificate_ManagedCertificate_AuthorizationAttemptInfo_AUTHORIZED {
					t.Errorf("authorization attempt: %v", a)
				}
			}
		}
	}
}

func testPEM(t *testing.T) (string, string, time.Time) {
	t.Helper()
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	end := time.Unix(1900000000, 0).UTC()
	template := &x509.Certificate{SerialNumber: big.NewInt(1), DNSNames: []string{"example.com"}, NotAfter: end}
	der, err := x509.CreateCertificate(rand.Reader, template, template, pub, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
		string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})), end
}

func TestSelfManagedOutputs(t *testing.T) {
	cert, key, end := testPEM(t)
	_, otherKey, _ := testPEM(t)
	for _, tc := range []struct {
		name, cert, key string
		valid           bool
	}{
		{"matching", cert, key, true}, {"mismatched", cert, otherKey, false},
		{"bad cert", "invalid", key, false}, {"bad key", cert, "invalid", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &pb.Certificate{Type: &pb.Certificate_SelfManaged{SelfManaged: &pb.Certificate_SelfManagedCertificate{PemCertificate: tc.cert, PemPrivateKey: tc.key}}}
			err := selfManagedOutputs(c)
			if (err == nil) != tc.valid {
				t.Fatalf("selfManagedOutputs: %v", err)
			}
			if tc.valid && (c.GetSelfManaged() != nil || c.PemCertificate != cert || !c.ExpireTime.AsTime().Equal(end) ||
				len(c.SanDnsnames) != 1 || c.SanDnsnames[0] != "example.com") {
				t.Errorf("incorrect public certificate outputs: %v", c)
			}
		})
	}
}

func TestMapEntryRules(t *testing.T) {
	for _, tc := range []struct {
		host    string
		matcher pb.CertificateMapEntry_Matcher
		count   int
		valid   bool
	}{
		{"example.com", 0, 1, true}, {"*.example.com", 0, 4, true},
		{"", pb.CertificateMapEntry_PRIMARY, 1, true}, {"", 0, 1, false},
		{"", 9, 1, false}, {"invalid", 0, 1, false},
		{"example.com", 0, 0, false}, {"example.com", 0, 5, false},
	} {
		e := &pb.CertificateMapEntry{Certificates: make([]string, tc.count)}
		if tc.host != "" {
			e.Match = &pb.CertificateMapEntry_Hostname{Hostname: tc.host}
		} else if tc.matcher != 0 {
			e.Match = &pb.CertificateMapEntry_Matcher_{Matcher: tc.matcher}
		}
		err := entryOutputs(e)
		if (err == nil) != tc.valid || tc.valid && e.State != pb.ServingState_ACTIVE {
			t.Errorf("entryOutputs(%+v): %v, %v", tc, e, err)
		}
	}
}
