package certmanager

import (
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base32"
	"fmt"
	"net/netip"
	"regexp"
	"strings"

	pb "cloud.google.com/go/certificatemanager/apiv1/certificatemanagerpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

var (
	resourceID = regexp.MustCompile(`^[a-z](?:[a-z0-9-]{0,61}[a-z0-9])?$`)
	dnsLabel   = regexp.MustCompile(`^[a-zA-Z0-9](?:[a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?$`)
)

func validDomain(domain string, wildcard bool) bool {
	host := strings.TrimSuffix(domain, ".")
	if wildcard {
		host = strings.TrimPrefix(host, "*.")
	}
	if len(host) > 253 || !strings.Contains(host, ".") {
		return false
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if !dnsLabel.MatchString(label) {
			return false
		}
	}
	return true
}

func dnsRecord(a *pb.DnsAuthorization, project string) error {
	if !validDomain(a.Domain, false) {
		return status.Error(codes.InvalidArgument, "Domain must be a fully qualified DNS name.")
	}
	if a.Type == pb.DnsAuthorization_TYPE_UNSPECIFIED {
		a.Type = pb.DnsAuthorization_FIXED_RECORD
	}
	hash := sha256.Sum256([]byte(a.Name))
	token := strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(hash[:10]))
	label := "_acme-challenge"
	switch a.Type {
	case pb.DnsAuthorization_FIXED_RECORD:
	case pb.DnsAuthorization_PER_PROJECT_RECORD:
		label += "_" + token
	default:
		return status.Error(codes.InvalidArgument, "Use FIXED_RECORD or PER_PROJECT_RECORD for the DNS authorization type.")
	}
	a.DnsResourceRecord = &pb.DnsAuthorization_DnsResourceRecord{
		Name: label + "." + strings.TrimSuffix(a.Domain, ".") + ".",
		Type: "CNAME",
		Data: fmt.Sprintf("%s.%s.authorize.certificatemanager.goog.", token, gcplocal.ProjectNumber(project)),
	}
	return nil
}

func domainCovered(domain, authorization string) bool {
	return strings.EqualFold(strings.TrimSuffix(strings.TrimPrefix(domain, "*."), "."), strings.TrimSuffix(authorization, "."))
}

func managedOutputs(m *pb.Certificate_ManagedCertificate) error {
	if len(m.Domains) == 0 {
		return status.Error(codes.InvalidArgument, "Specify at least one managed certificate domain.")
	}
	m.AuthorizationAttemptInfo = nil
	for _, domain := range m.Domains {
		if !validDomain(domain, true) {
			return status.Errorf(codes.InvalidArgument, "Invalid managed certificate domain %q.", domain)
		}
		m.AuthorizationAttemptInfo = append(m.AuthorizationAttemptInfo, &pb.Certificate_ManagedCertificate_AuthorizationAttemptInfo{
			Domain: domain, State: pb.Certificate_ManagedCertificate_AuthorizationAttemptInfo_AUTHORIZED,
		})
	}
	m.State = pb.Certificate_ManagedCertificate_ACTIVE
	m.ProvisioningIssue = nil
	return nil
}

func selfManagedOutputs(c *pb.Certificate) error {
	m := c.GetSelfManaged()
	pair, err := tls.X509KeyPair([]byte(m.GetPemCertificate()), []byte(m.GetPemPrivateKey()))
	if err != nil {
		return status.Errorf(codes.InvalidArgument, "Provide a PEM certificate chain and its matching private key: %v.", err)
	}
	for _, der := range pair.Certificate[1:] {
		if _, err := x509.ParseCertificate(der); err != nil {
			return status.Error(codes.InvalidArgument, "The PEM certificate chain contains an invalid certificate.")
		}
	}
	c.SanDnsnames = pair.Leaf.DNSNames
	c.ExpireTime = timestamppb.New(pair.Leaf.NotAfter)
	c.PemCertificate = m.GetPemCertificate()
	// Keep only public certificate data in SQLite and in operation responses.
	c.Type = nil
	return nil
}

func entryOutputs(entry *pb.CertificateMapEntry) error {
	switch {
	case validDomain(entry.GetHostname(), true):
	case entry.GetMatcher() == pb.CertificateMapEntry_PRIMARY:
	default:
		return status.Error(codes.InvalidArgument, "Specify a valid hostname or the PRIMARY matcher.")
	}
	if len(entry.Certificates) == 0 || len(entry.Certificates) > 4 {
		return status.Error(codes.InvalidArgument, "Specify one to four certificates for the certificate map entry.")
	}
	entry.State = pb.ServingState_ACTIVE
	return nil
}
