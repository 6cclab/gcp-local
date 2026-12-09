package certmanager

import (
	"crypto/tls"
	"database/sql"
	"net/url"
	"path/filepath"
	"strings"

	pb "cloud.google.com/go/certificatemanager/apiv1/certificatemanagerpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/6cclab/stackyard/pkg/seal"
)

const tlsKeysMigration = `
CREATE TABLE certmanager_tls_keys (
	name TEXT PRIMARY KEY REFERENCES certmanager_resources(name) ON DELETE CASCADE,
	private_key BLOB NOT NULL
);
`

// TLSMaterial holds the inputs for a local TLS handshake.
type TLSMaterial struct {
	Domains     []string
	Certificate *tls.Certificate
}

func (s *Service) saveTLSKey(tx *sql.Tx, name, key string) error {
	sealer, err := seal.FromFile(filepath.Join(s.stateDir, "certmanager-tls.key"))
	if err != nil {
		return err
	}
	_, err = tx.Exec(`INSERT INTO certmanager_tls_keys (name, private_key) VALUES (?, ?)
		ON CONFLICT (name) DO UPDATE SET private_key = excluded.private_key`, name, sealer.Seal([]byte(key), name))
	return err
}

// TLSCertificates resolves a map entry for SNI and returns its TLS material.
func (s *Service) TLSCertificates(link, host string) ([]TLSMaterial, error) {
	if strings.Contains(link, "://") || strings.HasPrefix(link, "//") {
		u, err := url.Parse(link)
		if err != nil {
			return nil, err
		}
		link = strings.TrimPrefix(strings.TrimPrefix(u.Path, "/"), "v1/")
	}
	project, _, name, err := s.resourceName(link, "certificateMaps")
	if err != nil {
		return nil, err
	}
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	matches := []string{host}
	if alias, ok := strings.CutSuffix(host, ".localhost"); ok {
		matches = append(matches, alias)
	}
	for _, candidate := range append([]string(nil), matches...) {
		if _, suffix, ok := strings.Cut(candidate, "."); ok {
			matches = append(matches, "*."+suffix)
		}
	}
	matches = append(matches, "PRIMARY")
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	for _, match := range matches {
		var entryName string
		err := db.QueryRow(`SELECT name FROM certmanager_resources WHERE collection = ? AND entry_match = ?`, name+"/certificateMapEntries", match).Scan(&entryName)
		if err == sql.ErrNoRows {
			continue
		}
		if err != nil {
			return nil, err
		}
		entry := &pb.CertificateMapEntry{}
		if err := readResource(db, entryName, entry); err != nil {
			return nil, err
		}
		var out []TLSMaterial
		for _, link := range entry.Certificates {
			cert := &pb.Certificate{}
			if err := readResource(db, link, cert); err != nil {
				return nil, err
			}
			if managed := cert.GetManaged(); managed != nil {
				out = append(out, TLSMaterial{Domains: managed.GetDomains()})
				continue
			}
			var encrypted []byte
			if err := db.QueryRow(`SELECT private_key FROM certmanager_tls_keys WHERE name = ?`, link).Scan(&encrypted); err != nil {
				return nil, err
			}
			sealer, err := seal.FromFile(filepath.Join(s.stateDir, "certmanager-tls.key"))
			if err != nil {
				return nil, err
			}
			key, err := sealer.Open(encrypted, link)
			if err != nil {
				return nil, err
			}
			pair, err := tls.X509KeyPair([]byte(cert.GetPemCertificate()), key)
			if err != nil {
				return nil, err
			}
			out = append(out, TLSMaterial{Certificate: &pair})
		}
		return out, nil
	}
	return nil, status.Errorf(codes.NotFound, "No certificate map entry matches %q.", host)
}
