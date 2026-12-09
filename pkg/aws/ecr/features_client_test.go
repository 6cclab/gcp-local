package ecr_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	sdk "github.com/aws/aws-sdk-go-v2/service/ecr"
	"github.com/aws/aws-sdk-go-v2/service/ecr/types"
	"github.com/aws/aws-sdk-go-v2/service/secretsmanager"
	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/static"
	media "github.com/google/go-containerregistry/pkg/v1/types"

	ggcr "github.com/google/go-containerregistry/pkg/registry"

	"github.com/6cclab/stackyard/pkg/aws/awstest"
)

func image(t *testing.T, content string) v1.Image {
	t.Helper()
	img, err := mutate.AppendLayers(empty.Image, static.NewLayer([]byte(content), media.DockerLayer))
	if err != nil {
		t.Fatal(err)
	}
	return img
}

func digestOf(t *testing.T, img v1.Image) string {
	t.Helper()
	digest, err := img.Digest()
	if err != nil {
		t.Fatal(err)
	}
	return digest.String()
}

// localURI is where aws-local serves a repository of an account and region.
func localURI(host, account, region, repository string) string {
	return fmt.Sprintf("%s/%s/%s/%s", host, account, region, repository)
}

func hostOf(t *testing.T, edge *awstest.Stack) string {
	return strings.TrimPrefix(edge.URL, "http://")
}

func push(t *testing.T, uri, tag string, img v1.Image) {
	t.Helper()
	ref, err := name.ParseReference(uri+":"+tag, name.Insecure)
	if err != nil {
		t.Fatal(err)
	}
	if err := remote.Write(ref, img, remote.WithContext(t.Context())); err != nil {
		t.Fatal(err)
	}
}

func pull(t *testing.T, uri, reference string) (v1.Image, error) {
	t.Helper()
	separator := ":"
	if strings.HasPrefix(reference, "sha256:") {
		separator = "@"
	}
	ref, err := name.ParseReference(uri+separator+reference, name.Insecure)
	if err != nil {
		t.Fatal(err)
	}
	return remote.Image(ref, remote.WithContext(t.Context()))
}

func TestReplicationToOtherRegionAndAccount(t *testing.T) {
	st, edge, clock := start(t)
	ctx := t.Context()
	host := hostOf(t, edge)
	const source, other = "123456789012", "111111111111"
	a := sdk.NewFromConfig(edge.ConfigAs(source, "test", ""))
	otherConfig := edge.ConfigAs(other, "test", "")
	otherConfig.Region = "eu-west-1"
	b := sdk.NewFromConfig(otherConfig)

	// The destination's creation template for replicated repositories.
	if _, err := b.CreateRepositoryCreationTemplate(ctx, &sdk.CreateRepositoryCreationTemplateInput{
		Prefix: aws.String("team"), AppliedFor: []types.RCTAppliedFor{types.RCTAppliedForReplication},
		ImageTagMutability: types.ImageTagMutabilityImmutable,
		ResourceTags:       []types.Tag{{Key: aws.String("origin"), Value: aws.String("replica")}},
		LifecyclePolicy:    aws.String(`{"rules":[{"rulePriority":1,"selection":{"tagStatus":"untagged","countType":"imageCountMoreThan","countNumber":5},"action":{"type":"expire"}}]}`),
	}); err != nil {
		t.Fatal(err)
	}

	create(t, a, "team/app")
	create(t, a, "other/tool")
	old := image(t, "pushed before the configuration")
	push(t, localURI(host, source, "us-east-1", "team/app"), "old", old)
	clock.Advance(time.Minute)

	if _, err := a.PutReplicationConfiguration(ctx, &sdk.PutReplicationConfigurationInput{ReplicationConfiguration: &types.ReplicationConfiguration{Rules: []types.ReplicationRule{{
		Destinations:      []types.ReplicationDestination{{Region: aws.String("eu-west-1"), RegistryId: aws.String(other)}, {Region: aws.String("us-west-2"), RegistryId: aws.String(source)}},
		RepositoryFilters: []types.RepositoryFilter{{Filter: aws.String("team"), FilterType: types.RepositoryFilterTypePrefixMatch}},
	}}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.PutReplicationConfiguration(ctx, &sdk.PutReplicationConfigurationInput{ReplicationConfiguration: &types.ReplicationConfiguration{Rules: []types.ReplicationRule{{
		Destinations: []types.ReplicationDestination{{Region: aws.String("not a region"), RegistryId: aws.String(other)}},
	}}}}); errorCode(err) != "InvalidParameterException" {
		t.Errorf("invalid destination: %v", err)
	}

	pushed := image(t, "replicated layer")
	push(t, localURI(host, source, "us-east-1", "team/app"), "v1", pushed)
	push(t, localURI(host, source, "us-east-1", "other/tool"), "v1", pushed)
	st.Tick(ctx)

	// Another account and region.
	replica, err := b.DescribeRepositories(ctx, &sdk.DescribeRepositoriesInput{RepositoryNames: []string{"team/app"}})
	if err != nil || len(replica.Repositories) != 1 {
		t.Fatalf("destination repository: %v, %+v", err, replica)
	}
	if got := replica.Repositories[0]; got.ImageTagMutability != types.ImageTagMutabilityImmutable || aws.ToString(got.RegistryId) != other {
		t.Errorf("replica = %+v", got)
	}
	tags, err := b.ListTagsForResource(ctx, &sdk.ListTagsForResourceInput{ResourceArn: replica.Repositories[0].RepositoryArn})
	if err != nil || len(tags.Tags) != 1 || aws.ToString(tags.Tags[0].Key) != "origin" {
		t.Errorf("replica tags = %+v, %v", tags, err)
	}
	if _, err := b.GetLifecyclePolicy(ctx, &sdk.GetLifecyclePolicyInput{RepositoryName: aws.String("team/app")}); err != nil {
		t.Errorf("replica lifecycle policy: %v", err)
	}
	images, err := b.DescribeImages(ctx, &sdk.DescribeImagesInput{RepositoryName: aws.String("team/app")})
	if err != nil || len(images.ImageDetails) != 1 || images.ImageDetails[0].ImageTags[0] != "v1" {
		t.Fatalf("replicated images = %+v, %v", images, err)
	}
	got, err := pull(t, localURI(host, other, "eu-west-1", "team/app"), "v1")
	if err != nil || digestOf(t, got) != digestOf(t, pushed) {
		t.Fatalf("pull from the other account: %v", err)
	}
	if layers, _ := got.Layers(); len(layers) != 1 {
		t.Errorf("layers = %v", layers)
	}

	// The same account, another region.
	if _, err := pull(t, localURI(host, source, "us-west-2", "team/app"), "v1"); err != nil {
		t.Errorf("pull from the other region: %v", err)
	}

	// An image pushed before the configuration, and a repository outside the
	// filter, aren't replicated.
	if _, err := pull(t, localURI(host, other, "eu-west-1", "team/app"), "old"); err == nil {
		t.Error("an image pushed before the configuration was replicated")
	}
	if _, err := b.DescribeRepositories(ctx, &sdk.DescribeRepositoriesInput{RepositoryNames: []string{"other/tool"}}); errorCode(err) != "RepositoryNotFoundException" {
		t.Errorf("a repository outside the filter was replicated: %v", err)
	}

	// A tag added to a replicated digest follows on the next tick.
	push(t, localURI(host, source, "us-east-1", "team/app"), "stable", pushed)
	st.Tick(ctx)
	if got, err := pull(t, localURI(host, other, "eu-west-1", "team/app"), "stable"); err != nil || digestOf(t, got) != digestOf(t, pushed) {
		t.Errorf("new tag in the replica: %v", err)
	}
}

func TestCreateOnPushTemplate(t *testing.T) {
	_, edge, _ := start(t)
	ctx := t.Context()
	host := hostOf(t, edge)
	c := sdk.NewFromConfig(edge.ConfigAs("123456789012", "test", ""))
	img := image(t, "pushed to a repository that doesn't exist")

	// Without a template for pushes, the repository must exist first.
	ref, _ := name.ParseReference(localURI(host, "123456789012", "us-east-1", "auto/app")+":v1", name.Insecure)
	if err := remote.Write(ref, img, remote.WithContext(ctx)); err == nil {
		t.Fatal("pushed to a repository that doesn't exist")
	}
	if _, err := c.CreateRepositoryCreationTemplate(ctx, &sdk.CreateRepositoryCreationTemplateInput{
		Prefix: aws.String("auto"), AppliedFor: []types.RCTAppliedFor{types.RCTAppliedForCreateOnPush},
		ImageTagMutability: types.ImageTagMutabilityImmutable,
		RepositoryPolicy:   aws.String(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"AWS":"arn:aws:iam::111111111111:root"},"Action":["ecr:BatchGetImage"]}]}`),
		ResourceTags:       []types.Tag{{Key: aws.String("created-by"), Value: aws.String("push")}},
	}); err != nil {
		t.Fatal(err)
	}
	push(t, localURI(host, "123456789012", "us-east-1", "auto/app"), "v1", img)
	repo, err := c.DescribeRepositories(ctx, &sdk.DescribeRepositoriesInput{RepositoryNames: []string{"auto/app"}})
	if err != nil || repo.Repositories[0].ImageTagMutability != types.ImageTagMutabilityImmutable {
		t.Fatalf("created repository = %+v, %v", repo, err)
	}
	if _, err := c.GetRepositoryPolicy(ctx, &sdk.GetRepositoryPolicyInput{RepositoryName: aws.String("auto/app")}); err != nil {
		t.Errorf("repository policy from the template: %v", err)
	}
	tags, _ := c.ListTagsForResource(ctx, &sdk.ListTagsForResourceInput{ResourceArn: repo.Repositories[0].RepositoryArn})
	if len(tags.Tags) != 1 || aws.ToString(tags.Tags[0].Value) != "push" {
		t.Errorf("tags from the template = %+v", tags)
	}
	// The immutability the template set holds.
	ref, _ = name.ParseReference(localURI(host, "123456789012", "us-east-1", "auto/app")+":v1", name.Insecure)
	if err := remote.Write(ref, image(t, "another image"), remote.WithContext(ctx)); err == nil {
		t.Error("overwrote a tag of an immutable repository")
	}
	// A prefix the template doesn't cover is still refused.
	ref, _ = name.ParseReference(localURI(host, "123456789012", "us-east-1", "elsewhere/app")+":v1", name.Insecure)
	if err := remote.Write(ref, img, remote.WithContext(ctx)); err == nil {
		t.Error("created a repository outside the template's prefix")
	}
}

func TestPullThroughCache(t *testing.T) {
	_, edge, _ := start(t)
	ctx := t.Context()
	host := hostOf(t, edge)
	c := sdk.NewFromConfig(edge.ConfigAs("123456789012", "test", ""))
	credentials := &authn.Basic{Username: "mirror-user", Password: "s3cret-token"}

	// The upstream registry asks for the credentials the rule's secret holds.
	var refused atomic.Int32
	inner := ggcr.New()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if user, token, ok := r.BasicAuth(); !ok || user != credentials.Username || token != credentials.Password {
			refused.Add(1)
			w.Header().Set("WWW-Authenticate", `Basic realm="upstream"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		inner.ServeHTTP(w, r)
	}))
	defer upstream.Close()
	upstreamHost := strings.TrimPrefix(upstream.URL, "http://")
	first := image(t, "first version")
	ref, err := name.ParseReference(upstreamHost+"/library/busybox:1.0", name.Insecure)
	if err != nil {
		t.Fatal(err)
	}
	if err := remote.Write(ref, first, remote.WithContext(ctx), remote.WithAuth(credentials)); err != nil {
		t.Fatal(err)
	}

	if _, err := c.CreateRepositoryCreationTemplate(ctx, &sdk.CreateRepositoryCreationTemplateInput{
		Prefix: aws.String("mirror"), AppliedFor: []types.RCTAppliedFor{types.RCTAppliedForPullThroughCache},
		ResourceTags: []types.Tag{{Key: aws.String("origin"), Value: aws.String("cache")}},
	}); err != nil {
		t.Fatal(err)
	}
	secrets := secretsmanager.NewFromConfig(edge.ConfigAs("123456789012", "test", ""))
	secret, err := secrets.CreateSecret(ctx, &secretsmanager.CreateSecretInput{
		Name: aws.String("ecr-pullthroughcache/mirror"), SecretString: aws.String(`{"username":"mirror-user","accessToken":"wrong-token"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.CreatePullThroughCacheRule(ctx, &sdk.CreatePullThroughCacheRuleInput{
		EcrRepositoryPrefix: aws.String("mirror"), UpstreamRegistryUrl: aws.String(upstreamHost), CredentialArn: secret.ARN,
	}); err != nil {
		t.Fatal(err)
	}
	cached := localURI(host, "123456789012", "us-east-1", "mirror/library/busybox")

	// Wrong credentials: the pull fails and no repository appears.
	if _, err := pull(t, cached, "1.0"); err == nil || refused.Load() == 0 {
		t.Fatalf("pull with the wrong credentials: %v, %d refusals", err, refused.Load())
	}
	if _, err := c.DescribeRepositories(ctx, &sdk.DescribeRepositoriesInput{RepositoryNames: []string{"mirror/library/busybox"}}); errorCode(err) != "RepositoryNotFoundException" {
		t.Fatalf("repository after a failed pull: %v", err)
	}
	if _, err := secrets.PutSecretValue(ctx, &secretsmanager.PutSecretValueInput{
		SecretId: secret.ARN, SecretString: aws.String(`{"username":"mirror-user","accessToken":"s3cret-token"}`),
	}); err != nil {
		t.Fatal(err)
	}

	// The first pull fetches from upstream and creates the repository.
	img, err := pull(t, cached, "1.0")
	if err != nil || digestOf(t, img) != digestOf(t, first) {
		t.Fatalf("first pull: %v", err)
	}
	layers, err := img.Layers()
	if err != nil || len(layers) != 1 {
		t.Fatalf("layers: %v, %v", layers, err)
	}
	body, err := layers[0].Compressed()
	if err != nil {
		t.Fatal(err)
	}
	body.Close()
	repo, err := c.DescribeRepositories(ctx, &sdk.DescribeRepositoriesInput{RepositoryNames: []string{"mirror/library/busybox"}})
	if err != nil || len(repo.Repositories) != 1 {
		t.Fatalf("cache repository: %v, %+v", err, repo)
	}
	tags, _ := c.ListTagsForResource(ctx, &sdk.ListTagsForResourceInput{ResourceArn: repo.Repositories[0].RepositoryArn})
	if len(tags.Tags) != 1 || aws.ToString(tags.Tags[0].Value) != "cache" {
		t.Errorf("tags from the PULL_THROUGH_CACHE template = %+v", tags)
	}
	described, err := c.DescribeImages(ctx, &sdk.DescribeImagesInput{RepositoryName: aws.String("mirror/library/busybox")})
	if err != nil || len(described.ImageDetails) != 1 || described.ImageDetails[0].ImageTags[0] != "1.0" {
		t.Errorf("cached images = %+v, %v", described, err)
	}

	// Later pulls come from the cache, even with the upstream gone.
	upstream.Close()
	if got, err := pull(t, cached, "1.0"); err != nil || digestOf(t, got) != digestOf(t, first) {
		t.Errorf("pull with the upstream down: %v", err)
	}

	// A prefix with no rule is a missing repository.
	if _, err := pull(t, localURI(host, "123456789012", "us-east-1", "nomirror/library/busybox"), "1.0"); err == nil {
		t.Error("pulled through a prefix with no rule")
	}
}

func TestPullThroughCacheRefreshesAfterADay(t *testing.T) {
	_, edge, clock := start(t)
	ctx := t.Context()
	host := hostOf(t, edge)
	c := sdk.NewFromConfig(edge.ConfigAs("123456789012", "test", ""))
	upstream := httptest.NewServer(ggcr.New())
	defer upstream.Close()
	upstreamHost := strings.TrimPrefix(upstream.URL, "http://")
	push(t, upstreamHost+"/team/app", "latest", image(t, "first"))
	if _, err := c.CreatePullThroughCacheRule(ctx, &sdk.CreatePullThroughCacheRuleInput{
		EcrRepositoryPrefix: aws.String("mirror"), UpstreamRegistryUrl: aws.String(upstreamHost), UpstreamRepositoryPrefix: aws.String("team"),
	}); err != nil {
		t.Fatal(err)
	}
	cached := localURI(host, "123456789012", "us-east-1", "mirror/app")
	one, err := pull(t, cached, "latest")
	if err != nil {
		t.Fatal(err)
	}
	second := image(t, "second")
	push(t, upstreamHost+"/team/app", "latest", second)

	clock.Advance(23 * time.Hour)
	if got, _ := pull(t, cached, "latest"); digestOf(t, got) != digestOf(t, one) {
		t.Error("the cache asked upstream again within a day")
	}
	clock.Advance(time.Hour)
	if got, err := pull(t, cached, "latest"); err != nil || digestOf(t, got) != digestOf(t, second) {
		t.Errorf("after a day: %v", err)
	}
}
