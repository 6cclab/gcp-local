package ecr

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
	"github.com/6cclab/stackyard/pkg/registry"
)

type imageID struct {
	Digest string `json:"imageDigest,omitempty"`
	Tag    string `json:"imageTag,omitempty"`
}

type imageDetail struct {
	repositoryInput
	Digest            string        `json:"imageDigest"`
	Tags              []string      `json:"imageTags"`
	Size              int64         `json:"imageSizeInBytes"`
	Pushed            protocol.Time `json:"imagePushedAt"`
	MediaType         string        `json:"imageManifestMediaType"`
	ArtifactMediaType string        `json:"artifactMediaType,omitempty"`
}

type imageFilter struct {
	TagStatus string `json:"tagStatus"`
}

type listImagesInput struct {
	repositoryInput
	pageInput
	Filter imageFilter `json:"filter"`
}

type describeImagesInput struct {
	listImagesInput
	IDs []imageID `json:"imageIds"`
}

type listImagesOutput struct {
	IDs       []imageID `json:"imageIds"`
	NextToken string    `json:"nextToken,omitempty"`
}

type describeImagesOutput struct {
	Details   []imageDetail `json:"imageDetails"`
	NextToken string        `json:"nextToken,omitempty"`
}

type batchImagesInput struct {
	repositoryInput
	IDs                []imageID `json:"imageIds"`
	AcceptedMediaTypes []string  `json:"acceptedMediaTypes"`
}

type imageData struct {
	repositoryInput
	ID        imageID `json:"imageId"`
	Manifest  string  `json:"imageManifest"`
	MediaType string  `json:"imageManifestMediaType"`
}

type imageFailure struct {
	ID     imageID `json:"imageId"`
	Code   string  `json:"failureCode"`
	Reason string  `json:"failureReason"`
}

type batchImagesOutput struct {
	Images   []imageData    `json:"images"`
	Failures []imageFailure `json:"failures"`
}

type deleteImagesOutput struct {
	IDs      []imageID      `json:"imageIds"`
	Failures []imageFailure `json:"failures"`
}

type putImageInput struct {
	repositoryInput
	imageID
	Manifest  string `json:"imageManifest"`
	MediaType string `json:"imageManifestMediaType"`
}

type putImageOutput struct {
	Image imageData `json:"image"`
}

func (s *Service) registerImages() {
	register(s, "ListImages", s.listImages)
	register(s, "DescribeImages", s.describeImages)
	register(s, "BatchGetImage", s.batchGetImage)
	register(s, "BatchDeleteImage", s.batchDeleteImage)
	register(s, "PutImage", s.putImage)
}

func immutableError(ref repoRef, tag string) *protocol.Error {
	return bad("ImageTagAlreadyExistsException", "The image tag '%s' already exists in the '%s' repository and cannot be overwritten because the repository is immutable.", tag, ref.name)
}

func wildcardMatch(pattern, value string) bool {
	expression := strings.ReplaceAll(regexp.QuoteMeta(pattern), `\*`, ".*")
	matched, _ := regexp.MatchString("^"+expression+"$", value)
	return matched
}

func (s *Service) checkTag(db *sql.DB, repo registry.Repository, tag, _ string) error {
	region, name, _ := strings.Cut(repo.Key, "/")
	ref := repoRef{repo.Scope, region, name}
	config, err := repository(db, ref)
	if err != nil {
		return err
	}
	immutable := strings.HasPrefix(config.Mutability, "IMMUTABLE")
	for _, exclusion := range config.Exclusions {
		if wildcardMatch(exclusion.Filter, tag) {
			immutable = !immutable
			break
		}
	}
	if !immutable {
		return nil
	}
	if _, err := registry.GetManifest(db, repo, tag); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}
	return &registry.Error{Status: http.StatusBadRequest, Code: "TAG_INVALID", Message: immutableError(ref, tag).Message}
}

func manifestData(ref repoRef, id imageID, manifest registry.StoredManifest) imageData {
	id.Digest = manifest.Digest
	return imageData{repositoryInput{ref.account, ref.name}, id, string(manifest.Content), manifest.MediaType}
}

func findImage(db *sql.DB, ref repoRef, id imageID) (registry.StoredManifest, error) {
	key := id.Tag
	if key == "" {
		key = id.Digest
	}
	if key == "" || (id.Digest != "" && !registry.DigestPattern.MatchString(id.Digest)) ||
		(id.Tag != "" && !registry.TagPattern.MatchString(id.Tag)) {
		return registry.StoredManifest{}, invalid("Invalid image ID.")
	}
	manifest, err := registry.GetManifest(db, ref.registryRepo(), key)
	if err == nil && id.Digest != "" && id.Digest != manifest.Digest {
		err = sql.ErrNoRows
	}
	return manifest, err
}

func imageNotFound(ref repoRef, id imageID) error {
	return bad("ImageNotFoundException", "The image with imageId {imageDigest:'%s', imageTag:'%s'} does not exist within the repository with name '%s' in the registry with id '%s'", id.Digest, id.Tag, ref.name, ref.account)
}

func imageAlreadyExists(ref repoRef, digest, tag string) error {
	return bad("ImageAlreadyExistsException", "The image with digest '%s' and tag '%s' already exists in the repository with name '%s' in the registry with id '%s'.", digest, tag, ref.name, ref.account)
}

func (s *Service) putImage(ctx context.Context, in *putImageInput) (*putImageOutput, error) {
	db, ref, _, err := s.findRepository(ctx, in.repositoryInput)
	if err != nil {
		return nil, err
	}
	digest := registry.ManifestDigest([]byte(in.Manifest))
	if in.Digest != "" && in.Digest != digest {
		return nil, bad("ImageDigestDoesNotMatchException", "The image digest '%s' does not match the digest of the image manifest '%s'.", in.Digest, digest)
	}
	key := in.Tag
	if key == "" {
		key = digest
	}
	repo := ref.registryRepo()
	if in.Tag == "" {
		if _, err := registry.GetManifest(db, repo, digest); err == nil {
			return nil, imageAlreadyExists(ref, digest, "")
		} else if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
	}
	checkTag := func(db *sql.DB, repo registry.Repository, tag, digest string) error {
		if err := s.checkTag(db, repo, tag, digest); err != nil {
			return err
		}
		current, err := registry.GetManifest(db, repo, tag)
		if err == nil && current.Digest == digest {
			return imageAlreadyExists(ref, digest, tag)
		}
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}
	manifest, err := registry.PutManifest(db, repo, key, []byte(in.Manifest), in.MediaType, s.now(), checkTag)
	var failure *registry.Error
	if errors.As(err, &failure) {
		switch failure.Code {
		case "TAG_INVALID":
			if registry.TagPattern.MatchString(in.Tag) {
				return nil, immutableError(ref, in.Tag)
			}
		case "MANIFEST_BLOB_UNKNOWN":
			return nil, bad("LayersNotFoundException", "%s", failure.Message)
		case "MANIFEST_UNKNOWN":
			return nil, bad("ReferencedImagesNotFoundException", "%s", failure.Message)
		}
		return nil, invalid("%s", failure.Message)
	}
	if err != nil {
		return nil, err
	}
	return &putImageOutput{manifestData(ref, in.imageID, manifest)}, nil
}

func (s *Service) batchGetImage(ctx context.Context, in *batchImagesInput) (*batchImagesOutput, error) {
	db, ref, _, err := s.findRepository(ctx, in.repositoryInput)
	if err != nil {
		return nil, err
	}
	if len(in.IDs) == 0 || len(in.IDs) > 100 {
		return nil, invalid("Specify between 1 and 100 image IDs.")
	}
	out := &batchImagesOutput{Images: []imageData{}, Failures: []imageFailure{}}
	for _, id := range in.IDs {
		manifest, err := findImage(db, ref, id)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			out.Failures = append(out.Failures, imageFailure{id, "ImageNotFound", "Requested image not found"})
		case err != nil:
			if protocol.AsError(err).Code != "InvalidParameterException" {
				return nil, err
			}
			out.Failures = append(out.Failures, imageFailure{id, "InvalidImageDigest", err.Error()})
		default:
			if len(in.AcceptedMediaTypes) > 0 && !slices.Contains(in.AcceptedMediaTypes, manifest.MediaType) {
				out.Failures = append(out.Failures, imageFailure{id, "ImageNotFound", "Requested image manifest type is not available"})
			} else {
				out.Images = append(out.Images, manifestData(ref, id, manifest))
			}
		}
	}
	return out, nil
}

func deleteRegistryManifest(db *sql.DB, repo registry.Repository, digest string) error {
	referenced, err := manifestReferenced(db, repo, digest)
	if err != nil {
		return err
	}
	if referenced {
		return &registry.Error{Status: http.StatusConflict, Code: "DENIED", Message: "The image is referenced by a manifest list."}
	}
	return deleteManifest(db, repo, digest)
}

func deleteManifest(db *sql.DB, repo registry.Repository, digest string) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := deleteManifestRows(tx, repo, digest); err != nil {
		return err
	}
	return tx.Commit()
}

func deleteManifestRows(tx *sql.Tx, repo registry.Repository, digest string) error {
	if _, err := tx.Exec(`DELETE FROM ar_tags WHERE repo=? AND image=? AND digest=?`, repo.Key, repo.Image, digest); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM ar_manifests WHERE repo=? AND image=? AND digest=?`, repo.Key, repo.Image, digest); err != nil {
		return err
	}
	region, _, _ := strings.Cut(repo.Key, "/")
	_, err := tx.Exec(`DELETE FROM ecr_objects WHERE region=? AND kind='scan' AND name=?`, region, repo.Image+"@"+digest)
	return err
}

func (s *Service) batchDeleteImage(ctx context.Context, in *batchImagesInput) (*deleteImagesOutput, error) {
	db, ref, _, err := s.findRepository(ctx, in.repositoryInput)
	if err != nil {
		return nil, err
	}
	if len(in.IDs) == 0 || len(in.IDs) > 100 {
		return nil, invalid("Specify between 1 and 100 image IDs.")
	}
	out := &deleteImagesOutput{IDs: []imageID{}, Failures: []imageFailure{}}
	for _, id := range in.IDs {
		manifest, err := findImage(db, ref, id)
		if errors.Is(err, sql.ErrNoRows) {
			out.Failures = append(out.Failures, imageFailure{id, "ImageNotFound", "Requested image not found"})
			continue
		}
		if err != nil {
			if protocol.AsError(err).Code != "InvalidParameterException" {
				return nil, err
			}
			out.Failures = append(out.Failures, imageFailure{id, "InvalidImageDigest", err.Error()})
			continue
		}
		repo := ref.registryRepo()
		tags, err := registry.Tags(db, repo, manifest.Digest)
		if err != nil {
			return nil, err
		}
		if id.Tag != "" && len(tags) > 1 {
			_, err = db.Exec(`DELETE FROM ar_tags WHERE repo=? AND image=? AND tag=?`, repo.Key, repo.Image, id.Tag)
		} else {
			referenced, err := manifestReferenced(db, repo, manifest.Digest)
			if err != nil {
				return nil, err
			}
			if referenced {
				out.Failures = append(out.Failures, imageFailure{id, "ImageReferencedByManifestList", "Requested image is referenced by a manifest list"})
				continue
			}
			if err := deleteManifest(db, repo, manifest.Digest); err != nil {
				return nil, err
			}
		}
		if err != nil {
			return nil, err
		}
		id.Digest = manifest.Digest
		out.IDs = append(out.IDs, id)
	}
	return out, nil
}

func manifestReferenced(db *sql.DB, repo registry.Repository, digest string) (bool, error) {
	rows, err := db.Query(`SELECT content,media_type FROM ar_manifests WHERE repo=? AND image=? AND media_type IN (?,?)`, repo.Key, repo.Image, registry.DockerList, registry.OCIIndex)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var body []byte
		var mediaType string
		if err := rows.Scan(&body, &mediaType); err != nil {
			return false, err
		}
		manifest, _, err := registry.ParseManifest(body, mediaType)
		if err != nil {
			return false, err
		}
		for _, entry := range manifest.Manifests {
			if entry.Digest == digest {
				return true, nil
			}
		}
	}
	return false, rows.Err()
}

func imageDigests(db *sql.DB, ref repoRef) ([]string, error) {
	rows, err := db.Query(`SELECT digest FROM ar_manifests WHERE repo=? AND image=? ORDER BY digest`, ref.key(), ref.name)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var digests []string
	for rows.Next() {
		var digest string
		if err := rows.Scan(&digest); err != nil {
			return nil, err
		}
		digests = append(digests, digest)
	}
	return digests, rows.Err()
}

func validTagStatus(status string) bool {
	return status == "" || status == "ANY" || status == "TAGGED" || status == "UNTAGGED"
}

func matchesTagStatus(status string, tags []string) bool {
	return (status != "TAGGED" || len(tags) > 0) && (status != "UNTAGGED" || len(tags) == 0)
}

func (s *Service) listImages(ctx context.Context, in *listImagesInput) (*listImagesOutput, error) {
	db, ref, _, err := s.findRepository(ctx, in.repositoryInput)
	if err != nil {
		return nil, err
	}
	if !validTagStatus(in.Filter.TagStatus) {
		return nil, invalid("Invalid tagStatus.")
	}
	digests, err := imageDigests(db, ref)
	if err != nil {
		return nil, err
	}
	ids := []imageID{}
	for _, digest := range digests {
		tags, err := registry.Tags(db, ref.registryRepo(), digest)
		if err != nil {
			return nil, err
		}
		if !matchesTagStatus(in.Filter.TagStatus, tags) {
			continue
		}
		if len(tags) == 0 {
			ids = append(ids, imageID{Digest: digest})
		}
		for _, tag := range tags {
			ids = append(ids, imageID{digest, tag})
		}
	}
	ids, next, err := paginate(ids, in.pageInput, 100, 1000)
	return &listImagesOutput{ids, next}, err
}

func (s *Service) describeImages(ctx context.Context, in *describeImagesInput) (*describeImagesOutput, error) {
	db, ref, _, err := s.findRepository(ctx, in.repositoryInput)
	if err != nil {
		return nil, err
	}
	if !validTagStatus(in.Filter.TagStatus) {
		return nil, invalid("Invalid tagStatus.")
	}
	ids := in.IDs
	if len(ids) == 0 {
		digests, err := imageDigests(db, ref)
		if err != nil {
			return nil, err
		}
		for _, digest := range digests {
			ids = append(ids, imageID{Digest: digest})
		}
	}
	details := []imageDetail{}
	seen := map[string]bool{}
	for _, id := range ids {
		stored, err := findImage(db, ref, id)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, imageNotFound(ref, id)
		}
		if err != nil {
			return nil, err
		}
		if seen[stored.Digest] {
			continue
		}
		seen[stored.Digest] = true
		tags, err := registry.Tags(db, ref.registryRepo(), stored.Digest)
		if err != nil {
			return nil, err
		}
		if !matchesTagStatus(in.Filter.TagStatus, tags) {
			continue
		}
		size, artifactType, err := imageSize(db, ref.registryRepo(), stored)
		if err != nil {
			return nil, err
		}
		details = append(details, imageDetail{inFor(ref), stored.Digest, tags, size, protocol.At(stored.Created), stored.MediaType, artifactType})
	}
	details, next, err := paginate(details, in.pageInput, 100, 1000)
	return &describeImagesOutput{details, next}, err
}

func imageSize(db *sql.DB, repo registry.Repository, stored registry.StoredManifest) (int64, string, error) {
	manifest, _, err := registry.ParseManifest(stored.Content, stored.MediaType)
	if err != nil {
		return 0, "", err
	}
	var size int64
	if registry.IsIndex(stored.MediaType) {
		for _, entry := range manifest.Manifests {
			child, err := registry.GetManifest(db, repo, entry.Digest)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return 0, "", err
			}
			childSize, _, err := imageSize(db, repo, child)
			if err != nil {
				return 0, "", err
			}
			size = max(size, childSize)
		}
	} else {
		for _, blob := range manifest.Blobs() {
			blobSize, err := (registry.Files{BlobKey: repo.BlobKey}).BlobSize(db, blob.Digest)
			if err != nil {
				return 0, "", err
			}
			size += blobSize
		}
	}
	artifactType := manifest.ArtifactType
	if artifactType == "" && manifest.Config != nil {
		artifactType = manifest.Config.MediaType
	}
	return size, artifactType, nil
}

func inFor(ref repoRef) repositoryInput { return repositoryInput{ref.account, ref.name} }
