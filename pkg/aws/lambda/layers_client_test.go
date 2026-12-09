package lambda_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	sdk "github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/lambda/types"
	s3sdk "github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/awstest"
	"github.com/6cclab/stackyard/pkg/aws/lambda"
	"github.com/6cclab/stackyard/pkg/aws/s3"
	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/containers/containerstest"
)

func TestClientLayerVersions(t *testing.T) {
	ctx := t.Context()
	edge := awstest.New(t)
	objects := must[*s3.Service](t)(s3.Open(edge.StateDir, awslocal.NewTargets(), nil))
	t.Cleanup(func() { objects.Close() })
	edge.Edge.Handle("s3", objects.Handler())
	svc := must[*lambda.Service](t)(lambda.Open(edge.StateDir, lambda.Options{
		Runtime: containerstest.New(), Objects: objects, Now: awstest.NewClock().Now,
		Endpoint: func() string { return edge.URL },
	}))
	t.Cleanup(func() { svc.Close() })
	edge.Edge.Handle("lambda", svc.Handler())
	svc.RegisterHTTP(edge.Edge)

	client := sdk.NewFromConfig(edge.Config())
	layer := aws.String("dependencies")
	data := archive(t, "python/library.py", "value = 1")
	first := must[*sdk.PublishLayerVersionOutput](t)(client.PublishLayerVersion(ctx, &sdk.PublishLayerVersionInput{
		LayerName: layer, Content: &types.LayerVersionContentInput{ZipFile: data},
		Description: aws.String("first"), LicenseInfo: aws.String("MIT"),
		CompatibleRuntimes: []types.Runtime{types.RuntimePython313}, CompatibleArchitectures: []types.Architecture{types.ArchitectureArm64},
	}))
	if first.Version != 1 || aws.ToString(first.LayerVersionArn) != "arn:aws:lambda:us-east-1:000000000000:layer:dependencies:1" ||
		first.Content.CodeSize != int64(len(data)) || !strings.HasPrefix(aws.ToString(first.CreatedDate), "2026-12-04") {
		t.Fatalf("publish layer = %+v", first)
	}

	s3c := s3sdk.NewFromConfig(edge.Config(), func(o *s3sdk.Options) { o.UsePathStyle = true })
	bucket, key := aws.String("lambda-layer-test"), aws.String("layer.zip")
	must[*s3sdk.CreateBucketOutput](t)(s3c.CreateBucket(ctx, &s3sdk.CreateBucketInput{Bucket: bucket}))
	must[*s3sdk.PutObjectOutput](t)(s3c.PutObject(ctx, &s3sdk.PutObjectInput{Bucket: bucket, Key: key, Body: bytes.NewReader(data)}))
	second := must[*sdk.PublishLayerVersionOutput](t)(client.PublishLayerVersion(ctx, &sdk.PublishLayerVersionInput{
		LayerName: layer, Content: &types.LayerVersionContentInput{S3Bucket: bucket, S3Key: key},
		CompatibleRuntimes: []types.Runtime{types.RuntimePython313}, CompatibleArchitectures: []types.Architecture{types.ArchitectureX8664},
	}))
	if second.Version != 2 || aws.ToString(second.Content.CodeSha256) != aws.ToString(first.Content.CodeSha256) {
		t.Fatalf("publish S3 layer = %+v", second)
	}

	got := must[*sdk.GetLayerVersionOutput](t)(client.GetLayerVersion(ctx, &sdk.GetLayerVersionInput{LayerName: first.LayerArn, VersionNumber: aws.Int64(1)}))
	byARN := must[*sdk.GetLayerVersionByArnOutput](t)(client.GetLayerVersionByArn(ctx, &sdk.GetLayerVersionByArnInput{Arn: first.LayerVersionArn}))
	if aws.ToString(got.LicenseInfo) != "MIT" || aws.ToString(byARN.Description) != "first" || byARN.Version != 1 {
		t.Fatalf("get layer by name = %+v, by ARN = %+v", got, byARN)
	}
	download := must[*http.Response](t)(http.Get(aws.ToString(byARN.Content.Location)))
	defer download.Body.Close()
	if body := must[[]byte](t)(io.ReadAll(download.Body)); download.StatusCode != 200 || !bytes.Equal(body, data) {
		t.Fatalf("download layer = %d, %d bytes", download.StatusCode, len(body))
	}

	list := must[*sdk.ListLayersOutput](t)(client.ListLayers(ctx, &sdk.ListLayersInput{
		CompatibleRuntime: types.RuntimePython313, CompatibleArchitecture: types.ArchitectureArm64,
	}))
	if len(list.Layers) != 1 || aws.ToString(list.Layers[0].LayerName) != *layer || list.Layers[0].LatestMatchingVersion.Version != 1 {
		t.Fatalf("list matching layers = %+v", list.Layers)
	}
	versions := must[*sdk.ListLayerVersionsOutput](t)(client.ListLayerVersions(ctx, &sdk.ListLayerVersionsInput{
		LayerName: layer, CompatibleRuntime: types.RuntimePython313, CompatibleArchitecture: types.ArchitectureX8664,
	}))
	if len(versions.LayerVersions) != 1 || versions.LayerVersions[0].Version != 2 {
		t.Fatalf("list matching versions = %+v", versions.LayerVersions)
	}
	versions = must[*sdk.ListLayerVersionsOutput](t)(client.ListLayerVersions(ctx, &sdk.ListLayerVersionsInput{LayerName: layer, MaxItems: aws.Int32(1)}))
	if len(versions.LayerVersions) != 1 || versions.LayerVersions[0].Version != 2 || versions.NextMarker == nil {
		t.Fatalf("list versions first page = %+v", versions)
	}
	versions = must[*sdk.ListLayerVersionsOutput](t)(client.ListLayerVersions(ctx, &sdk.ListLayerVersionsInput{LayerName: layer, Marker: versions.NextMarker}))
	if len(versions.LayerVersions) != 1 || versions.LayerVersions[0].Version != 1 {
		t.Fatalf("list versions second page = %+v", versions)
	}

	for _, version := range []int64{1, 2} {
		must[*sdk.DeleteLayerVersionOutput](t)(client.DeleteLayerVersion(ctx, &sdk.DeleteLayerVersionInput{LayerName: layer, VersionNumber: aws.Int64(version)}))
	}
	_, err := client.GetLayerVersionByArn(ctx, &sdk.GetLayerVersionByArnInput{Arn: first.LayerVersionArn})
	checkError(t, err, "ResourceNotFoundException")
	third := must[*sdk.PublishLayerVersionOutput](t)(client.PublishLayerVersion(ctx, &sdk.PublishLayerVersionInput{
		LayerName: layer, Content: &types.LayerVersionContentInput{ZipFile: data},
	}))
	if third.Version != 3 {
		t.Fatalf("publish after all versions deleted = %d", third.Version)
	}
}

func TestClientLayerPolicies(t *testing.T) {
	ctx := t.Context()
	edge, _, owner := setup(t, lambda.Options{Runtime: containerstest.New(), Now: awstest.NewClock().Now})
	const account = "123456789012"
	other := sdk.NewFromConfig(edge.ConfigAs(account, "test", ""))
	name := aws.String("shared")
	layer := must[*sdk.PublishLayerVersionOutput](t)(owner.PublishLayerVersion(ctx, &sdk.PublishLayerVersionInput{
		LayerName: name, Content: &types.LayerVersionContentInput{ZipFile: archive(t, "python/shared.py", "value = 1")},
	}))
	fn := input("consumer", &types.FunctionCode{ZipFile: archive(t, "main.py", "")})
	fn.Role = aws.String("arn:aws:iam::" + account + ":role/function")
	fn.Layers = []string{*layer.LayerVersionArn}
	_, err := other.CreateFunction(ctx, fn)
	checkError(t, err, "AccessDeniedException")

	statementID := aws.String("share")
	permission := &sdk.AddLayerVersionPermissionInput{
		LayerName: name, VersionNumber: aws.Int64(1), Action: aws.String("lambda:GetLayerVersion"),
		Principal: aws.String(account), StatementId: statementID,
	}
	added := must[*sdk.AddLayerVersionPermissionOutput](t)(owner.AddLayerVersionPermission(ctx, permission))
	if !strings.Contains(aws.ToString(added.Statement), "arn:aws:iam::"+account+":root") || added.RevisionId == nil {
		t.Fatalf("add layer permission = %+v", added)
	}
	_, err = owner.AddLayerVersionPermission(ctx, permission)
	checkError(t, err, "ResourceConflictException")
	policy := must[*sdk.GetLayerVersionPolicyOutput](t)(owner.GetLayerVersionPolicy(ctx, &sdk.GetLayerVersionPolicyInput{LayerName: name, VersionNumber: aws.Int64(1)}))
	if aws.ToString(policy.RevisionId) != aws.ToString(added.RevisionId) || !strings.Contains(aws.ToString(policy.Policy), aws.ToString(added.Statement)) {
		t.Fatalf("get layer policy = %+v", policy)
	}
	must[*sdk.GetLayerVersionByArnOutput](t)(other.GetLayerVersionByArn(ctx, &sdk.GetLayerVersionByArnInput{Arn: layer.LayerVersionArn}))
	created := must[*sdk.CreateFunctionOutput](t)(other.CreateFunction(ctx, fn))
	if len(created.Layers) != 1 || aws.ToString(created.Layers[0].Arn) != *layer.LayerVersionArn || created.Layers[0].CodeSize != layer.Content.CodeSize {
		t.Fatalf("create with shared layer = %+v", created.Layers)
	}

	remove := &sdk.RemoveLayerVersionPermissionInput{LayerName: name, VersionNumber: aws.Int64(1), StatementId: statementID, RevisionId: aws.String("stale")}
	_, err = owner.RemoveLayerVersionPermission(ctx, remove)
	checkError(t, err, "PreconditionFailedException")
	remove.RevisionId = policy.RevisionId
	must[*sdk.RemoveLayerVersionPermissionOutput](t)(owner.RemoveLayerVersionPermission(ctx, remove))
	_, err = owner.GetLayerVersionPolicy(ctx, &sdk.GetLayerVersionPolicyInput{LayerName: name, VersionNumber: aws.Int64(1)})
	checkError(t, err, "ResourceNotFoundException")
	_, err = other.GetLayerVersionByArn(ctx, &sdk.GetLayerVersionByArnInput{Arn: layer.LayerVersionArn})
	checkError(t, err, "AccessDeniedException")
}

func TestClientFunctionLayers(t *testing.T) {
	ctx := t.Context()
	fake := containerstest.New()
	fake.Handler = func(c containers.Container) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			for dir, dest := range c.Mounts {
				if dest == "/opt:ro" {
					data, err := os.ReadFile(filepath.Join(dir, "python", "library.py"))
					if err != nil {
						http.Error(w, err.Error(), 500)
						return
					}
					json.NewEncoder(w).Encode(string(data))
					return
				}
			}
			json.NewEncoder(w).Encode("no layers")
		})
	}
	_, _, client := setup(t, lambda.Options{Runtime: fake, Now: awstest.NewClock().Now})
	name := aws.String("layers")
	publish := func(content string) string {
		out := must[*sdk.PublishLayerVersionOutput](t)(client.PublishLayerVersion(ctx, &sdk.PublishLayerVersionInput{
			LayerName: name, Content: &types.LayerVersionContentInput{ZipFile: archive(t, "python/library.py", content)},
		}))
		return *out.LayerVersionArn
	}
	first, second := publish("first"), publish("second")

	fn := input(*name, &types.FunctionCode{ZipFile: archive(t, "main.py", "")})
	fn.Layers = []string{"arn:aws:lambda:us-east-1:000000000000:layer:missing:1"}
	_, err := client.CreateFunction(ctx, fn)
	checkError(t, err, "ResourceNotFoundException")
	fn.Layers = slices.Repeat([]string{first}, 6)
	_, err = client.CreateFunction(ctx, fn)
	checkError(t, err, "InvalidParameterValueException")
	fn.Layers, fn.Publish = []string{first, second}, true
	created := must[*sdk.CreateFunctionOutput](t)(client.CreateFunction(ctx, fn))
	if len(created.Layers) != 2 || aws.ToString(created.Layers[1].Arn) != second {
		t.Fatalf("create function layers = %+v", created.Layers)
	}
	got := must[*sdk.GetFunctionOutput](t)(client.GetFunction(ctx, &sdk.GetFunctionInput{FunctionName: name}))
	if len(got.Configuration.Layers) != 2 || got.Configuration.Layers[0].CodeSize == 0 {
		t.Fatalf("get function layers = %+v", got.Configuration.Layers)
	}
	invoke := func(qualifier *string, want string) {
		t.Helper()
		out := must[*sdk.InvokeOutput](t)(client.Invoke(ctx, &sdk.InvokeInput{FunctionName: name, Qualifier: qualifier}))
		if strings.TrimSpace(string(out.Payload)) != `"`+want+`"` {
			t.Fatalf("invoke %v = %s, want %s", aws.ToString(qualifier), out.Payload, want)
		}
	}
	invoke(nil, "second")
	updated := must[*sdk.UpdateFunctionConfigurationOutput](t)(client.UpdateFunctionConfiguration(ctx, &sdk.UpdateFunctionConfigurationInput{
		FunctionName: name, Layers: []string{second, first},
	}))
	if len(updated.Layers) != 2 || aws.ToString(updated.Layers[1].Arn) != first {
		t.Fatalf("update function layers = %+v", updated.Layers)
	}
	invoke(nil, "first")
	must[*sdk.DeleteLayerVersionOutput](t)(client.DeleteLayerVersion(ctx, &sdk.DeleteLayerVersionInput{LayerName: name, VersionNumber: aws.Int64(2)}))
	invoke(created.Version, "second")
	must[*sdk.UpdateFunctionConfigurationOutput](t)(client.UpdateFunctionConfiguration(ctx, &sdk.UpdateFunctionConfigurationInput{
		FunctionName: name, Layers: []string{},
	}))
	invoke(nil, "no layers")

	must[*sdk.DeleteFunctionOutput](t)(client.DeleteFunction(ctx, &sdk.DeleteFunctionInput{FunctionName: name}))
	must[*sdk.GetLayerVersionOutput](t)(client.GetLayerVersion(ctx, &sdk.GetLayerVersionInput{LayerName: name, VersionNumber: aws.Int64(1)}))

	image := &sdk.CreateFunctionInput{FunctionName: aws.String("image-with-layers"), Role: aws.String(role),
		PackageType: types.PackageTypeImage, Layers: []string{first}, Code: &types.FunctionCode{ImageUri: aws.String("image:latest")}}
	_, err = client.CreateFunction(ctx, image)
	checkError(t, err, "InvalidParameterValueException")
	image.Layers = nil
	must[*sdk.CreateFunctionOutput](t)(client.CreateFunction(ctx, image))
	_, err = client.UpdateFunctionConfiguration(ctx, &sdk.UpdateFunctionConfigurationInput{FunctionName: image.FunctionName, Layers: []string{first}})
	checkError(t, err, "InvalidParameterValueException")
}
