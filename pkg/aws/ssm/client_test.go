package ssm_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	awskms "github.com/aws/aws-sdk-go-v2/service/kms"
	awsssm "github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/aws/aws-sdk-go-v2/service/ssm/types"
	"github.com/aws/smithy-go"

	"github.com/6cclab/stackyard/pkg/aws/awstest"
	"github.com/6cclab/stackyard/pkg/aws/kms"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
	"github.com/6cclab/stackyard/pkg/aws/ssm"
)

type env struct {
	st  *awstest.Stack
	c   *awsssm.Client
	kms *awskms.Client
}

func start(t *testing.T) *env {
	t.Helper()
	st := awstest.New(t)
	clock := awstest.NewClock()
	k, err := kms.Open(st.StateDir, nil, clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { k.Close() })
	svc, err := ssm.Open(st.StateDir, nil, clock.Now, k)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { svc.Close() })
	st.Edge.Handle("kms", k.Handler(), kms.TargetPrefix)
	st.Edge.Handle("ssm", svc.Handler(), ssm.TargetPrefix)
	cfg := st.Config()
	return &env{st, awsssm.NewFromConfig(cfg), awskms.NewFromConfig(cfg)}
}

func code(err error) string {
	var ae smithy.APIError
	if errors.As(err, &ae) {
		return ae.ErrorCode()
	}
	var pe *protocol.Error
	if errors.As(err, &pe) {
		return pe.Code
	}
	return ""
}

func (e *env) put(t *testing.T, name, value string, typ types.ParameterType, overwrite bool) *awsssm.PutParameterOutput {
	t.Helper()
	out, err := e.c.PutParameter(context.Background(), &awsssm.PutParameterInput{Name: aws.String(name), Value: aws.String(value), Type: typ, Overwrite: aws.Bool(overwrite)})
	if err != nil {
		t.Fatalf("PutParameter(%s): %v", name, err)
	}
	return out
}

func TestParameterVersionsAndSelectors(t *testing.T) {
	e := start(t)
	ctx := context.Background()
	if v := e.put(t, "/app/db/host", "one", types.ParameterTypeString, false).Version; v != 1 {
		t.Errorf("first version = %d", v)
	}
	if _, err := e.c.PutParameter(ctx, &awsssm.PutParameterInput{Name: aws.String("/app/db/host"), Value: aws.String("x"), Type: types.ParameterTypeString}); code(err) != "ParameterAlreadyExists" {
		t.Errorf("put without overwrite: %v", err)
	}
	if v := e.put(t, "/app/db/host", "two", types.ParameterTypeString, true).Version; v != 2 {
		t.Errorf("second version = %d", v)
	}
	e.put(t, "/app/db/host", "three", types.ParameterTypeString, true)

	got, err := e.c.GetParameter(ctx, &awsssm.GetParameterInput{Name: aws.String("/app/db/host")})
	if err != nil || aws.ToString(got.Parameter.Value) != "three" || got.Parameter.Version != 3 {
		t.Fatalf("latest = %+v, %v", got, err)
	}
	if want := "arn:aws:ssm:us-east-1:000000000000:parameter/app/db/host"; aws.ToString(got.Parameter.ARN) != want {
		t.Errorf("arn = %s, want %s", aws.ToString(got.Parameter.ARN), want)
	}
	v1, err := e.c.GetParameter(ctx, &awsssm.GetParameterInput{Name: aws.String("/app/db/host:1")})
	if err != nil || aws.ToString(v1.Parameter.Value) != "one" || aws.ToString(v1.Parameter.Selector) != ":1" {
		t.Errorf("version selector = %+v, %v", v1, err)
	}
	if _, err := e.c.GetParameter(ctx, &awsssm.GetParameterInput{Name: aws.String("/app/db/host:9")}); code(err) != "ParameterVersionNotFound" {
		t.Errorf("missing version: %v", err)
	}
	if _, err := e.c.GetParameter(ctx, &awsssm.GetParameterInput{Name: aws.String("/app/none")}); code(err) != "ParameterNotFound" {
		t.Errorf("missing parameter: %v", err)
	}
	byARN, err := e.c.GetParameter(ctx, &awsssm.GetParameterInput{Name: got.Parameter.ARN})
	if err != nil || aws.ToString(byARN.Parameter.Value) != "three" {
		t.Errorf("get by ARN = %+v, %v", byARN, err)
	}

	// Labels move between versions and select them.
	lab, err := e.c.LabelParameterVersion(ctx, &awsssm.LabelParameterVersionInput{Name: aws.String("/app/db/host"), ParameterVersion: aws.Int64(1), Labels: []string{"stable", "blue"}})
	if err != nil || lab.ParameterVersion != 1 || len(lab.InvalidLabels) != 0 {
		t.Fatalf("label = %+v, %v", lab, err)
	}
	if _, err := e.c.LabelParameterVersion(ctx, &awsssm.LabelParameterVersionInput{Name: aws.String("/app/db/host"), Labels: []string{"stable"}}); err != nil {
		t.Fatal(err)
	}
	byLabel, err := e.c.GetParameter(ctx, &awsssm.GetParameterInput{Name: aws.String("/app/db/host:stable")})
	if err != nil || byLabel.Parameter.Version != 3 {
		t.Errorf("label moved to the latest version, got %+v, %v", byLabel, err)
	}
	if b, _ := e.c.GetParameter(ctx, &awsssm.GetParameterInput{Name: aws.String("/app/db/host:blue")}); b.Parameter.Version != 1 {
		t.Errorf("blue = %+v", b)
	}
	bad, err := e.c.LabelParameterVersion(ctx, &awsssm.LabelParameterVersionInput{Name: aws.String("/app/db/host"), Labels: []string{"ok", "1bad"}})
	if err != nil || len(bad.InvalidLabels) != 1 || bad.InvalidLabels[0] != "1bad" {
		t.Errorf("invalid labels = %+v, %v", bad, err)
	}
	un, err := e.c.UnlabelParameterVersion(ctx, &awsssm.UnlabelParameterVersionInput{Name: aws.String("/app/db/host"), ParameterVersion: aws.Int64(1), Labels: []string{"blue", "nothere"}})
	if err != nil || len(un.RemovedLabels) != 1 || len(un.InvalidLabels) != 1 {
		t.Errorf("unlabel = %+v, %v", un, err)
	}

	hist, err := e.c.GetParameterHistory(ctx, &awsssm.GetParameterHistoryInput{Name: aws.String("/app/db/host")})
	if err != nil || len(hist.Parameters) != 3 || aws.ToString(hist.Parameters[0].Value) != "one" || len(hist.Parameters[2].Labels) != 1 {
		t.Errorf("history = %+v, %v", hist, err)
	}

	// GetParameters reports what it can't find, selectors included.
	many, err := e.c.GetParameters(ctx, &awsssm.GetParametersInput{Names: []string{"/app/db/host", "/app/db/host:2", "/nope", "/app/db/host:9"}})
	if err != nil || len(many.Parameters) != 2 || len(many.InvalidParameters) != 2 {
		t.Errorf("GetParameters = %+v, %v", many, err)
	}

	if _, err := e.c.DeleteParameter(ctx, &awsssm.DeleteParameterInput{Name: aws.String("/app/db/host")}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.c.DeleteParameter(ctx, &awsssm.DeleteParameterInput{Name: aws.String("/app/db/host")}); code(err) != "ParameterNotFound" {
		t.Errorf("second delete: %v", err)
	}
}

func TestNamesWithAndWithoutLeadingSlash(t *testing.T) {
	e := start(t)
	ctx := context.Background()
	e.put(t, "flat", "v", types.ParameterTypeString, false)
	got, err := e.c.GetParameter(ctx, &awsssm.GetParameterInput{Name: aws.String("flat")})
	if err != nil || aws.ToString(got.Parameter.ARN) != "arn:aws:ssm:us-east-1:000000000000:parameter/flat" {
		t.Errorf("flat = %+v, %v", got, err)
	}
	// The ARN of a flat name finds it.
	if _, err := e.c.GetParameter(ctx, &awsssm.GetParameterInput{Name: got.Parameter.ARN}); err != nil {
		t.Errorf("flat by ARN: %v", err)
	}
	d, _ := e.c.DescribeParameters(ctx, &awsssm.DescribeParametersInput{ParameterFilters: []types.ParameterStringFilter{{Key: aws.String("Name"), Option: aws.String("Equals"), Values: []string{"flat"}}}})
	if len(d.Parameters) != 1 {
		t.Errorf("describe by name = %d", len(d.Parameters))
	}
	for _, bad := range []string{"/a//b", "ssm-x", "/a b", "/" + strings.Repeat("l/", 15) + "x"} {
		if _, err := e.c.PutParameter(ctx, &awsssm.PutParameterInput{Name: aws.String(bad), Value: aws.String("v"), Type: types.ParameterTypeString}); err == nil {
			t.Errorf("name %q accepted", bad)
		}
	}
}

func TestSecureStringEncryption(t *testing.T) {
	e := start(t)
	ctx := context.Background()
	const secret = "plaintext-marker-5d21e8"
	e.put(t, "/app/token", secret, types.ParameterTypeSecureString, false)
	raw, err := e.c.GetParameter(ctx, &awsssm.GetParameterInput{Name: aws.String("/app/token")})
	if err != nil || aws.ToString(raw.Parameter.Value) == secret || aws.ToString(raw.Parameter.Value) == "" {
		t.Fatalf("without decryption = %+v, %v", raw, err)
	}
	dec, err := e.c.GetParameter(ctx, &awsssm.GetParameterInput{Name: aws.String("/app/token"), WithDecryption: aws.Bool(true)})
	if err != nil || aws.ToString(dec.Parameter.Value) != secret {
		t.Errorf("with decryption = %+v, %v", dec, err)
	}
	d, _ := e.c.DescribeParameters(ctx, &awsssm.DescribeParametersInput{})
	if len(d.Parameters) != 1 || aws.ToString(d.Parameters[0].KeyId) != "alias/aws/ssm" {
		t.Errorf("default key id = %+v", d.Parameters)
	}
	filepath.WalkDir(e.st.StateDir, func(p string, de os.DirEntry, err error) error {
		if err == nil && !de.IsDir() && strings.Contains(p, "accounts") {
			if data, _ := os.ReadFile(p); bytes.Contains(data, []byte(secret)) {
				t.Errorf("%s holds the SecureString value in the clear", p)
			}
		}
		return nil
	})

	// A custom key must exist, and is used: with it disabled, reading fails.
	if _, err := e.c.PutParameter(ctx, &awsssm.PutParameterInput{Name: aws.String("/app/k"), Value: aws.String("v"), Type: types.ParameterTypeSecureString, KeyId: aws.String("alias/missing")}); code(err) != "InvalidKeyId" {
		t.Errorf("missing key: %v", err)
	}
	key, _ := e.kms.CreateKey(ctx, &awskms.CreateKeyInput{})
	kid := key.KeyMetadata.KeyId
	if _, err := e.c.PutParameter(ctx, &awsssm.PutParameterInput{Name: aws.String("/app/k"), Value: aws.String("v"), Type: types.ParameterTypeSecureString, KeyId: kid}); err != nil {
		t.Fatal(err)
	}
	if got, err := e.c.GetParameter(ctx, &awsssm.GetParameterInput{Name: aws.String("/app/k"), WithDecryption: aws.Bool(true)}); err != nil || aws.ToString(got.Parameter.Value) != "v" {
		t.Errorf("custom key read = %+v, %v", got, err)
	}
	e.kms.DisableKey(ctx, &awskms.DisableKeyInput{KeyId: kid})
	if _, err := e.c.GetParameter(ctx, &awsssm.GetParameterInput{Name: aws.String("/app/k"), WithDecryption: aws.Bool(true)}); code(err) != "DisabledException" {
		t.Errorf("read with a disabled key: %v", err)
	}
	if _, err := e.c.GetParameter(ctx, &awsssm.GetParameterInput{Name: aws.String("/app/k")}); err != nil {
		t.Errorf("read without decryption needs no key: %v", err)
	}
}

func TestPutParameterRules(t *testing.T) {
	e := start(t)
	ctx := context.Background()
	put := func(in *awsssm.PutParameterInput) error {
		in.Type = types.ParameterTypeString
		_, err := e.c.PutParameter(ctx, in)
		return err
	}
	if err := put(&awsssm.PutParameterInput{Name: aws.String("/p/num"), Value: aws.String("abc"), AllowedPattern: aws.String(`^\d+$`)}); code(err) != "ParameterPatternMismatchException" {
		t.Errorf("pattern mismatch: %v", err)
	}
	if err := put(&awsssm.PutParameterInput{Name: aws.String("/p/num"), Value: aws.String("42"), AllowedPattern: aws.String(`^\d+$`), Description: aws.String("a number")}); err != nil {
		t.Fatal(err)
	}
	// An overwrite that leaves out the description and pattern keeps them.
	if err := put(&awsssm.PutParameterInput{Name: aws.String("/p/num"), Value: aws.String("43"), Overwrite: aws.Bool(true)}); code(err) != "" {
		t.Errorf("overwrite: %v", err)
	}
	d, _ := e.c.DescribeParameters(ctx, &awsssm.DescribeParametersInput{})
	if m := d.Parameters[0]; aws.ToString(m.Description) != "a number" || aws.ToString(m.AllowedPattern) != `^\d+$` || m.Version != 2 || m.Tier != types.ParameterTierStandard {
		t.Errorf("metadata = %+v", m)
	}
	if err := put(&awsssm.PutParameterInput{Name: aws.String("/p/t"), Value: aws.String("v"), Overwrite: aws.Bool(true), Tags: []types.Tag{{Key: aws.String("a"), Value: aws.String("b")}}}); code(err) != "ValidationException" {
		t.Errorf("tags with overwrite: %v", err)
	}
	if err := put(&awsssm.PutParameterInput{Name: aws.String("/p/big"), Value: aws.String(strings.Repeat("x", 5000))}); code(err) != "ValidationException" {
		t.Errorf("5000 chars in the standard tier: %v", err)
	}
	out, err := e.c.PutParameter(ctx, &awsssm.PutParameterInput{Name: aws.String("/p/big"), Value: aws.String(strings.Repeat("x", 5000)), Type: types.ParameterTypeString, Tier: types.ParameterTierAdvanced})
	if err != nil || out.Tier != types.ParameterTierAdvanced {
		t.Errorf("advanced put = %+v, %v", out, err)
	}
	if _, err := e.c.PutParameter(ctx, &awsssm.PutParameterInput{Name: aws.String("/p/big"), Value: aws.String("small"), Type: types.ParameterTypeString, Overwrite: aws.Bool(true), Tier: types.ParameterTierStandard}); code(err) != "ValidationException" {
		t.Errorf("tier downgrade: %v", err)
	}
	if _, err := e.c.PutParameter(ctx, &awsssm.PutParameterInput{Name: aws.String("/p/list"), Value: aws.String("a,b,c"), Type: types.ParameterTypeStringList}); err != nil {
		t.Fatal(err)
	}
	if got, _ := e.c.GetParameter(ctx, &awsssm.GetParameterInput{Name: aws.String("/p/list")}); got.Parameter.Type != types.ParameterTypeStringList || aws.ToString(got.Parameter.Value) != "a,b,c" {
		t.Errorf("string list = %+v", got.Parameter)
	}
}

func TestGetParametersByPath(t *testing.T) {
	e := start(t)
	ctx := context.Background()
	for _, n := range []string{"/app/a", "/app/b", "/app/c", "/app/sub/d", "/app/sub/deep/e", "/appx/f", "/other/g"} {
		e.put(t, n, "v", types.ParameterTypeString, false)
	}
	list := func(in *awsssm.GetParametersByPathInput) []string {
		var names []string
		for {
			out, err := e.c.GetParametersByPath(ctx, in)
			if err != nil {
				t.Fatal(err)
			}
			for _, p := range out.Parameters {
				names = append(names, aws.ToString(p.Name))
			}
			if out.NextToken == nil {
				return names
			}
			in.NextToken = out.NextToken
		}
	}
	if got := strings.Join(list(&awsssm.GetParametersByPathInput{Path: aws.String("/app")}), ","); got != "/app/a,/app/b,/app/c" {
		t.Errorf("one level = %s", got)
	}
	if got := strings.Join(list(&awsssm.GetParametersByPathInput{Path: aws.String("/app"), Recursive: aws.Bool(true), MaxResults: aws.Int32(2)}), ","); got != "/app/a,/app/b,/app/c,/app/sub/d,/app/sub/deep/e" {
		t.Errorf("recursive, paged by 2 = %s", got)
	}
	if got := list(&awsssm.GetParametersByPathInput{Path: aws.String("/app"), Recursive: aws.Bool(true), ParameterFilters: []types.ParameterStringFilter{{Key: aws.String("Type"), Values: []string{"SecureString"}}}}); len(got) != 0 {
		t.Errorf("type filter = %v", got)
	}
	if _, err := e.c.GetParametersByPath(ctx, &awsssm.GetParametersByPathInput{Path: aws.String("app")}); code(err) != "ValidationException" {
		t.Errorf("path without a slash: %v", err)
	}
	if _, err := e.c.GetParametersByPath(ctx, &awsssm.GetParametersByPathInput{Path: aws.String("/app"), MaxResults: aws.Int32(11)}); code(err) != "ValidationException" {
		t.Errorf("MaxResults 11: %v", err)
	}
}

func TestDescribeParametersFiltersAndPages(t *testing.T) {
	e := start(t)
	ctx := context.Background()
	for i, n := range []string{"/a/1", "/a/2", "/a/3", "/b/1"} {
		in := &awsssm.PutParameterInput{Name: aws.String(n), Value: aws.String("v"), Type: types.ParameterTypeString}
		if i < 2 {
			in.Tags = []types.Tag{{Key: aws.String("env"), Value: aws.String("prod")}}
		}
		if _, err := e.c.PutParameter(ctx, in); err != nil {
			t.Fatal(err)
		}
	}
	count := func(in *awsssm.DescribeParametersInput) (n, pages int) {
		for {
			out, err := e.c.DescribeParameters(ctx, in)
			if err != nil {
				t.Fatal(err)
			}
			n += len(out.Parameters)
			pages++
			if out.NextToken == nil {
				return
			}
			in.NextToken = out.NextToken
		}
	}
	if n, pages := count(&awsssm.DescribeParametersInput{MaxResults: aws.Int32(3)}); n != 4 || pages != 2 {
		t.Errorf("all = %d in %d pages", n, pages)
	}
	if n, _ := count(&awsssm.DescribeParametersInput{ParameterFilters: []types.ParameterStringFilter{{Key: aws.String("Path"), Option: aws.String("OneLevel"), Values: []string{"/a"}}}}); n != 3 {
		t.Errorf("path filter = %d", n)
	}
	if n, _ := count(&awsssm.DescribeParametersInput{ParameterFilters: []types.ParameterStringFilter{{Key: aws.String("tag:env"), Values: []string{"prod"}}}}); n != 2 {
		t.Errorf("tag filter = %d", n)
	}
	if n, _ := count(&awsssm.DescribeParametersInput{Filters: []types.ParametersFilter{{Key: types.ParametersFilterKeyType, Values: []string{"String"}}}}); n != 4 {
		t.Errorf("legacy Type filter = %d", n)
	}
	if _, err := e.c.DescribeParameters(ctx, &awsssm.DescribeParametersInput{ParameterFilters: []types.ParameterStringFilter{{Key: aws.String("Bogus"), Values: []string{"x"}}}}); code(err) != "InvalidFilterKey" {
		t.Errorf("bad filter key: %v", err)
	}
}

func TestTagsAndDeleteParameters(t *testing.T) {
	e := start(t)
	ctx := context.Background()
	e.put(t, "/t/a", "v", types.ParameterTypeString, false)
	e.put(t, "/t/b", "v", types.ParameterTypeString, false)
	if _, err := e.c.AddTagsToResource(ctx, &awsssm.AddTagsToResourceInput{ResourceType: types.ResourceTypeForTaggingParameter, ResourceId: aws.String("/t/a"),
		Tags: []types.Tag{{Key: aws.String("env"), Value: aws.String("dev")}, {Key: aws.String("team"), Value: aws.String("x")}}}); err != nil {
		t.Fatal(err)
	}
	e.c.RemoveTagsFromResource(ctx, &awsssm.RemoveTagsFromResourceInput{ResourceType: types.ResourceTypeForTaggingParameter, ResourceId: aws.String("/t/a"), TagKeys: []string{"team"}})
	tags, err := e.c.ListTagsForResource(ctx, &awsssm.ListTagsForResourceInput{ResourceType: types.ResourceTypeForTaggingParameter, ResourceId: aws.String("/t/a")})
	if err != nil || len(tags.TagList) != 1 || aws.ToString(tags.TagList[0].Key) != "env" {
		t.Errorf("tags = %+v, %v", tags, err)
	}
	if _, err := e.c.ListTagsForResource(ctx, &awsssm.ListTagsForResourceInput{ResourceType: types.ResourceTypeForTaggingParameter, ResourceId: aws.String("/t/none")}); code(err) != "InvalidResourceId" {
		t.Errorf("tags of a missing parameter: %v", err)
	}
	if _, err := e.c.ListTagsForResource(ctx, &awsssm.ListTagsForResourceInput{ResourceType: types.ResourceTypeForTaggingDocument, ResourceId: aws.String("missing-document")}); code(err) != "InvalidResourceId" {
		t.Errorf("tags of a missing document: %v", err)
	}

	del, err := e.c.DeleteParameters(ctx, &awsssm.DeleteParametersInput{Names: []string{"/t/a", "/t/b", "/t/none"}})
	if err != nil || len(del.DeletedParameters) != 2 || len(del.InvalidParameters) != 1 || del.InvalidParameters[0] != "/t/none" {
		t.Errorf("DeleteParameters = %+v, %v", del, err)
	}
}

func TestVersionHistoryLimitAndLabelProtection(t *testing.T) {
	e := start(t)
	ctx := context.Background()
	e.put(t, "/h/p", "v1", types.ParameterTypeString, false)
	for range 99 {
		e.put(t, "/h/p", "v", types.ParameterTypeString, true)
	}
	// 100 versions: the next put drops version 1.
	if v := e.put(t, "/h/p", "v101", types.ParameterTypeString, true).Version; v != 101 {
		t.Errorf("version = %d", v)
	}
	if _, err := e.c.GetParameter(ctx, &awsssm.GetParameterInput{Name: aws.String("/h/p:1")}); code(err) != "ParameterVersionNotFound" {
		t.Errorf("version 1 after the 101st put: %v", err)
	}
	// A labelled oldest version blocks the put until the label moves.
	if _, err := e.c.LabelParameterVersion(ctx, &awsssm.LabelParameterVersionInput{Name: aws.String("/h/p"), ParameterVersion: aws.Int64(2), Labels: []string{"keep"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.c.PutParameter(ctx, &awsssm.PutParameterInput{Name: aws.String("/h/p"), Value: aws.String("x"), Type: types.ParameterTypeString, Overwrite: aws.Bool(true)}); code(err) != "ParameterMaxVersionLimitExceeded" {
		t.Errorf("put with a labelled oldest version: %v", err)
	}
}
