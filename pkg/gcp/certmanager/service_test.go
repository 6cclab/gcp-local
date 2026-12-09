package certmanager

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	certapi "cloud.google.com/go/certificatemanager/apiv1"
	pb "cloud.google.com/go/certificatemanager/apiv1/certificatemanagerpb"
	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	"github.com/6cclab/stackyard/pkg/gcp/gateway"
	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/rest/resttest"
)

const global = "projects/test-project/locations/global"

func noError(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func httpError(t *testing.T, err error, code int) {
	t.Helper()
	var apiErr *googleapi.Error
	if !errors.As(err, &apiErr) || apiErr.Code != code {
		t.Fatalf("got %v, want HTTP %d", err, code)
	}
}

func newClient(t *testing.T, s *Service) *certapi.Client {
	t.Helper()
	h, err := s.Handler()
	noError(t, err)
	c, err := certapi.NewRESTClient(t.Context(), option.WithEndpoint("http://local"), option.WithHTTPClient(resttest.Client(h)), option.WithoutAuthentication())
	noError(t, err)
	t.Cleanup(func() { noError(t, c.Close()) })
	return c
}

func TestCertificateManagerREST(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	now := time.Unix(1700000000, 0).UTC()
	s := Open(dir, func() time.Time { return now })
	t.Cleanup(func() { noError(t, s.Close()) })
	c := newClient(t, s)

	authRequest := &pb.CreateDnsAuthorizationRequest{Parent: global, DnsAuthorizationId: "auth", DnsAuthorization: &pb.DnsAuthorization{Domain: "example.com"}}
	createAuth, err := c.CreateDnsAuthorization(ctx, authRequest)
	noError(t, err)
	if !createAuth.Done() {
		t.Fatal("DNS authorization creation is pending")
	}
	auth, err := createAuth.Wait(ctx)
	noError(t, err)
	if auth.Name != global+"/dnsAuthorizations/auth" || auth.Type != pb.DnsAuthorization_FIXED_RECORD ||
		auth.GetDnsResourceRecord().GetName() != "_acme-challenge.example.com." || !auth.CreateTime.AsTime().Equal(now) {
		t.Fatalf("created DNS authorization: %v", auth)
	}
	_, err = c.CreateDnsAuthorization(ctx, authRequest)
	httpError(t, err, 409)
	authPatch, err := c.UpdateDnsAuthorization(ctx, &pb.UpdateDnsAuthorizationRequest{
		DnsAuthorization: &pb.DnsAuthorization{Name: auth.Name, Description: "dns", Labels: map[string]string{"env": "local"}},
		UpdateMask:       &fieldmaskpb.FieldMask{Paths: []string{"description", "labels"}},
	})
	noError(t, err)
	auth, err = authPatch.Wait(ctx)
	noError(t, err)
	if auth.Description != "dns" || auth.Labels["env"] != "local" || auth.Domain != "example.com" {
		t.Fatalf("updated authorization: %v", auth)
	}
	byNumber := strings.Replace(auth.Name, "test-project", gcplocal.ProjectNumber("test-project"), 1)
	gotAuth, err := c.GetDnsAuthorization(ctx, &pb.GetDnsAuthorizationRequest{Name: byNumber})
	noError(t, err)
	if !proto.Equal(gotAuth, auth) {
		t.Fatalf("get authorization: %v", gotAuth)
	}
	gotAuth, err = c.ListDnsAuthorizations(ctx, &pb.ListDnsAuthorizationsRequest{Parent: global}).Next()
	noError(t, err)
	if !proto.Equal(gotAuth, auth) {
		t.Fatalf("list authorization: %v", gotAuth)
	}

	certRequest := &pb.CreateCertificateRequest{Parent: global, CertificateId: "certificate", Certificate: &pb.Certificate{
		Type: &pb.Certificate_Managed{Managed: &pb.Certificate_ManagedCertificate{
			Domains: []string{"*.example.com"}, DnsAuthorizations: []string{global + "/dnsAuthorizations/missing"},
		}},
	}}
	_, err = c.CreateCertificate(ctx, certRequest)
	httpError(t, err, 404)
	certRequest.Certificate.GetManaged().DnsAuthorizations[0] = byNumber
	certRequest.Certificate.GetManaged().Domains[0] = "example.net"
	_, err = c.CreateCertificate(ctx, certRequest)
	httpError(t, err, 400)
	certRequest.Certificate.GetManaged().Domains[0] = "*.example.com"
	createCert, err := c.CreateCertificate(ctx, certRequest)
	noError(t, err)
	cert, err := createCert.Wait(ctx)
	noError(t, err)
	if cert.GetManaged().GetState() != pb.Certificate_ManagedCertificate_ACTIVE || cert.GetManaged().GetDnsAuthorizations()[0] != byNumber {
		t.Fatalf("managed certificate: %v", cert)
	}
	_, err = c.DeleteDnsAuthorization(ctx, &pb.DeleteDnsAuthorizationRequest{Name: auth.Name})
	httpError(t, err, 400)
	upCert, err := c.UpdateCertificate(ctx, &pb.UpdateCertificateRequest{
		Certificate: &pb.Certificate{Name: cert.Name, Description: "certificate"},
		UpdateMask:  &fieldmaskpb.FieldMask{Paths: []string{"description"}},
	})
	noError(t, err)
	cert, err = upCert.Wait(ctx)
	noError(t, err)
	gotCert, err := c.GetCertificate(ctx, &pb.GetCertificateRequest{Name: cert.Name})
	noError(t, err)
	if !proto.Equal(gotCert, cert) || gotCert.Description != "certificate" {
		t.Fatalf("patched certificate: %v", gotCert)
	}

	pemCert, pemKey, end := testPEM(t)
	selfRequest := &pb.CreateCertificateRequest{Parent: global, CertificateId: "self", Certificate: &pb.Certificate{
		Type: &pb.Certificate_SelfManaged{SelfManaged: &pb.Certificate_SelfManagedCertificate{PemCertificate: pemCert, PemPrivateKey: pemKey}},
	}}
	createSelf, err := c.CreateCertificate(ctx, selfRequest)
	noError(t, err)
	self, err := createSelf.Wait(ctx)
	noError(t, err)
	if self.GetSelfManaged().GetPemPrivateKey() != "" || self.PemCertificate != pemCert || !self.ExpireTime.AsTime().Equal(end) {
		t.Fatal("self-managed certificate missing public outputs or returned the private key")
	}
	pemCert, pemKey, _ = testPEM(t)
	rotate, err := c.UpdateCertificate(ctx, &pb.UpdateCertificateRequest{
		Certificate: &pb.Certificate{Name: self.Name, Type: &pb.Certificate_SelfManaged{
			SelfManaged: &pb.Certificate_SelfManagedCertificate{PemCertificate: pemCert, PemPrivateKey: pemKey},
		}},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"self_managed"}},
	})
	noError(t, err)
	self, err = rotate.Wait(ctx)
	noError(t, err)
	if self.PemCertificate != pemCert || self.GetSelfManaged().GetPemPrivateKey() != "" {
		t.Fatal("rotated certificate missing public outputs or returned the private key")
	}
	pager := iterator.NewPager(c.ListCertificates(ctx, &pb.ListCertificatesRequest{Parent: global}), 1, "")
	var page []*pb.Certificate
	token, err := pager.NextPage(&page)
	noError(t, err)
	if token == "" || len(page) != 1 || !proto.Equal(page[0], cert) {
		t.Fatalf("certificate page: %v, token %q", page, token)
	}
	page = nil
	token, err = pager.NextPage(&page)
	noError(t, err)
	if token != "" || len(page) != 1 || !proto.Equal(page[0], self) {
		t.Fatalf("second certificate page: %v, token %q", page, token)
	}

	mapRequest := &pb.CreateCertificateMapRequest{Parent: "projects/test-project/locations/us-central1", CertificateMapId: "map", CertificateMap: &pb.CertificateMap{}}
	_, err = c.CreateCertificateMap(ctx, mapRequest)
	httpError(t, err, 400)
	mapRequest.Parent = global
	createMap, err := c.CreateCertificateMap(ctx, mapRequest)
	noError(t, err)
	certMap, err := createMap.Wait(ctx)
	noError(t, err)
	upMap, err := c.UpdateCertificateMap(ctx, &pb.UpdateCertificateMapRequest{
		CertificateMap: &pb.CertificateMap{Name: certMap.Name, Description: "map"},
		UpdateMask:     &fieldmaskpb.FieldMask{Paths: []string{"description"}},
	})
	noError(t, err)
	certMap, err = upMap.Wait(ctx)
	noError(t, err)
	gotMap, err := c.GetCertificateMap(ctx, &pb.GetCertificateMapRequest{Name: certMap.Name})
	noError(t, err)
	if !proto.Equal(gotMap, certMap) || certMap.Description != "map" || len(certMap.GclbTargets) != 0 {
		t.Fatalf("patched map: %v", gotMap)
	}
	gotMap, err = c.ListCertificateMaps(ctx, &pb.ListCertificateMapsRequest{Parent: global}).Next()
	noError(t, err)
	if !proto.Equal(gotMap, certMap) {
		t.Fatalf("list map: %v", gotMap)
	}

	entryRequest := &pb.CreateCertificateMapEntryRequest{Parent: certMap.Name, CertificateMapEntryId: "entry", CertificateMapEntry: &pb.CertificateMapEntry{
		Match: &pb.CertificateMapEntry_Hostname{Hostname: "example.com"}, Certificates: []string{global + "/certificates/missing"},
	}}
	_, err = c.CreateCertificateMapEntry(ctx, entryRequest)
	httpError(t, err, 404)
	entryRequest.CertificateMapEntry.Certificates[0] = cert.Name
	createEntry, err := c.CreateCertificateMapEntry(ctx, entryRequest)
	noError(t, err)
	entry, err := createEntry.Wait(ctx)
	noError(t, err)
	if entry.State != pb.ServingState_ACTIVE {
		t.Fatalf("map entry state: %v", entry.State)
	}
	entryRequest.CertificateMapEntryId = "another-entry"
	_, err = c.CreateCertificateMapEntry(ctx, entryRequest)
	httpError(t, err, 409)
	_, err = c.DeleteCertificateMap(ctx, &pb.DeleteCertificateMapRequest{Name: certMap.Name})
	httpError(t, err, 400)
	_, err = c.DeleteCertificate(ctx, &pb.DeleteCertificateRequest{Name: cert.Name})
	httpError(t, err, 400)
	upEntry, err := c.UpdateCertificateMapEntry(ctx, &pb.UpdateCertificateMapEntryRequest{
		CertificateMapEntry: &pb.CertificateMapEntry{Name: entry.Name, Certificates: []string{self.Name}},
		UpdateMask:          &fieldmaskpb.FieldMask{Paths: []string{"certificates"}},
	})
	noError(t, err)
	entry, err = upEntry.Wait(ctx)
	noError(t, err)
	gotEntry, err := c.GetCertificateMapEntry(ctx, &pb.GetCertificateMapEntryRequest{Name: entry.Name})
	noError(t, err)
	if !proto.Equal(gotEntry, entry) || entry.GetHostname() != "example.com" || entry.Certificates[0] != self.Name {
		t.Fatalf("patched map entry: %v", gotEntry)
	}
	gotEntry, err = c.ListCertificateMapEntries(ctx, &pb.ListCertificateMapEntriesRequest{Parent: certMap.Name}).Next()
	noError(t, err)
	if !proto.Equal(gotEntry, entry) {
		t.Fatalf("list map entries: %v", gotEntry)
	}

	noError(t, s.Close())
	reopened := Open(dir, nil)
	t.Cleanup(func() { noError(t, reopened.Close()) })
	c = newClient(t, reopened)
	gotEntry, err = c.GetCertificateMapEntry(ctx, &pb.GetCertificateMapEntryRequest{Name: entry.Name})
	noError(t, err)
	if !proto.Equal(gotEntry, entry) {
		t.Fatalf("reopened map entry: %v", gotEntry)
	}
	_, err = c.DeleteCertificate(ctx, &pb.DeleteCertificateRequest{Name: self.Name})
	httpError(t, err, 400)
	persisted, err := c.GetOperation(ctx, &longrunningpb.GetOperationRequest{Name: createAuth.Name()})
	noError(t, err)
	if !persisted.Done {
		t.Fatalf("operation persisted without completion: %v", persisted)
	}
	pagerOps := iterator.NewPager(c.ListOperations(ctx, &longrunningpb.ListOperationsRequest{Name: global}), 1, "")
	var ops []*longrunningpb.Operation
	opToken, err := pagerOps.NextPage(&ops)
	noError(t, err)
	if len(ops) != 1 || opToken == "" {
		t.Fatalf("operation page: %v, token %q", ops, opToken)
	}
	noError(t, c.CancelOperation(ctx, &longrunningpb.CancelOperationRequest{Name: persisted.Name}))
	noError(t, c.DeleteOperation(ctx, &longrunningpb.DeleteOperationRequest{Name: persisted.Name}))
	_, err = c.GetOperation(ctx, &longrunningpb.GetOperationRequest{Name: persisted.Name})
	httpError(t, err, 404)
	_, err = c.GetTrustConfig(ctx, &pb.GetTrustConfigRequest{Name: global + "/trustConfigs/out-of-scope"})
	httpError(t, err, 501)

	delEntry, err := c.DeleteCertificateMapEntry(ctx, &pb.DeleteCertificateMapEntryRequest{Name: entry.Name})
	noError(t, err)
	noError(t, delEntry.Wait(ctx))
	delMap, err := c.DeleteCertificateMap(ctx, &pb.DeleteCertificateMapRequest{Name: certMap.Name})
	noError(t, err)
	noError(t, delMap.Wait(ctx))
	for _, name := range []string{cert.Name, self.Name} {
		delCert, err := c.DeleteCertificate(ctx, &pb.DeleteCertificateRequest{Name: name})
		noError(t, err)
		noError(t, delCert.Wait(ctx))
	}
	delAuth, err := c.DeleteDnsAuthorization(ctx, &pb.DeleteDnsAuthorizationRequest{Name: auth.Name})
	noError(t, err)
	noError(t, delAuth.Wait(ctx))
	op, err := c.GetOperation(ctx, &longrunningpb.GetOperationRequest{Name: delAuth.Name()})
	noError(t, err)
	if !op.Done || !op.GetResponse().MessageIs(&emptypb.Empty{}) {
		t.Fatalf("delete operation: %v", op)
	}
	_, err = c.GetDnsAuthorization(ctx, &pb.GetDnsAuthorizationRequest{Name: auth.Name})
	httpError(t, err, 404)
}

func TestRegionalCertificate(t *testing.T) {
	s := Open(t.TempDir(), nil)
	t.Cleanup(func() { noError(t, s.Close()) })
	c := newClient(t, s)
	ctx := t.Context()
	const parent = "projects/test-project/locations/europe-west1"
	op, err := c.CreateDnsAuthorization(ctx, &pb.CreateDnsAuthorizationRequest{
		Parent: parent, DnsAuthorizationId: "regional", DnsAuthorization: &pb.DnsAuthorization{
			Domain: "example.org", Type: pb.DnsAuthorization_PER_PROJECT_RECORD,
		},
	})
	noError(t, err)
	auth, err := op.Wait(ctx)
	noError(t, err)
	certOp, err := c.CreateCertificate(ctx, &pb.CreateCertificateRequest{
		Parent: parent, CertificateId: "regional", Certificate: &pb.Certificate{
			Type: &pb.Certificate_Managed{Managed: &pb.Certificate_ManagedCertificate{
				Domains: []string{"example.org"}, DnsAuthorizations: []string{auth.Name},
				IssuanceConfig: parent + "/certificateIssuanceConfigs/issuer",
			}},
		},
	})
	noError(t, err)
	cert, err := certOp.Wait(ctx)
	noError(t, err)
	if cert.Name != parent+"/certificates/regional" || cert.GetManaged().GetIssuanceConfig() != parent+"/certificateIssuanceConfigs/issuer" {
		t.Fatalf("regional certificate: %v", cert)
	}
}

func TestCertificateManagerGateway(t *testing.T) {
	dir := t.TempDir()
	s := Open(dir, nil)
	t.Cleanup(func() { noError(t, s.Close()) })
	h, err := s.Handler()
	noError(t, err)
	gw := gateway.New(dir)
	t.Cleanup(func() { gw.Close() })
	gw.Mount("certificate_manager", h)

	// The route reaches Certificate Manager even when the project ID is invalid.
	w := httptest.NewRecorder()
	gw.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/certificate_manager/v1/projects/p/locations/global/certificates", nil))
	if w.Code != 400 || !strings.Contains(w.Body.String(), "Invalid project") {
		t.Fatalf("gateway response = %d %s", w.Code, w.Body)
	}

	c := newClient(t, s)
	op, err := c.CreateCertificate(t.Context(), &pb.CreateCertificateRequest{Parent: global, CertificateId: "managed",
		Certificate: &pb.Certificate{Type: &pb.Certificate_Managed{Managed: &pb.Certificate_ManagedCertificate{Domains: []string{"example.com"}}}},
	})
	noError(t, err)
	cert, err := op.Wait(t.Context())
	noError(t, err)
	w = httptest.NewRecorder()
	gw.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/certificate_manager/v1/"+global+"/certificates", nil))
	var list struct {
		Certificates []struct{ Name, Scope string }
	}
	noError(t, json.Unmarshal(w.Body.Bytes(), &list))
	if w.Code != 200 || len(list.Certificates) != 1 || list.Certificates[0].Name != cert.Name || list.Certificates[0].Scope != "DEFAULT" {
		t.Fatalf("gateway response = %d %s", w.Code, w.Body)
	}
}
