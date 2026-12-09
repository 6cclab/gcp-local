package artifactregistry

import (
	"bytes"
	"crypto"
	"database/sql"
	"errors"
	"net/http"
	"path/filepath"
	"strings"

	"cloud.google.com/go/artifactregistry/apiv1/artifactregistrypb"
	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/armor"
	"github.com/ProtonMail/go-crypto/openpgp/clearsign"
	"github.com/ProtonMail/go-crypto/openpgp/packet"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/seal"
)

const aptKeySchema = `CREATE TABLE ar_apt_keys (repo TEXT PRIMARY KEY, private_key BLOB NOT NULL);`
const aptKeyPath = "/doc/repo-signing-key.gpg"

func (a *artReq) aptKey() (*openpgp.Entity, error) {
	sealer, err := seal.FromFile(filepath.Join(a.s.stateDir, "artifactregistry.key"))
	if err != nil {
		return nil, err
	}
	var stored []byte
	err = a.db.QueryRow(`SELECT private_key FROM ar_apt_keys WHERE repo = ?`, a.repo.Name).Scan(&stored)
	if err == nil {
		data, err := sealer.Open(stored, a.repo.Name)
		if err != nil {
			return nil, err
		}
		keys, err := openpgp.ReadKeyRing(bytes.NewReader(data))
		if err != nil {
			return nil, err
		}
		return keys[0], nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	cfg := &packet.Config{Time: a.s.now, DefaultHash: crypto.SHA256, Algorithm: packet.PubKeyAlgoRSA, RSABits: 2048}
	key, err := openpgp.NewEntity("Artifact Registry "+a.n.ID, "", "", cfg)
	if err != nil {
		return nil, err
	}
	var data bytes.Buffer
	if err := key.SerializePrivateWithoutSigning(&data, cfg); err != nil {
		return nil, err
	}
	_, err = a.db.Exec(`INSERT INTO ar_apt_keys (repo, private_key) VALUES (?, ?)`, a.repo.Name, sealer.Seal(data.Bytes(), a.repo.Name))
	return key, err
}

func (a *artReq) aptSigned(name string, release []byte) {
	key, err := a.aptKey()
	if err != nil {
		a.plain(500, err.Error())
		return
	}
	var out bytes.Buffer
	cfg := &packet.Config{Time: a.s.now, DefaultHash: crypto.SHA256}
	if name == "InRelease" {
		writer, signErr := clearsign.Encode(&out, key.PrivateKey, cfg)
		err = signErr
		if err == nil {
			_, err = writer.Write(release)
			err = errors.Join(err, writer.Close())
		}
	} else {
		err = openpgp.ArmoredDetachSign(&out, key, bytes.NewReader(release), cfg)
	}
	if err != nil {
		a.plain(500, err.Error())
		return
	}
	a.bytes("application/pgp-signature", out.Bytes())
}

func (a *artReq) aptPublicKey() {
	key, err := a.aptKey()
	if err != nil {
		a.plain(500, err.Error())
		return
	}
	var out bytes.Buffer
	if err := armorPublicKeys(&out, []*openpgp.Entity{key}); err != nil {
		a.plain(500, err.Error())
		return
	}
	a.bytes("application/pgp-keys", out.Bytes())
}

func armorPublicKeys(out *bytes.Buffer, keys []*openpgp.Entity) error {
	w, err := armor.Encode(out, openpgp.PublicKeyType, nil)
	if err != nil {
		return err
	}
	for _, key := range keys {
		if err := key.Serialize(w); err != nil {
			return err
		}
	}
	return w.Close()
}

// The hosted key URL is location-wide. On the shared local host, combine
// public keys, optionally filtering by location or an exact repository name.
func (s *Service) serveAptKeys(w http.ResponseWriter, r *http.Request) bool {
	if r.URL.Path != aptKeyPath && r.URL.Path != "/apt"+aptKeyPath {
		return false
	}
	a := &artReq{s: s, w: w, r: r}
	if !a.read() {
		a.plain(405, "Method not allowed")
		return true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	projects, err := gcplocal.ListProjects(s.stateDir)
	if err != nil {
		a.plain(500, err.Error())
		return true
	}
	var keys []*openpgp.Entity
	for _, project := range projects {
		db, err := s.db(project)
		if err != nil {
			a.plain(500, err.Error())
			return true
		}
		rows, err := db.Query(`SELECT spec FROM ar_repositories ORDER BY name`)
		if err != nil {
			a.plain(500, err.Error())
			return true
		}
		var repos []*artifactregistrypb.Repository
		for rows.Next() {
			var spec string
			repo := &artifactregistrypb.Repository{}
			if rows.Scan(&spec) == nil && protojsonUnmarshal(spec, repo) == nil &&
				repo.Format == artifactregistrypb.Repository_APT && repo.Mode != artifactregistrypb.Repository_REMOTE_REPOSITORY {
				repos = append(repos, repo)
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			a.plain(500, err.Error())
			return true
		}
		for _, repo := range repos {
			n, err := parseRepo(repo.Name)
			if err != nil {
				continue
			}
			if location := r.URL.Query().Get("location"); location != "" && n.Location != location {
				continue
			}
			if name := strings.TrimSpace(r.URL.Query().Get("repository")); name != "" && name != repo.Name {
				continue
			}
			a.db, a.repo, a.n = db, repo, n
			key, err := a.aptKey()
			if err != nil {
				a.plain(500, err.Error())
				return true
			}
			keys = append(keys, key)
		}
	}
	if len(keys) == 0 {
		a.plain(404, "No apt signing keys found")
		return true
	}
	var out bytes.Buffer
	if err := armorPublicKeys(&out, keys); err != nil {
		a.plain(500, err.Error())
		return true
	}
	a.bytes("application/pgp-keys", out.Bytes())
	return true
}
