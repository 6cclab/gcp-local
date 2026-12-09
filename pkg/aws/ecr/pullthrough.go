package ecr

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
	"github.com/6cclab/stackyard/pkg/registry"
)

// pullThroughRefresh is how long a cached tag is trusted before the next pull
// asks the upstream registry whether it moved. AWS checks once every 24 hours.
const pullThroughRefresh = 24 * time.Hour

// SecretReader reads the Secrets Manager secret that holds an upstream
// registry's credentials.
type SecretReader interface {
	ReadSecretString(ctx context.Context, arn string) (string, error)
}

// SetSecretReader says where pull through cache credentials (credentialArn)
// are read from. Without it, upstream registries are pulled anonymously.
func (s *Service) SetSecretReader(r SecretReader) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.secrets = r
}

// resolveRepository finds the repository a registry request is for. It also
// does what ECR does on its own: pull an image through a cache rule from its
// upstream registry on the first pull, and create a repository on the first
// push when a creation template allows CREATE_ON_PUSH.
func (s *Service) resolveRepository(r *http.Request, p registry.Path, db *sql.DB, ref repoRef) error {
	read := r.Method == http.MethodGet || r.Method == http.MethodHead
	if read && (p.Kind == "manifests" || p.Kind == "blobs") {
		if err := s.pullThrough(r.Context(), p, db, ref); err != nil {
			return err
		}
	}
	_, err := repository(db, ref)
	if err != nil && !read && (p.Kind == "uploads" || p.Kind == "manifests") && protocol.AsError(err).Code == "RepositoryNotFoundException" {
		if _, ok, templateErr := templateFor(db, ref.region, ref.name, forPush); templateErr != nil {
			return templateErr
		} else if ok {
			return s.createFromTemplate(db, ref, forPush, s.now())
		}
	}
	return err
}

// cacheRuleFor finds the pull through cache rule with the longest prefix that
// covers the repository, and the repository to pull from upstream.
func cacheRuleFor(db *sql.DB, ref repoRef) (cacheRule, string, bool, error) {
	prefixes, err := objectNames(db, ref.region, "cacheRule")
	if err != nil {
		return cacheRule{}, "", false, err
	}
	best := ""
	for _, prefix := range prefixes {
		if strings.HasPrefix(ref.name, prefix+"/") && len(prefix) > len(best) {
			best = prefix
		}
	}
	if best == "" {
		return cacheRule{}, "", false, nil
	}
	var rule cacheRule
	if err := load(db, ref.region, "cacheRule", best, &rule); err != nil {
		return rule, "", false, err
	}
	upstream := strings.TrimPrefix(ref.name, best+"/")
	if rule.UpstreamPrefix != "" {
		upstream = strings.Trim(rule.UpstreamPrefix, "/") + "/" + upstream
	}
	return rule, upstream, true, nil
}

func upstreamError(format string, args ...any) error {
	return bad("UnableToGetUpstreamImageException", format, args...)
}

func (s *Service) pullThrough(ctx context.Context, p registry.Path, db *sql.DB, ref repoRef) error {
	rule, upstream, ok, err := cacheRuleFor(db, ref)
	if err != nil || !ok {
		return err
	}
	missing := false
	if _, err := repository(db, ref); err != nil {
		if protocol.AsError(err).Code != "RepositoryNotFoundException" {
			return err
		}
		missing = true
	}
	switch p.Kind {
	case "manifests":
		fetch := missing
		if !missing {
			_, err := registry.GetManifest(db, ref.registryRepo(), p.Ref)
			switch {
			case errors.Is(err, sql.ErrNoRows):
				fetch = true
			case err != nil:
				return err
			case !registry.DigestPattern.MatchString(p.Ref):
				fetch = s.cacheStale(db, ref, p.Ref)
			}
		}
		if !fetch {
			return nil
		}
		err := s.cacheManifest(ctx, db, ref, rule, upstream, p.Ref, missing)
		if err != nil && !missing {
			// The upstream registry is down or moved on: serve what is cached.
			log.Printf("ecr: refresh %s from %s: %v", ref.path(), rule.URL, err)
			return nil
		}
		return err
	case "blobs":
		if missing || s.files(ref).HasBlob(db, p.Ref) || !registry.DigestPattern.MatchString(p.Ref) {
			return nil
		}
		// A blob the upstream doesn't have is reported as unknown by the registry.
		if err := s.cacheBlob(ctx, db, ref, rule, upstream, p.Ref); err != nil {
			log.Printf("ecr: pull blob %s of %s from %s: %v", p.Ref, ref.path(), rule.URL, err)
		}
	}
	return nil
}

func (s *Service) cacheStale(db *sql.DB, ref repoRef, tag string) bool {
	var checked int64
	if err := load(db, ref.region, "cacheCheck", ref.name+":"+tag, &checked); err != nil {
		return true
	}
	return s.now().Sub(time.UnixMilli(checked)) >= pullThroughRefresh
}

// upstreamRef names an image in the upstream registry: reference is a tag or
// a digest.
func upstreamRef(rule cacheRule, upstream, reference string) (name.Reference, error) {
	host := strings.TrimSuffix(strings.TrimPrefix(strings.TrimPrefix(rule.URL, "https://"), "http://"), "/")
	separator := ":"
	if registry.DigestPattern.MatchString(reference) {
		separator = "@"
	}
	return name.ParseReference(host + "/" + upstream + separator + reference)
}

// upstreamAuth reads the credentials of a rule from its Secrets Manager
// secret: {"username": ..., "accessToken": ...}.
func (s *Service) upstreamAuth(ctx context.Context, rule cacheRule, ref repoRef) (authn.Authenticator, error) {
	if rule.CredentialARN == nil || *rule.CredentialARN == "" {
		return authn.Anonymous, nil
	}
	if s.secrets == nil {
		return nil, upstreamError("Secrets Manager isn't running, so the credentials in %s can't be read.", *rule.CredentialARN)
	}
	ctx = protocol.WithCaller(ctx, protocol.Caller{Account: ref.account, Region: ref.region})
	text, err := s.secrets.ReadSecretString(ctx, *rule.CredentialARN)
	if err != nil {
		return nil, upstreamError("The credentials in %s can't be read: %s", *rule.CredentialARN, protocol.AsError(err).Message)
	}
	var secret struct {
		Username    string `json:"username"`
		AccessToken string `json:"accessToken"`
	}
	if err := json.Unmarshal([]byte(text), &secret); err != nil || secret.Username == "" || secret.AccessToken == "" {
		return nil, upstreamError("The secret %s must be JSON with username and accessToken.", *rule.CredentialARN)
	}
	return authn.FromConfig(authn.AuthConfig{Username: secret.Username, Password: secret.AccessToken}), nil
}

// cacheManifest pulls a manifest and, for an image, its blobs from the
// upstream registry into the repository, creating the repository from a
// PULL_THROUGH_CACHE template first when it doesn't exist. An index is stored
// as it is; the images it lists are pulled when a client asks for them.
func (s *Service) cacheManifest(ctx context.Context, db *sql.DB, ref repoRef, rule cacheRule, upstream, reference string, missing bool) error {
	source, err := upstreamRef(rule, upstream, reference)
	if err != nil {
		return upstreamError("The upstream registry URL %q isn't valid.", rule.URL)
	}
	auth, err := s.upstreamAuth(ctx, rule, ref)
	if err != nil {
		return err
	}
	options := []remote.Option{remote.WithContext(ctx), remote.WithAuth(auth)}
	desc, err := remote.Get(source, options...)
	if err != nil {
		return upstreamError("The image %s can't be pulled from the upstream registry: %s", source.String(), err.Error())
	}
	if missing {
		if err := s.createFromTemplate(db, ref, forPullThrough, s.now()); err != nil {
			return err
		}
	}
	repo := ref.registryRepo()
	digest, mediaType := desc.Digest.String(), string(desc.MediaType)
	isTag := !registry.DigestPattern.MatchString(reference)
	if registry.IsIndex(mediaType) {
		_, err := db.Exec(`INSERT INTO ar_manifests (repo, image, digest, media_type, content, created) VALUES (?, ?, ?, ?, ?, ?)
  ON CONFLICT (repo, image, digest) DO NOTHING`, repo.Key, repo.Image, digest, mediaType, desc.Manifest, s.now().Format(time.RFC3339Nano))
		if err != nil {
			return err
		}
		if isTag {
			err = registry.SetTag(db, repo, reference, digest)
		}
		if err != nil {
			return err
		}
	} else {
		manifest, _, err := registry.ParseManifest(desc.Manifest, mediaType)
		if err != nil {
			return upstreamError("The upstream manifest %s isn't valid: %s", source.String(), err.Error())
		}
		for _, blob := range manifest.Blobs() {
			if s.files(ref).HasBlob(db, blob.Digest) {
				continue
			}
			if err := s.cacheBlob(ctx, db, ref, rule, upstream, blob.Digest); err != nil {
				return err
			}
		}
		key := digest
		if isTag {
			key = reference
		}
		if _, err := registry.PutManifest(db, repo, key, desc.Manifest, mediaType, s.now(), nil); err != nil {
			return upstreamError("The image %s can't be stored: %s", source.String(), err.Error())
		}
	}
	if isTag {
		return save(db, ref.region, "cacheCheck", ref.name+":"+reference, s.now().UnixMilli())
	}
	return nil
}

func (s *Service) cacheBlob(ctx context.Context, db *sql.DB, ref repoRef, rule cacheRule, upstream, digest string) error {
	source, err := upstreamRef(rule, upstream, digest)
	if err != nil {
		return err
	}
	digestRef, ok := source.(name.Digest)
	if !ok {
		return fmt.Errorf("%s isn't a digest", digest)
	}
	auth, err := s.upstreamAuth(ctx, rule, ref)
	if err != nil {
		return err
	}
	layer, err := remote.Layer(digestRef, remote.WithContext(ctx), remote.WithAuth(auth))
	if err != nil {
		return upstreamError("The layer %s can't be pulled from the upstream registry: %s", digest, err.Error())
	}
	body, err := layer.Compressed()
	if err != nil {
		return upstreamError("The layer %s can't be pulled from the upstream registry: %s", digest, err.Error())
	}
	defer body.Close()
	files := s.files(ref)
	id, err := files.Start()
	if err != nil {
		return err
	}
	if _, err := files.Append(id, 0, body); err != nil {
		return err
	}
	_, err = files.Complete(db, id, digest, s.now())
	return err
}
