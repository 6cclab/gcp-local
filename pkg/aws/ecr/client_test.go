package ecr_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	sdk "github.com/aws/aws-sdk-go-v2/service/ecr"
	"github.com/aws/aws-sdk-go-v2/service/ecr/types"
	"github.com/aws/smithy-go"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"github.com/google/go-containerregistry/pkg/v1/static"
	media "github.com/google/go-containerregistry/pkg/v1/types"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/awstest"
	"github.com/6cclab/stackyard/pkg/aws/stack"
	"github.com/6cclab/stackyard/pkg/containers/containerstest"
	"github.com/6cclab/stackyard/pkg/registry"
)

func start(t *testing.T) (*stack.Stack, *awstest.Stack, *awstest.Clock) {
	t.Helper()
	clock := awstest.NewClock()
	dir := t.TempDir()
	st, err := stack.Open(&awslocal.Config{StateDir: dir, DefaultRegion: "us-east-1"}, stack.Options{Now: clock.Now, Runtime: containerstest.New()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Error(err)
		}
	})
	server := httptest.NewServer(st.Edge)
	t.Cleanup(server.Close)
	st.SetEndpoint(server.URL)
	return st, &awstest.Stack{URL: server.URL, StateDir: dir, Edge: st.Edge, Creds: st.Creds}, clock
}

func create(t *testing.T, c *sdk.Client, repo string) *types.Repository {
	t.Helper()
	out, err := c.CreateRepository(t.Context(), &sdk.CreateRepositoryInput{RepositoryName: aws.String(repo)})
	if err != nil {
		t.Fatal(err)
	}
	return out.Repository
}

func errorCode(err error) string {
	var api smithy.APIError
	if errors.As(err, &api) {
		return api.ErrorCode()
	}
	return ""
}

func distributionCode(err error) string {
	var reg *transport.Error
	if errors.As(err, &reg) && len(reg.Errors) > 0 {
		return string(reg.Errors[0].Code)
	}
	return ""
}

func TestRegistryPushPull(t *testing.T) {
	_, edge, clock := start(t)
	ctx := t.Context()
	c := sdk.NewFromConfig(edge.ConfigAs("123456789012", "test", ""))
	repo := create(t, c, "team/app")
	uri := aws.ToString(repo.RepositoryUri)
	if !strings.HasPrefix(uri, "localhost:") || !strings.HasSuffix(uri, "/123456789012/us-east-1/team/app") {
		t.Fatal(uri)
	}
	if got := aws.ToString(repo.RegistryId); got != "123456789012" {
		t.Fatal(got)
	}
	ref, err := name.ParseReference(uri+":v1", name.Insecure)
	if err != nil {
		t.Fatal(err)
	}
	img, err := mutate.AppendLayers(empty.Image, static.NewLayer([]byte("small compressed layer fixture"), media.DockerLayer))
	if err != nil {
		t.Fatal(err)
	}
	clock.Advance(time.Minute)
	if err := remote.Write(ref, img, remote.WithContext(ctx)); err != nil {
		t.Fatal(err)
	}
	pulled, err := remote.Image(ref, remote.WithContext(ctx))
	if err != nil {
		t.Fatal(err)
	}
	want, _ := img.Digest()
	got, err := pulled.Digest()
	if err != nil || got != want {
		t.Fatalf("pulled %s, want %s, error %v", got, want, err)
	}
	layers, err := pulled.Layers()
	if err != nil || len(layers) != 1 {
		t.Fatalf("layers: %v, %v", layers, err)
	}
	reader, err := layers[0].Compressed()
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(reader)
	reader.Close()
	if err != nil || string(body) != "small compressed layer fixture" {
		t.Fatalf("blob data %q: %v", body, err)
	}
	details, err := c.DescribeImages(ctx, &sdk.DescribeImagesInput{RepositoryName: repo.RepositoryName})
	if err != nil || len(details.ImageDetails) != 1 {
		t.Fatalf("DescribeImages: %+v, %v", details, err)
	}
	image := details.ImageDetails[0]
	rawConfig, _ := img.RawConfigFile()
	if aws.ToString(image.ImageDigest) != want.String() || strings.Join(image.ImageTags, ",") != "v1" ||
		!image.ImagePushedAt.Equal(clock.Now()) || aws.ToInt64(image.ImageSizeInBytes) != int64(len(rawConfig)+len(body)) ||
		aws.ToString(image.ImageManifestMediaType) != registry.DockerManifest {
		t.Fatalf("image details: %+v", image)
	}
	if _, err := c.PutImageTagMutability(ctx, &sdk.PutImageTagMutabilityInput{
		RepositoryName: repo.RepositoryName, ImageTagMutability: types.ImageTagMutabilityImmutable,
	}); err != nil {
		t.Fatal(err)
	}
	changed, err := mutate.AppendLayers(empty.Image, static.NewLayer([]byte("different layer"), media.DockerLayer))
	if err != nil {
		t.Fatal(err)
	}
	if err := remote.Write(ref, changed, remote.WithContext(ctx)); distributionCode(err) != "TAG_INVALID" {
		t.Fatalf("immutable push: %v", err)
	}
	if tags, err := remote.List(ref.Context(), remote.WithContext(ctx)); err != nil || strings.Join(tags, ",") != "v1" {
		t.Fatalf("tags %v: %v", tags, err)
	}
	raw, _ := img.RawManifest()
	if _, err := c.PutImage(ctx, &sdk.PutImageInput{RepositoryName: repo.RepositoryName, ImageManifest: aws.String(string(raw)), ImageTag: aws.String("v1")}); errorCode(err) != "ImageTagAlreadyExistsException" {
		t.Fatalf("immutable PutImage: %v", err)
	}
	if _, err := c.DeleteRepository(ctx, &sdk.DeleteRepositoryInput{RepositoryName: repo.RepositoryName}); errorCode(err) != "RepositoryNotEmptyException" {
		t.Fatalf("DeleteRepository: %v", err)
	}
	short, err := name.ParseReference(ref.Context().RegistryStr()+"/team/app:v1", name.Insecure)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := remote.Get(short, remote.WithContext(ctx)); distributionCode(err) != "NAME_UNKNOWN" || !strings.Contains(err.Error(), "registry with id '000000000000'") {
		t.Fatalf("account isolation: %v", err)
	}
	if _, err := c.DeleteRepository(ctx, &sdk.DeleteRepositoryInput{RepositoryName: repo.RepositoryName, Force: true}); err != nil {
		t.Fatal(err)
	}
}

func TestLayerUploadAndImageAPI(t *testing.T) {
	st, edge, clock := start(t)
	ctx := t.Context()
	c := sdk.NewFromConfig(edge.Config())
	repo := create(t, c, "widget")
	data := []byte("{}")
	digest := registry.ManifestDigest(data)
	destination := []string{digest}
	upload, err := c.InitiateLayerUpload(ctx, &sdk.InitiateLayerUploadInput{RepositoryName: repo.RepositoryName})
	if err != nil {
		t.Fatal(err)
	}
	part, err := c.UploadLayerPart(ctx, &sdk.UploadLayerPartInput{
		RepositoryName: repo.RepositoryName, UploadId: upload.UploadId, PartFirstByte: aws.Int64(0),
		PartLastByte: aws.Int64(int64(len(data) - 1)), LayerPartBlob: data,
	})
	if err != nil || aws.ToInt64(part.LastByteReceived) != 1 {
		t.Fatalf("UploadLayerPart: %+v, %v", part, err)
	}
	if _, err := c.CompleteLayerUpload(ctx, &sdk.CompleteLayerUploadInput{
		RepositoryName: repo.RepositoryName, UploadId: upload.UploadId, LayerDigests: destination,
	}); err != nil {
		t.Fatal(err)
	}
	available, err := c.BatchCheckLayerAvailability(ctx, &sdk.BatchCheckLayerAvailabilityInput{
		RepositoryName: repo.RepositoryName, LayerDigests: destination,
	})
	if err != nil || len(available.Layers) != 1 || available.Layers[0].LayerAvailability != types.LayerAvailabilityAvailable {
		t.Fatalf("BatchCheckLayerAvailability: %+v, %v", available, err)
	}
	download, err := c.GetDownloadUrlForLayer(ctx, &sdk.GetDownloadUrlForLayerInput{RepositoryName: repo.RepositoryName, LayerDigest: &digest})
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, *download.DownloadUrl, nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := edge.Config().HTTPClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(response.Body)
	response.Body.Close()
	if err != nil || response.StatusCode != 200 || !bytes.Equal(got, data) {
		t.Fatalf("download: %d %q %v", response.StatusCode, got, err)
	}
	push := func(tag, extra string) types.ImageIdentifier {
		t.Helper()
		manifest := fmt.Sprintf(`{"schemaVersion":2,"mediaType":%q,"config":{"mediaType":"application/vnd.oci.image.config.v1+json","digest":%q,"size":2},"layers":[]%s}`, registry.OCIManifest, digest, extra)
		out, err := c.PutImage(ctx, &sdk.PutImageInput{RepositoryName: repo.RepositoryName, ImageManifest: &manifest, ImageTag: &tag})
		if err != nil {
			t.Fatal(err)
		}
		return *out.Image.ImageId
	}
	first := push("first", "")
	clock.Advance(time.Minute)
	second := push("second", `,"annotations":{"example.com/version":"two"}`)
	images, err := c.ListImages(ctx, &sdk.ListImagesInput{RepositoryName: repo.RepositoryName, MaxResults: aws.Int32(1)})
	if err != nil || len(images.ImageIds) != 1 || images.NextToken == nil {
		t.Fatalf("ListImages: %+v, %v", images, err)
	}
	batch, err := c.BatchGetImage(ctx, &sdk.BatchGetImageInput{
		RepositoryName: repo.RepositoryName, ImageIds: []types.ImageIdentifier{second, {ImageTag: aws.String("missing")}},
	})
	if err != nil || len(batch.Images) != 1 || len(batch.Failures) != 1 || batch.Failures[0].FailureCode != types.ImageFailureCodeImageNotFound {
		t.Fatalf("BatchGetImage: %+v, %v", batch, err)
	}
	if _, err := c.StartImageScan(ctx, &sdk.StartImageScanInput{RepositoryName: repo.RepositoryName, ImageId: &second}); err != nil {
		t.Fatal(err)
	}
	scan, err := c.DescribeImageScanFindings(ctx, &sdk.DescribeImageScanFindingsInput{RepositoryName: repo.RepositoryName, ImageId: &second})
	if err != nil || scan.ImageScanStatus.Status != types.ScanStatusComplete || !scan.ImageScanFindings.ImageScanCompletedAt.Equal(clock.Now()) || len(scan.ImageScanFindings.Findings) != 0 {
		t.Fatalf("DescribeImageScanFindings: %+v, %v", scan, err)
	}
	policy := `{"rules":[{"rulePriority":1,"selection":{"tagStatus":"any","countType":"imageCountMoreThan","countNumber":1},"action":{"type":"expire"}}]}`
	if _, err := c.PutLifecyclePolicy(ctx, &sdk.PutLifecyclePolicyInput{RepositoryName: repo.RepositoryName, LifecyclePolicyText: &policy}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.StartLifecyclePolicyPreview(ctx, &sdk.StartLifecyclePolicyPreviewInput{RepositoryName: repo.RepositoryName}); err != nil {
		t.Fatal(err)
	}
	preview, err := c.GetLifecyclePolicyPreview(ctx, &sdk.GetLifecyclePolicyPreviewInput{RepositoryName: repo.RepositoryName})
	if err != nil || preview.Status != types.LifecyclePolicyPreviewStatusComplete || len(preview.PreviewResults) != 1 ||
		aws.ToString(preview.PreviewResults[0].ImageDigest) != aws.ToString(first.ImageDigest) {
		t.Fatalf("GetLifecyclePolicyPreview: %+v, %v", preview, err)
	}
	clock.Advance(24 * time.Hour)
	st.Tick(ctx)
	list, err := c.ListImages(ctx, &sdk.ListImagesInput{RepositoryName: repo.RepositoryName})
	if err != nil || len(list.ImageIds) != 1 || aws.ToString(list.ImageIds[0].ImageTag) != "second" {
		t.Fatalf("ListImages after expiration: %+v, %v", list, err)
	}
	deleted, err := c.BatchDeleteImage(ctx, &sdk.BatchDeleteImageInput{RepositoryName: repo.RepositoryName, ImageIds: []types.ImageIdentifier{{ImageTag: second.ImageTag}}})
	if err != nil || len(deleted.ImageIds) != 1 {
		t.Fatalf("BatchDeleteImage: %+v, %v", deleted, err)
	}
	if _, err := c.DeleteRepository(ctx, &sdk.DeleteRepositoryInput{RepositoryName: repo.RepositoryName}); err != nil {
		t.Fatal(err)
	}
}

func TestRepositorySettings(t *testing.T) {
	_, edge, clock := start(t)
	c := sdk.NewFromConfig(edge.Config())
	ctx := t.Context()
	repo := create(t, c, "settings")
	auth, err := c.GetAuthorizationToken(ctx, &sdk.GetAuthorizationTokenInput{})
	if err != nil || len(auth.AuthorizationData) != 1 {
		t.Fatalf("GetAuthorizationToken: %+v, %v", auth, err)
	}
	data := auth.AuthorizationData[0]
	credential, err := base64.StdEncoding.DecodeString(aws.ToString(data.AuthorizationToken))
	if err != nil || !strings.HasPrefix(string(credential), "AWS:") || !data.ExpiresAt.Equal(clock.Now().Add(12*time.Hour)) ||
		!strings.HasPrefix(aws.ToString(data.ProxyEndpoint), "http://localhost:") {
		t.Fatalf("authorization data: %+v, %v", data, err)
	}
	tags := []types.Tag{{Key: aws.String("team"), Value: aws.String("dev")}}
	if _, err := c.TagResource(ctx, &sdk.TagResourceInput{ResourceArn: repo.RepositoryArn, Tags: tags}); err != nil {
		t.Fatal(err)
	}
	got, err := c.ListTagsForResource(ctx, &sdk.ListTagsForResourceInput{ResourceArn: repo.RepositoryArn})
	if err != nil || len(got.Tags) != 1 || aws.ToString(got.Tags[0].Value) != "dev" {
		t.Fatalf("ListTagsForResource: %+v, %v", got, err)
	}
	if _, err := c.UntagResource(ctx, &sdk.UntagResourceInput{ResourceArn: repo.RepositoryArn, TagKeys: []string{"team"}}); err != nil {
		t.Fatal(err)
	}
	policy := `{"Version":"2012-10-17","Statement":[]}`
	if _, err := c.SetRepositoryPolicy(ctx, &sdk.SetRepositoryPolicyInput{RepositoryName: repo.RepositoryName, PolicyText: &policy}); err != nil {
		t.Fatal(err)
	}
	current, err := c.GetRepositoryPolicy(ctx, &sdk.GetRepositoryPolicyInput{RepositoryName: repo.RepositoryName})
	if err != nil || aws.ToString(current.PolicyText) != policy {
		t.Fatalf("GetRepositoryPolicy: %+v, %v", current, err)
	}
	if _, err := c.DeleteRepositoryPolicy(ctx, &sdk.DeleteRepositoryPolicyInput{RepositoryName: repo.RepositoryName}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.PutRegistryPolicy(ctx, &sdk.PutRegistryPolicyInput{PolicyText: &policy}); err != nil {
		t.Fatal(err)
	}
	reg, err := c.GetRegistryPolicy(ctx, &sdk.GetRegistryPolicyInput{})
	if err != nil || aws.ToString(reg.PolicyText) != policy {
		t.Fatalf("GetRegistryPolicy: %+v, %v", reg, err)
	}
	rep := &types.ReplicationConfiguration{Rules: []types.ReplicationRule{{Destinations: []types.ReplicationDestination{{
		Region: aws.String("eu-west-1"), RegistryId: repo.RegistryId,
	}}}}}
	if _, err := c.PutReplicationConfiguration(ctx, &sdk.PutReplicationConfigurationInput{ReplicationConfiguration: rep}); err != nil {
		t.Fatal(err)
	}
	description, err := c.DescribeRegistry(ctx, &sdk.DescribeRegistryInput{})
	if err != nil || len(description.ReplicationConfiguration.Rules) != 1 {
		t.Fatalf("DescribeRegistry: %+v, %v", description, err)
	}
	if _, err := c.CreateRepositoryCreationTemplate(ctx, &sdk.CreateRepositoryCreationTemplateInput{
		Prefix: aws.String("team"), AppliedFor: []types.RCTAppliedFor{types.RCTAppliedForReplication}, RepositoryPolicy: &policy,
	}); err != nil {
		t.Fatal(err)
	}
	templates, err := c.DescribeRepositoryCreationTemplates(ctx, &sdk.DescribeRepositoryCreationTemplatesInput{})
	if err != nil || len(templates.RepositoryCreationTemplates) != 1 || aws.ToString(templates.RepositoryCreationTemplates[0].RepositoryPolicy) != policy {
		t.Fatalf("DescribeRepositoryCreationTemplates: %+v, %v", templates, err)
	}
	if _, err := c.CreatePullThroughCacheRule(ctx, &sdk.CreatePullThroughCacheRuleInput{EcrRepositoryPrefix: aws.String("mirror"), UpstreamRegistryUrl: aws.String("example.test")}); err != nil {
		t.Fatal(err)
	}
	rules, err := c.DescribePullThroughCacheRules(ctx, &sdk.DescribePullThroughCacheRulesInput{})
	if err != nil || len(rules.PullThroughCacheRules) != 1 || aws.ToString(rules.PullThroughCacheRules[0].UpstreamRegistryUrl) != "example.test" {
		t.Fatalf("DescribePullThroughCacheRules: %+v, %v", rules, err)
	}
}

func TestRegistryEdgeRoutes(t *testing.T) {
	_, edge, _ := start(t)
	cases := []struct{ path, auth, version string }{
		{"/v2/", "", "registry/2.0"},
		{"/v2/", "Basic arbitrary", "registry/2.0"},
		{"/v2/a-team/app/manifests/latest", "", "registry/2.0"},
		{"/v2/other", "", ""},
		{"/v2/", "AWS4-HMAC-SHA256 Credential=test/20261205/us-east-1/s3/aws4_request", ""},
		{"/v2/", "AWS4-HMAC-SHA256 malformed", ""},
		{"/v2/?X-Amz-Credential=test%2F20261205%2Fus-east-1%2Fs3%2Faws4_request", "", ""},
	}
	for _, tc := range cases {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, edge.URL+tc.path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", tc.auth)
		response, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		if got := response.Header.Get("Docker-Distribution-API-Version"); got != tc.version {
			t.Errorf("%s %s routed to %q, want %q", tc.path, tc.auth, got, tc.version)
		}
	}
}
