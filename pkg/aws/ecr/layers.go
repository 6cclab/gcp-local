package ecr

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"os"

	"github.com/6cclab/stackyard/pkg/registry"
)

const layerPartSize = 5 << 20

type layerUploadInput struct {
	repositoryInput
	ID      string   `json:"uploadId"`
	First   int64    `json:"partFirstByte"`
	Last    int64    `json:"partLastByte"`
	Bytes   []byte   `json:"layerPartBlob"`
	Digests []string `json:"layerDigests"`
}

type layerUploadOutput struct {
	repositoryInput
	ID       string `json:"uploadId,omitempty"`
	PartSize int64  `json:"partSize,omitempty"`
	Last     *int64 `json:"lastByteReceived,omitempty"`
	Digest   string `json:"layerDigest,omitempty"`
}

type layerInput struct {
	repositoryInput
	Digest  string   `json:"layerDigest"`
	Digests []string `json:"layerDigests"`
}

type layerData struct {
	Digest       string `json:"layerDigest"`
	Availability string `json:"layerAvailability"`
	Size         *int64 `json:"layerSize,omitempty"`
}

type layerFailure struct {
	Digest string `json:"layerDigest"`
	Code   string `json:"failureCode"`
	Reason string `json:"failureReason"`
}

type checkLayersOutput struct {
	Layers   []layerData    `json:"layers"`
	Failures []layerFailure `json:"failures"`
}

type downloadOutput struct {
	Digest string `json:"layerDigest"`
	URL    string `json:"downloadUrl"`
}

func (s *Service) registerLayers() {
	register(s, "InitiateLayerUpload", s.initiateLayer)
	register(s, "UploadLayerPart", s.uploadLayer)
	register(s, "CompleteLayerUpload", s.completeLayer)
	register(s, "BatchCheckLayerAvailability", s.checkLayers)
	register(s, "GetDownloadUrlForLayer", s.downloadLayer)
}

func (s *Service) files(ref repoRef) registry.Files {
	repo := ref.registryRepo()
	return registry.Files{Dir: s.blobDir(repo.Scope), UploadKey: repo.UploadKey, BlobKey: repo.BlobKey}
}

func (s *Service) initiateLayer(ctx context.Context, in *repositoryInput) (*layerUploadOutput, error) {
	_, ref, _, err := s.findRepository(ctx, *in)
	if err != nil {
		return nil, err
	}
	id, err := s.files(ref).Start()
	if err != nil {
		return nil, err
	}
	return &layerUploadOutput{repositoryInput: inFor(ref), ID: id, PartSize: layerPartSize}, nil
}

func uploadNotFound() error { return bad("UploadNotFoundException", "The upload could not be found.") }

func (s *Service) uploadLayer(ctx context.Context, in *layerUploadInput) (*layerUploadOutput, error) {
	_, ref, _, err := s.findRepository(ctx, in.repositoryInput)
	if err != nil {
		return nil, err
	}
	if in.First < 0 || len(in.Bytes) == 0 || len(in.Bytes) > 20<<20 || in.Last < in.First || in.Last-in.First != int64(len(in.Bytes))-1 {
		return nil, invalid("Invalid layer part byte range.")
	}
	size, err := s.files(ref).Append(in.ID, in.First, bytes.NewReader(in.Bytes))
	if errors.Is(err, os.ErrNotExist) {
		return nil, uploadNotFound()
	}
	var failure *registry.Error
	if errors.As(err, &failure) {
		return nil, bad("InvalidLayerPartException", "The last valid byte received was %d.", size-1)
	}
	if err != nil {
		return nil, err
	}
	last := size - 1
	return &layerUploadOutput{repositoryInput: inFor(ref), ID: in.ID, Last: &last}, nil
}

func (s *Service) completeLayer(ctx context.Context, in *layerUploadInput) (*layerUploadOutput, error) {
	db, ref, _, err := s.findRepository(ctx, in.repositoryInput)
	if err != nil {
		return nil, err
	}
	if len(in.Digests) != 1 || !registry.DigestPattern.MatchString(in.Digests[0]) {
		return nil, bad("InvalidLayerException", "Specify a valid layer digest.")
	}
	digest := in.Digests[0]
	files := s.files(ref)
	_, err = files.Complete(db, in.ID, digest, s.now())
	if errors.Is(err, os.ErrNotExist) {
		if files.HasBlob(db, digest) {
			return nil, bad("LayerAlreadyExistsException", "The layer with digest '%s' already exists.", digest)
		}
		return nil, uploadNotFound()
	}
	var failure *registry.Error
	if errors.As(err, &failure) {
		return nil, bad("InvalidLayerException", "%s", failure.Message)
	}
	if err != nil {
		return nil, err
	}
	return &layerUploadOutput{repositoryInput: inFor(ref), ID: in.ID, Digest: digest}, nil
}

func (s *Service) checkLayers(ctx context.Context, in *layerInput) (*checkLayersOutput, error) {
	db, ref, _, err := s.findRepository(ctx, in.repositoryInput)
	if err != nil {
		return nil, err
	}
	if len(in.Digests) == 0 || len(in.Digests) > 100 {
		return nil, invalid("Specify between 1 and 100 layer digests.")
	}
	out := &checkLayersOutput{Layers: []layerData{}, Failures: []layerFailure{}}
	files := s.files(ref)
	for _, digest := range in.Digests {
		if !registry.DigestPattern.MatchString(digest) {
			out.Failures = append(out.Failures, layerFailure{digest, "InvalidLayerDigest", "Invalid layer digest"})
			continue
		}
		size, err := files.BlobSize(db, digest)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			out.Layers = append(out.Layers, layerData{Digest: digest, Availability: "UNAVAILABLE"})
		case err != nil:
			return nil, err
		default:
			out.Layers = append(out.Layers, layerData{digest, "AVAILABLE", &size})
		}
	}
	return out, nil
}

func (s *Service) downloadLayer(ctx context.Context, in *layerInput) (*downloadOutput, error) {
	db, ref, _, err := s.findRepository(ctx, in.repositoryInput)
	if err != nil {
		return nil, err
	}
	if !s.files(ref).HasBlob(db, in.Digest) {
		return nil, bad("LayersNotFoundException", "The layer with digest '%s' does not exist within the repository with name '%s'.", in.Digest, ref.name)
	}
	return &downloadOutput{in.Digest, "http://" + s.host(ctx) + "/v2/" + ref.path() + "/blobs/" + in.Digest}, nil
}
