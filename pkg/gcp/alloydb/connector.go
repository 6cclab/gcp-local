package alloydb

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"database/sql"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"slices"
	"strings"
	"time"

	"cloud.google.com/go/alloydb/apiv1/alloydbpb"
	alpha "cloud.google.com/go/alloydb/apiv1alpha/alloydbpb"
	beta "cloud.google.com/go/alloydb/apiv1beta/alloydbpb"
	mdx "cloud.google.com/go/alloydb/connectors/apiv1/connectorspb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/6cclab/stackyard/pkg/containers/dbserver"
	"github.com/6cclab/stackyard/pkg/gcp/iamcheck"
	"github.com/6cclab/stackyard/pkg/gcp/rest"
)

type connectorTarget struct {
	name, uid, clusterUID string
}

func connectorDNS(uid string) string { return uid + ".alloydb.localhost" }

func (s *Service) clusterCALocked(project, uid string) (*dbserver.CA, error) {
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	var der, key []byte
	err = db.QueryRow("SELECT cert, key FROM alloydb_cas WHERE uid = ?", uid).Scan(&der, &key)
	if err == nil {
		return dbserver.DecodeCA(der, key)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	ca, err := dbserver.NewCA("AlloyDB "+uid, s.opts.Now())
	if err != nil {
		return nil, err
	}
	key, err = x509.MarshalPKCS8PrivateKey(ca.Key)
	if err != nil {
		return nil, err
	}
	_, err = db.Exec("INSERT INTO alloydb_cas (uid, cert, key) VALUES (?, ?, ?)", uid, ca.Root.Raw, key)
	return ca, err
}

func (s *Service) GenerateClientCertificate(ctx context.Context, r *alloydbpb.GenerateClientCertificateRequest) (*alloydbpb.GenerateClientCertificateResponse, error) {
	cluster, err := s.GetCluster(ctx, &alloydbpb.GetClusterRequest{Name: r.GetParent()})
	if err != nil {
		return nil, err
	}
	key, err := dbserver.ParsePublicKey(r.GetPublicKey())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "Invalid public key.")
	}
	duration := time.Hour
	if d := r.GetCertDuration(); d != nil {
		duration = d.AsDuration()
		if !d.IsValid() || duration < time.Hour || duration > 24*time.Hour {
			return nil, status.Error(codes.InvalidArgument, "cert_duration must be between 1 and 24 hours.")
		}
	}
	s.mu.Lock()
	n, _ := parseCluster(cluster.GetName())
	ca, err := s.clusterCALocked(n.Project, cluster.GetUid())
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	cert := &x509.Certificate{
		Subject:     pkix.Name{CommonName: iamcheck.PrincipalFrom(ctx).Member},
		NotAfter:    s.opts.Now().Add(duration),
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	if r.GetUseMetadataExchange() {
		cert.Subject.OrganizationalUnit = append(cert.Subject.OrganizationalUnit, "metadata-exchange")
	}
	if iamcheck.PrincipalFrom(ctx).Admin {
		cert.Subject.OrganizationalUnit = append(cert.Subject.OrganizationalUnit, "local-admin")
	}
	leaf, err := ca.Issue(cert, key)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "Unable to sign the public key.")
	}
	root := dbserver.CertPEM(ca.Root.Raw)
	return &alloydbpb.GenerateClientCertificateResponse{PemCertificateChain: []string{dbserver.CertPEM(leaf.Raw), root}, CaCert: root}, nil
}

type alphaConnector struct {
	alpha.UnimplementedAlloyDBAdminServer
	s *Service
}

func (a alphaConnector) GetConnectionInfo(ctx context.Context, r *alpha.GetConnectionInfoRequest) (*alpha.ConnectionInfo, error) {
	info, err := a.s.GetConnectionInfo(ctx, &alloydbpb.GetConnectionInfoRequest{Parent: r.GetParent()})
	if err != nil {
		return nil, err
	}
	dns := connectorDNS(info.GetInstanceUid())
	return &alpha.ConnectionInfo{Name: info.Name, IpAddress: dns, PublicIpAddress: dns, PscDnsName: dns, InstanceUid: info.InstanceUid}, nil
}

func (a alphaConnector) GenerateClientCertificate(ctx context.Context, r *alpha.GenerateClientCertificateRequest) (*alpha.GenerateClientCertificateResponse, error) {
	res, err := a.s.GenerateClientCertificate(ctx, &alloydbpb.GenerateClientCertificateRequest{
		Parent: r.GetParent(), PublicKey: r.GetPublicKey(), CertDuration: r.GetCertDuration(), UseMetadataExchange: r.GetUseMetadataExchange(),
	})
	if err != nil {
		return nil, err
	}
	return &alpha.GenerateClientCertificateResponse{PemCertificateChain: res.PemCertificateChain, CaCert: res.CaCert}, nil
}

type betaConnector struct {
	beta.UnimplementedAlloyDBAdminServer
	a alphaConnector
}

func (b betaConnector) GetConnectionInfo(ctx context.Context, r *beta.GetConnectionInfoRequest) (*beta.ConnectionInfo, error) {
	info, err := b.a.GetConnectionInfo(ctx, &alpha.GetConnectionInfoRequest{Parent: r.GetParent()})
	if err != nil {
		return nil, err
	}
	return &beta.ConnectionInfo{Name: info.Name, IpAddress: info.IpAddress, PublicIpAddress: info.PublicIpAddress, PscDnsName: info.PscDnsName, InstanceUid: info.InstanceUid}, nil
}

func (b betaConnector) GenerateClientCertificate(ctx context.Context, r *beta.GenerateClientCertificateRequest) (*beta.GenerateClientCertificateResponse, error) {
	res, err := b.a.GenerateClientCertificate(ctx, &alpha.GenerateClientCertificateRequest{
		Parent: r.GetParent(), PublicKey: r.GetPublicKey(), CertDuration: r.GetCertDuration(), UseMetadataExchange: r.GetUseMetadataExchange(),
	})
	if err != nil {
		return nil, err
	}
	return &beta.GenerateClientCertificateResponse{PemCertificateChain: res.PemCertificateChain, CaCert: res.CaCert}, nil
}

func (s *Service) registerConnectors(g *grpc.Server, r *rest.Handler) error {
	a := alphaConnector{s: s}
	names := []string{"GetConnectionInfo", "GenerateClientCertificate"}
	if err := r.RegisterLocal(g, alpha.AlloyDBAdmin_ServiceDesc, alpha.File_google_cloud_alloydb_v1alpha_service_proto.Services().ByName("AlloyDBAdmin"), a, names...); err != nil {
		return err
	}
	return r.RegisterLocal(g, beta.AlloyDBAdmin_ServiceDesc, beta.File_google_cloud_alloydb_v1beta_service_proto.Services().ByName("AlloyDBAdmin"), betaConnector{a: a}, names...)
}

func (s *Service) ListenConnectors(address string) (net.Addr, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ctx.Err() != nil || s.connector != nil {
		return nil, errors.New("the AlloyDB connector listener is already configured or stopping")
	}
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return nil, err
	}
	s.connector = listener
	s.wg.Go(func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			s.wg.Go(func() { s.serveConnector(conn) })
		}
	})
	return listener.Addr(), nil
}

func (s *Service) serveConnector(raw net.Conn) {
	defer raw.Close()
	cancel := context.AfterFunc(s.ctx, func() { raw.Close() })
	defer cancel()
	_ = raw.SetDeadline(time.Now().Add(15 * time.Second))
	var target connectorTarget
	client := tls.Server(raw, &tls.Config{
		MinVersion: tls.VersionTLS13,
		GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			s.mu.Lock()
			defer s.mu.Unlock()
			target = s.targets[strings.ToLower(hello.ServerName)]
			n, id, err := parseChild(target.name, "instances")
			if err != nil {
				return nil, errors.New("unknown AlloyDB instance")
			}
			inst, err := s.loadInstanceLocked(n, id)
			if err != nil || inst.Uid != target.uid {
				return nil, errors.New("unknown AlloyDB instance")
			}
			row, err := s.loadClusterLocked(n)
			if err != nil || row.c.Uid != target.clusterUID {
				return nil, errors.New("unknown AlloyDB cluster")
			}
			ca, err := s.clusterCALocked(n.Project, target.clusterUID)
			if err != nil {
				return nil, err
			}
			pair, err := ca.KeyPair(dbserver.ServerCertificate(hello.ServerName, hello.ServerName))
			if err != nil {
				return nil, err
			}
			return &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{pair},
				ClientCAs: ca.Trust(), ClientAuth: tls.RequireAndVerifyClientCert, Time: s.opts.Now}, nil
		},
	})
	if err := client.HandshakeContext(s.ctx); err != nil {
		return
	}
	peer := client.ConnectionState().PeerCertificates[0]
	member := peer.Subject.CommonName
	autoIAM := false
	if slices.Contains(peer.Subject.OrganizationalUnit, "metadata-exchange") {
		var ok bool
		autoIAM, member, ok = s.exchangeMetadata(client, target.name, member)
		if !ok {
			return
		}
	} else if s.opts.Allowed != nil && !slices.Contains(peer.Subject.OrganizationalUnit, "local-admin") && !s.opts.Allowed(member, "alloydb.instances.connect", target.name) {
		return
	}
	n, id, err := parseChild(target.name, "instances")
	if err != nil {
		return
	}
	s.mu.Lock()
	instance, err := s.loadInstanceLocked(n, id)
	rn := s.runs[n.String()]
	if instance.GetInstanceType() == alloydbpb.Instance_READ_POOL {
		rn = s.runs[target.name]
	}
	s.mu.Unlock()
	if err != nil || instance.Uid != target.uid || !rn.isReady() {
		return
	}
	if !autoIAM {
		member = ""
	}
	if instance.GetInstanceType() == alloydbpb.Instance_READ_POOL {
		addr := rn.poolAddress()
		if addr != "" {
			s.relayClient(s.ctx, client, addr, n, target.name, member)
		}
		return
	}
	s.relayClient(s.ctx, client, rn.addr, n, target.name, member)
}

func (s *Service) exchangeMetadata(conn net.Conn, resource, member string) (bool, string, bool) {
	var size uint32
	if binary.Read(conn, binary.BigEndian, &size) != nil || size > 64<<10 {
		return false, "", false
	}
	payload := make([]byte, size)
	if _, err := io.ReadFull(conn, payload); err != nil {
		return false, "", false
	}
	request := &mdx.MetadataExchangeRequest{}
	if proto.Unmarshal(payload, request) != nil {
		return false, "", false
	}
	autoIAM := request.GetAuthType() == mdx.MetadataExchangeRequest_AUTO_IAM
	allowed := true
	principal, err := s.opts.Tokens.Resolve(request.GetOauth2Token())
	if s.opts.Allowed != nil {
		allowed = err == nil && principal.Member == member &&
			(principal.Admin || s.opts.Allowed(member, "alloydb.instances.connect", resource))
	}
	if autoIAM {
		allowed = allowed && err == nil && principal.Member != ""
	}
	response := &mdx.MetadataExchangeResponse{ResponseCode: mdx.MetadataExchangeResponse_OK}
	if !allowed {
		response.ResponseCode = mdx.MetadataExchangeResponse_ERROR
		response.Error = "Permission alloydb.instances.connect denied."
	}
	payload, err = proto.Marshal(response)
	if err != nil {
		return false, "", false
	}
	frame := binary.BigEndian.AppendUint32(nil, uint32(len(payload)))
	_, err = conn.Write(append(frame, payload...))
	return autoIAM, principal.Member, err == nil && allowed
}
