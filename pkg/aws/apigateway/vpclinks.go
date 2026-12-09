package apigateway

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"strings"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

// REST VPC links and client certificates. A VPC link is stored and AVAILABLE
// at once; an integration that uses one is sent to its URI over aws-local's
// private-address rule (no load balancer is emulated). A client certificate
// is a real self-signed certificate, which is never presented in TLS:
// stages that have one send its PEM in a header to HTTP integrations.

func init() {
	for name, f := range map[string]opFunc{
		"CreateVpcLink": createVpcLink, "GetVpcLink": getVpcLink, "GetVpcLinks": getVpcLinks,
		"UpdateVpcLink": updateVpcLink, "DeleteVpcLink": deleteVpcLink,
		"GenerateClientCertificate": generateClientCertificate, "GetClientCertificate": getClientCertificate,
		"GetClientCertificates": getClientCertificates, "UpdateClientCertificate": updateClientCertificate,
		"DeleteClientCertificate": deleteClientCertificate,
	} {
		ops[name] = f
	}
}

// ClientCertificateHeader carries a stage's client certificate, as PEM on one
// line, to HTTP integrations.
const ClientCertificateHeader = "X-Aws-Local-Client-Certificate"

func createVpcLink(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
	if str(in, "name") == "" {
		return nil, badRequest("Name is required.")
	}
	targets := strList(in, "targetArns")
	if len(targets) == 0 {
		return nil, badRequest("targetArns is required: a VPC link needs a Network Load Balancer to target.")
	}
	id, err := s.newID()
	if err != nil {
		return nil, err
	}
	d := doc{"id": id, "name": str(in, "name"), "targetArns": in["targetArns"], "status": "AVAILABLE", "statusMessage": "Your VPC link is ready for use."}
	if v := str(in, "description"); v != "" {
		d["description"] = v
	}
	if v, ok := in["tags"]; ok {
		d["tags"] = v
	}
	return d, st.put("vpclink", "", id, d)
}

func (s *Service) loadVpcLink(st store, id string) (doc, error) {
	d, err := st.get("vpclink", "", id)
	if err == errMissing {
		return nil, notFound("Invalid VpcLink identifier specified")
	}
	return d, err
}

func getVpcLink(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
	return s.loadVpcLink(st, str(in, "vpcLinkId"))
}

func getVpcLinks(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
	all, err := st.list("vpclink", "")
	if err != nil {
		return nil, err
	}
	return listOutput(in, all)
}

func updateVpcLink(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
	d, err := s.loadVpcLink(st, str(in, "vpcLinkId"))
	if err != nil {
		return nil, err
	}
	ops, err := patchOps(in)
	if err != nil {
		return nil, err
	}
	if err := applyPatch(d, ops, patchSpec{Fields: map[string]bool{"name": true, "description": true}}); err != nil {
		return nil, err
	}
	return d, st.put("vpclink", "", str(d, "id"), d)
}

func deleteVpcLink(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
	if _, err := s.loadVpcLink(st, str(in, "vpcLinkId")); err != nil {
		return nil, err
	}
	return nil, st.del("vpclink", "", str(in, "vpcLinkId"))
}

func generateClientCertificate(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
	id, err := s.newID()
	if err != nil {
		return nil, err
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), s.opts.Random)
	if err != nil {
		return nil, err
	}
	now := s.now()
	serial := new(big.Int).SetInt64(now.UnixNano())
	template := &x509.Certificate{SerialNumber: serial, Subject: pkix.Name{CommonName: "Amazon API Gateway", Organization: []string{"aws-local"}},
		NotBefore: now.Add(-time.Minute), NotAfter: now.AddDate(1, 0, 0), KeyUsage: x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}
	der, err := x509.CreateCertificate(s.opts.Random, template, template, &key.PublicKey, key)
	if err != nil {
		return nil, err
	}
	d := doc{"clientCertificateId": id, "createdDate": epoch(now), "expirationDate": epoch(template.NotAfter),
		"pemEncodedCertificate": string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))}
	if v := str(in, "description"); v != "" {
		d["description"] = v
	}
	if v, ok := in["tags"]; ok {
		d["tags"] = v
	}
	return d, st.put("clientcert", "", id, d)
}

func (s *Service) loadClientCertificate(st store, id string) (doc, error) {
	d, err := st.get("clientcert", "", id)
	if err == errMissing {
		return nil, notFound("Invalid Client Certificate identifier specified")
	}
	return d, err
}

func getClientCertificate(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
	return s.loadClientCertificate(st, str(in, "clientCertificateId"))
}

func getClientCertificates(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
	all, err := st.list("clientcert", "")
	if err != nil {
		return nil, err
	}
	return listOutput(in, all)
}

func updateClientCertificate(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
	d, err := s.loadClientCertificate(st, str(in, "clientCertificateId"))
	if err != nil {
		return nil, err
	}
	ops, err := patchOps(in)
	if err != nil {
		return nil, err
	}
	if err := applyPatch(d, ops, patchSpec{Fields: map[string]bool{"description": true}}); err != nil {
		return nil, err
	}
	return d, st.put("clientcert", "", str(d, "clientCertificateId"), d)
}

func deleteClientCertificate(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
	if _, err := s.loadClientCertificate(st, str(in, "clientCertificateId")); err != nil {
		return nil, err
	}
	return nil, st.del("clientcert", "", str(in, "clientCertificateId"))
}

// clientCertificateHeader is the PEM of the stage's client certificate on one
// line, or "" when the stage has none.
func (inv *invocation) clientCertificateHeader() string {
	id := str(inv.stage, "clientCertificateId")
	if id == "" {
		return ""
	}
	d, err := inv.st.get("clientcert", "", id)
	if err != nil {
		return ""
	}
	return strings.Join(strings.Fields(str(d, "pemEncodedCertificate")), " ")
}
