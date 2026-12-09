package secretsmanager_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awskms "github.com/aws/aws-sdk-go-v2/service/kms"
	awssm "github.com/aws/aws-sdk-go-v2/service/secretsmanager"
	"github.com/aws/aws-sdk-go-v2/service/secretsmanager/types"
	"github.com/aws/smithy-go"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/awstest"
	"github.com/6cclab/stackyard/pkg/aws/kms"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
	"github.com/6cclab/stackyard/pkg/aws/secretsmanager"
)

type env struct {
	st    *awstest.Stack
	sm    *awssm.Client
	kms   *awskms.Client
	svc   *secretsmanager.Service
	clock *awstest.Clock
	// targets routes the rotation function's invocations to a fake runtime.
	targets *awslocal.Targets
}

func start(t *testing.T) *env {
	t.Helper()
	st := awstest.New(t)
	clock := awstest.NewClock()
	targets := awslocal.NewTargets()
	k, err := kms.Open(st.StateDir, nil, clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { k.Close() })
	svc, err := secretsmanager.Open(st.StateDir, targets, clock.Now, k)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { svc.Close() })
	st.Edge.Handle("kms", k.Handler(), kms.TargetPrefix)
	st.Edge.Handle("secretsmanager", svc.Handler(), secretsmanager.TargetPrefix)
	cfg := st.Config()
	return &env{st, awssm.NewFromConfig(cfg), awskms.NewFromConfig(cfg), svc, clock, targets}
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

func value(t *testing.T, c *awssm.Client, in *awssm.GetSecretValueInput) *awssm.GetSecretValueOutput {
	t.Helper()
	out, err := c.GetSecretValue(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestSecretLifecycleAndReferences(t *testing.T) {
	e := start(t)
	ctx := context.Background()
	created, err := e.sm.CreateSecret(ctx, &awssm.CreateSecretInput{
		Name: aws.String("app/db"), SecretString: aws.String("hunter2"), Description: aws.String("db password"),
		Tags: []types.Tag{{Key: aws.String("env"), Value: aws.String("dev")}},
	})
	if err != nil {
		t.Fatal(err)
	}
	arn := aws.ToString(created.ARN)
	if !strings.HasPrefix(arn, "arn:aws:secretsmanager:us-east-1:000000000000:secret:app/db-") || len(arn) != len("arn:aws:secretsmanager:us-east-1:000000000000:secret:app/db-")+6 {
		t.Errorf("arn = %s", arn)
	}
	if created.VersionId == nil {
		t.Error("no VersionId for a secret created with a value")
	}
	if _, err := e.sm.CreateSecret(ctx, &awssm.CreateSecretInput{Name: aws.String("app/db"), SecretString: aws.String("other")}); code(err) != "ResourceExistsException" {
		t.Errorf("duplicate name: %v", err)
	}

	partial := strings.TrimSuffix(arn, arn[len(arn)-7:])
	for _, id := range []string{"app/db", arn, partial} {
		if got := value(t, e.sm, &awssm.GetSecretValueInput{SecretId: aws.String(id)}); aws.ToString(got.SecretString) != "hunter2" {
			t.Errorf("GetSecretValue(%s) = %v", id, got)
		}
	}
	if _, err := e.sm.GetSecretValue(ctx, &awssm.GetSecretValueInput{SecretId: aws.String(arn[:len(arn)-1] + "!")}); code(err) != "ResourceNotFoundException" {
		t.Errorf("an ARN with the wrong suffix: %v", err)
	}
	if _, err := e.sm.GetSecretValue(ctx, &awssm.GetSecretValueInput{SecretId: aws.String("app/none")}); code(err) != "ResourceNotFoundException" {
		t.Errorf("missing secret: %v", err)
	}

	d, err := e.sm.DescribeSecret(ctx, &awssm.DescribeSecretInput{SecretId: aws.String("app/db")})
	if err != nil {
		t.Fatal(err)
	}
	if aws.ToString(d.Description) != "db password" || len(d.Tags) != 1 || d.KmsKeyId != nil || d.DeletedDate != nil {
		t.Errorf("describe = %+v", d)
	}
	if stages := d.VersionIdsToStages[aws.ToString(created.VersionId)]; len(stages) != 1 || stages[0] != "AWSCURRENT" {
		t.Errorf("version stages = %v", d.VersionIdsToStages)
	}

	// UpdateSecret with a value is a new AWSCURRENT version.
	up, err := e.sm.UpdateSecret(ctx, &awssm.UpdateSecretInput{SecretId: aws.String("app/db"), SecretString: aws.String("hunter3"), Description: aws.String("changed")})
	if err != nil {
		t.Fatal(err)
	}
	if got := value(t, e.sm, &awssm.GetSecretValueInput{SecretId: aws.String("app/db")}); aws.ToString(got.SecretString) != "hunter3" || aws.ToString(got.VersionId) != aws.ToString(up.VersionId) {
		t.Errorf("after update = %v", got)
	}
	if got := value(t, e.sm, &awssm.GetSecretValueInput{SecretId: aws.String("app/db"), VersionStage: aws.String("AWSPREVIOUS")}); aws.ToString(got.SecretString) != "hunter2" {
		t.Errorf("AWSPREVIOUS = %v", got)
	}
	if got := value(t, e.sm, &awssm.GetSecretValueInput{SecretId: aws.String("app/db"), VersionId: created.VersionId}); aws.ToString(got.SecretString) != "hunter2" {
		t.Errorf("by version id = %v", got)
	}
	if _, err := e.sm.GetSecretValue(ctx, &awssm.GetSecretValueInput{SecretId: aws.String("app/db"), VersionId: aws.String("00000000-0000-0000-0000-000000000000")}); code(err) != "ResourceNotFoundException" {
		t.Errorf("unknown version: %v", err)
	}

	e.sm.TagResource(ctx, &awssm.TagResourceInput{SecretId: aws.String("app/db"), Tags: []types.Tag{{Key: aws.String("team"), Value: aws.String("x")}}})
	e.sm.UntagResource(ctx, &awssm.UntagResourceInput{SecretId: aws.String("app/db"), TagKeys: []string{"env"}})
	d, _ = e.sm.DescribeSecret(ctx, &awssm.DescribeSecretInput{SecretId: aws.String("app/db")})
	if len(d.Tags) != 1 || aws.ToString(d.Tags[0].Key) != "team" || aws.ToString(d.Description) != "changed" {
		t.Errorf("tags/description = %+v", d)
	}
}

func TestBinarySecretsAndNoValue(t *testing.T) {
	e := start(t)
	ctx := context.Background()
	if _, err := e.sm.CreateSecret(ctx, &awssm.CreateSecretInput{Name: aws.String("bin"), SecretBinary: []byte{0, 1, 2, 255}}); err != nil {
		t.Fatal(err)
	}
	got := value(t, e.sm, &awssm.GetSecretValueInput{SecretId: aws.String("bin")})
	if !bytes.Equal(got.SecretBinary, []byte{0, 1, 2, 255}) || got.SecretString != nil {
		t.Errorf("binary secret = %+v", got)
	}
	if _, err := e.sm.CreateSecret(ctx, &awssm.CreateSecretInput{Name: aws.String("empty")}); err != nil {
		t.Fatal(err)
	}
	_, err := e.sm.GetSecretValue(ctx, &awssm.GetSecretValueInput{SecretId: aws.String("empty")})
	if code(err) != "ResourceNotFoundException" || !strings.Contains(err.Error(), "AWSCURRENT") {
		t.Errorf("secret without a value: %v", err)
	}
	if _, err := e.sm.CreateSecret(ctx, &awssm.CreateSecretInput{Name: aws.String("both"), SecretString: aws.String("a"), SecretBinary: []byte("b")}); code(err) != "InvalidRequestException" {
		t.Errorf("both string and binary: %v", err)
	}
	if _, err := e.sm.PutSecretValue(ctx, &awssm.PutSecretValueInput{SecretId: aws.String("empty")}); code(err) != "InvalidRequestException" {
		t.Errorf("put with no value: %v", err)
	}
}

func TestPutSecretValueStagesAndIdempotency(t *testing.T) {
	e := start(t)
	ctx := context.Background()
	e.sm.CreateSecret(ctx, &awssm.CreateSecretInput{Name: aws.String("s"), SecretString: aws.String("v1")})
	tok := "11111111-1111-1111-1111-111111111111"
	p1, err := e.sm.PutSecretValue(ctx, &awssm.PutSecretValueInput{SecretId: aws.String("s"), SecretString: aws.String("v2"), ClientRequestToken: aws.String(tok)})
	if err != nil {
		t.Fatal(err)
	}
	if aws.ToString(p1.VersionId) != tok || len(p1.VersionStages) != 1 || p1.VersionStages[0] != "AWSCURRENT" {
		t.Errorf("put = %+v", p1)
	}
	again, err := e.sm.PutSecretValue(ctx, &awssm.PutSecretValueInput{SecretId: aws.String("s"), SecretString: aws.String("v2"), ClientRequestToken: aws.String(tok)})
	if err != nil || aws.ToString(again.VersionId) != tok {
		t.Errorf("same token, same value: %v", err)
	}
	if _, err := e.sm.PutSecretValue(ctx, &awssm.PutSecretValueInput{SecretId: aws.String("s"), SecretString: aws.String("different"), ClientRequestToken: aws.String(tok)}); code(err) != "ResourceExistsException" {
		t.Errorf("same token, other value: %v", err)
	}

	// A pending version doesn't change AWSCURRENT until its label moves.
	pend, _ := e.sm.PutSecretValue(ctx, &awssm.PutSecretValueInput{SecretId: aws.String("s"), SecretString: aws.String("v3"), VersionStages: []string{"AWSPENDING"}})
	if got := value(t, e.sm, &awssm.GetSecretValueInput{SecretId: aws.String("s")}); aws.ToString(got.SecretString) != "v2" {
		t.Errorf("current while v3 is pending = %v", got)
	}
	if _, err := e.sm.UpdateSecretVersionStage(ctx, &awssm.UpdateSecretVersionStageInput{SecretId: aws.String("s"), VersionStage: aws.String("AWSCURRENT"), MoveToVersionId: pend.VersionId}); code(err) != "InvalidParameterException" {
		t.Errorf("moving AWSCURRENT without RemoveFromVersionId: %v", err)
	}
	if _, err := e.sm.UpdateSecretVersionStage(ctx, &awssm.UpdateSecretVersionStageInput{SecretId: aws.String("s"), VersionStage: aws.String("AWSCURRENT"), MoveToVersionId: pend.VersionId, RemoveFromVersionId: aws.String(tok)}); err != nil {
		t.Fatal(err)
	}
	if got := value(t, e.sm, &awssm.GetSecretValueInput{SecretId: aws.String("s")}); aws.ToString(got.SecretString) != "v3" {
		t.Errorf("current after promote = %v", got)
	}
	if got := value(t, e.sm, &awssm.GetSecretValueInput{SecretId: aws.String("s"), VersionStage: aws.String("AWSPREVIOUS")}); aws.ToString(got.SecretString) != "v2" {
		t.Errorf("previous after promote = %v", got)
	}

	vs, err := e.sm.ListSecretVersionIds(ctx, &awssm.ListSecretVersionIdsInput{SecretId: aws.String("s")})
	if err != nil || len(vs.Versions) != 2 {
		t.Fatalf("versions (deprecated hidden) = %+v, %v", vs, err)
	}
	vs, _ = e.sm.ListSecretVersionIds(ctx, &awssm.ListSecretVersionIdsInput{SecretId: aws.String("s"), IncludeDeprecated: aws.Bool(true)})
	if len(vs.Versions) != 3 {
		t.Errorf("versions with deprecated = %d, want 3", len(vs.Versions))
	}
}

func TestCreateSecretIsIdempotentWithToken(t *testing.T) {
	e := start(t)
	ctx := context.Background()
	tok := "22222222-2222-2222-2222-222222222222"
	a, err := e.sm.CreateSecret(ctx, &awssm.CreateSecretInput{Name: aws.String("i"), SecretString: aws.String("x"), ClientRequestToken: aws.String(tok)})
	if err != nil {
		t.Fatal(err)
	}
	b, err := e.sm.CreateSecret(ctx, &awssm.CreateSecretInput{Name: aws.String("i"), SecretString: aws.String("x"), ClientRequestToken: aws.String(tok)})
	if err != nil || aws.ToString(a.ARN) != aws.ToString(b.ARN) {
		t.Errorf("retry = %v, %v", b, err)
	}
	if _, err := e.sm.CreateSecret(ctx, &awssm.CreateSecretInput{Name: aws.String("i"), SecretString: aws.String("y"), ClientRequestToken: aws.String(tok)}); code(err) != "ResourceExistsException" {
		t.Errorf("same token, other value: %v", err)
	}
}

func TestDeleteRestoreAndPurge(t *testing.T) {
	e := start(t)
	ctx := context.Background()
	e.sm.CreateSecret(ctx, &awssm.CreateSecretInput{Name: aws.String("d"), SecretString: aws.String("v")})

	if _, err := e.sm.DeleteSecret(ctx, &awssm.DeleteSecretInput{SecretId: aws.String("d"), RecoveryWindowInDays: aws.Int64(3)}); code(err) != "InvalidParameterException" {
		t.Errorf("3-day window: %v", err)
	}
	if _, err := e.sm.DeleteSecret(ctx, &awssm.DeleteSecretInput{SecretId: aws.String("d"), RecoveryWindowInDays: aws.Int64(7), ForceDeleteWithoutRecovery: aws.Bool(true)}); code(err) != "InvalidParameterException" {
		t.Errorf("window with force: %v", err)
	}
	del, err := e.sm.DeleteSecret(ctx, &awssm.DeleteSecretInput{SecretId: aws.String("d"), RecoveryWindowInDays: aws.Int64(7)})
	if err != nil {
		t.Fatal(err)
	}
	if want := e.clock.Now().AddDate(0, 0, 7); !del.DeletionDate.Equal(want) {
		t.Errorf("DeletionDate = %v, want %v", del.DeletionDate, want)
	}
	for name, err := range map[string]error{
		"get": func() error {
			_, err := e.sm.GetSecretValue(ctx, &awssm.GetSecretValueInput{SecretId: aws.String("d")})
			return err
		}(),
		"put": func() error {
			_, err := e.sm.PutSecretValue(ctx, &awssm.PutSecretValueInput{SecretId: aws.String("d"), SecretString: aws.String("n")})
			return err
		}(),
		"create": func() error {
			_, err := e.sm.CreateSecret(ctx, &awssm.CreateSecretInput{Name: aws.String("d")})
			return err
		}(),
		"delete again": func() error {
			_, err := e.sm.DeleteSecret(ctx, &awssm.DeleteSecretInput{SecretId: aws.String("d")})
			return err
		}(),
	} {
		if code(err) != "InvalidRequestException" {
			t.Errorf("%s during scheduled deletion: %v, want InvalidRequestException", name, err)
		}
	}
	d, err := e.sm.DescribeSecret(ctx, &awssm.DescribeSecretInput{SecretId: aws.String("d")})
	if err != nil || d.DeletedDate == nil {
		t.Fatalf("describe while deleted = %+v, %v", d, err)
	}
	ls, _ := e.sm.ListSecrets(ctx, &awssm.ListSecretsInput{})
	if len(ls.SecretList) != 0 {
		t.Errorf("deleted secret listed")
	}
	ls, _ = e.sm.ListSecrets(ctx, &awssm.ListSecretsInput{IncludePlannedDeletion: aws.Bool(true)})
	if len(ls.SecretList) != 1 {
		t.Errorf("IncludePlannedDeletion lists %d", len(ls.SecretList))
	}

	if _, err := e.sm.RestoreSecret(ctx, &awssm.RestoreSecretInput{SecretId: aws.String("d")}); err != nil {
		t.Fatal(err)
	}
	if got := value(t, e.sm, &awssm.GetSecretValueInput{SecretId: aws.String("d")}); aws.ToString(got.SecretString) != "v" {
		t.Errorf("restored value = %v", got)
	}

	// Purge on the clock: not before the window ends, gone right after.
	e.sm.DeleteSecret(ctx, &awssm.DeleteSecretInput{SecretId: aws.String("d"), RecoveryWindowInDays: aws.Int64(7)})
	e.clock.Advance(7*24*time.Hour - time.Second)
	e.svc.Tick(ctx)
	if _, err := e.sm.DescribeSecret(ctx, &awssm.DescribeSecretInput{SecretId: aws.String("d")}); err != nil {
		t.Errorf("secret purged a second early: %v", err)
	}
	e.clock.Advance(time.Second)
	e.svc.Tick(ctx)
	if _, err := e.sm.DescribeSecret(ctx, &awssm.DescribeSecretInput{SecretId: aws.String("d")}); code(err) != "ResourceNotFoundException" {
		t.Errorf("secret after its window: %v", err)
	}
	if _, err := e.sm.CreateSecret(ctx, &awssm.CreateSecretInput{Name: aws.String("d"), SecretString: aws.String("again")}); err != nil {
		t.Errorf("re-creating a purged name: %v", err)
	}

	// Force delete is immediate, even for a secret already scheduled.
	e.sm.DeleteSecret(ctx, &awssm.DeleteSecretInput{SecretId: aws.String("d"), RecoveryWindowInDays: aws.Int64(30)})
	if _, err := e.sm.DeleteSecret(ctx, &awssm.DeleteSecretInput{SecretId: aws.String("d"), ForceDeleteWithoutRecovery: aws.Bool(true)}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.sm.DescribeSecret(ctx, &awssm.DescribeSecretInput{SecretId: aws.String("d")}); code(err) != "ResourceNotFoundException" {
		t.Errorf("after force delete: %v", err)
	}
}

func TestKmsKeyIsCheckedAndUsed(t *testing.T) {
	e := start(t)
	ctx := context.Background()
	if _, err := e.sm.CreateSecret(ctx, &awssm.CreateSecretInput{Name: aws.String("k"), KmsKeyId: aws.String("alias/missing"), SecretString: aws.String("v")}); code(err) != "ResourceNotFoundException" {
		t.Errorf("a missing KMS key: %v", err)
	}
	key, err := e.kms.CreateKey(ctx, &awskms.CreateKeyInput{})
	if err != nil {
		t.Fatal(err)
	}
	kid := aws.ToString(key.KeyMetadata.KeyId)
	e.kms.CreateAlias(ctx, &awskms.CreateAliasInput{AliasName: aws.String("alias/s"), TargetKeyId: &kid})

	const plain = "correct horse battery staple"
	if _, err := e.sm.CreateSecret(ctx, &awssm.CreateSecretInput{Name: aws.String("k"), KmsKeyId: aws.String("alias/s"), SecretString: aws.String(plain)}); err != nil {
		t.Fatal(err)
	}
	d, _ := e.sm.DescribeSecret(ctx, &awssm.DescribeSecretInput{SecretId: aws.String("k")})
	if aws.ToString(d.KmsKeyId) != "alias/s" {
		t.Errorf("KmsKeyId = %v, want it back as sent", d.KmsKeyId)
	}
	if got := value(t, e.sm, &awssm.GetSecretValueInput{SecretId: aws.String("k")}); aws.ToString(got.SecretString) != plain {
		t.Errorf("value = %v", got)
	}

	// Disabling the key makes the secret unreadable, as in AWS.
	e.kms.DisableKey(ctx, &awskms.DisableKeyInput{KeyId: &kid})
	if _, err := e.sm.GetSecretValue(ctx, &awssm.GetSecretValueInput{SecretId: aws.String("k")}); code(err) != "DisabledException" {
		t.Errorf("read with a disabled key: %v", err)
	}
	if _, err := e.sm.PutSecretValue(ctx, &awssm.PutSecretValueInput{SecretId: aws.String("k"), SecretString: aws.String("n")}); code(err) != "DisabledException" {
		t.Errorf("write with a disabled key: %v", err)
	}
	e.kms.EnableKey(ctx, &awskms.EnableKeyInput{KeyId: &kid})
	if got := value(t, e.sm, &awssm.GetSecretValueInput{SecretId: aws.String("k")}); aws.ToString(got.SecretString) != plain {
		t.Errorf("value after re-enabling = %v", got)
	}
}

func TestValuesAreNotStoredInTheClear(t *testing.T) {
	e := start(t)
	const plain = "plaintext-marker-7f3a9c"
	if _, err := e.sm.CreateSecret(context.Background(), &awssm.CreateSecretInput{Name: aws.String("clear"), SecretString: aws.String(plain)}); err != nil {
		t.Fatal(err)
	}
	var files int
	filepath.WalkDir(e.st.StateDir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.Contains(p, "accounts") {
			return nil
		}
		files++
		if data, _ := os.ReadFile(p); bytes.Contains(data, []byte(plain)) {
			t.Errorf("%s holds the secret value in the clear", p)
		}
		return nil
	})
	if files == 0 {
		t.Fatal("found no database files to check")
	}
}

func TestListSecretsFiltersAndPages(t *testing.T) {
	e := start(t)
	ctx := context.Background()
	for _, n := range []string{"prod/a", "prod/b", "prod/c", "dev/a"} {
		in := &awssm.CreateSecretInput{Name: aws.String(n), SecretString: aws.String("v")}
		if strings.HasPrefix(n, "prod") {
			in.Tags = []types.Tag{{Key: aws.String("env"), Value: aws.String("prod")}}
		}
		if _, err := e.sm.CreateSecret(ctx, in); err != nil {
			t.Fatal(err)
		}
	}
	var names []string
	var token *string
	pages := 0
	for {
		out, err := e.sm.ListSecrets(ctx, &awssm.ListSecretsInput{
			Filters: []types.Filter{{Key: types.FilterNameStringTypeName, Values: []string{"prod/"}}}, MaxResults: aws.Int32(2), NextToken: token})
		if err != nil {
			t.Fatal(err)
		}
		pages++
		for _, s := range out.SecretList {
			names = append(names, aws.ToString(s.Name))
		}
		if out.NextToken == nil {
			break
		}
		token = out.NextToken
	}
	if strings.Join(names, ",") != "prod/a,prod/b,prod/c" || pages != 2 {
		t.Errorf("names = %v in %d pages", names, pages)
	}
	out, _ := e.sm.ListSecrets(ctx, &awssm.ListSecretsInput{SortOrder: types.SortOrderTypeDesc,
		Filters: []types.Filter{{Key: types.FilterNameStringTypeTagKey, Values: []string{"env"}}}})
	if len(out.SecretList) != 3 || aws.ToString(out.SecretList[0].Name) != "prod/c" {
		t.Errorf("tag-key filter, desc = %+v", out.SecretList)
	}
	if _, err := e.sm.ListSecrets(ctx, &awssm.ListSecretsInput{Filters: []types.Filter{{Key: "bogus", Values: []string{"x"}}}}); code(err) != "InvalidParameterException" {
		t.Errorf("bad filter key: %v", err)
	}
}

func TestBatchGetSecretValue(t *testing.T) {
	e := start(t)
	ctx := context.Background()
	e.sm.CreateSecret(ctx, &awssm.CreateSecretInput{Name: aws.String("b/1"), SecretString: aws.String("one")})
	e.sm.CreateSecret(ctx, &awssm.CreateSecretInput{Name: aws.String("b/2"), SecretString: aws.String("two")})
	out, err := e.sm.BatchGetSecretValue(ctx, &awssm.BatchGetSecretValueInput{SecretIdList: []string{"b/1", "b/2", "b/none"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.SecretValues) != 2 || len(out.Errors) != 1 || aws.ToString(out.Errors[0].SecretId) != "b/none" || aws.ToString(out.Errors[0].ErrorCode) != "ResourceNotFoundException" {
		t.Errorf("batch = %+v", out)
	}
	out, err = e.sm.BatchGetSecretValue(ctx, &awssm.BatchGetSecretValueInput{Filters: []types.Filter{{Key: types.FilterNameStringTypeName, Values: []string{"b/"}}}})
	if err != nil || len(out.SecretValues) != 2 {
		t.Errorf("batch by filter = %+v, %v", out, err)
	}
}

func TestResourcePolicyRotationAndRandomPassword(t *testing.T) {
	e := start(t)
	ctx := context.Background()
	e.sm.CreateSecret(ctx, &awssm.CreateSecretInput{Name: aws.String("p"), SecretString: aws.String("v")})
	policy := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"AWS":"arn:aws:iam::000000000000:root"},"Action":"secretsmanager:GetSecretValue","Resource":"*"}]}`
	gp, _ := e.sm.GetResourcePolicy(ctx, &awssm.GetResourcePolicyInput{SecretId: aws.String("p")})
	if gp.ResourcePolicy != nil {
		t.Errorf("policy before any is set: %v", gp.ResourcePolicy)
	}
	if _, err := e.sm.PutResourcePolicy(ctx, &awssm.PutResourcePolicyInput{SecretId: aws.String("p"), ResourcePolicy: aws.String("{")}); code(err) != "MalformedPolicyDocumentException" {
		t.Errorf("bad policy: %v", err)
	}
	if _, err := e.sm.PutResourcePolicy(ctx, &awssm.PutResourcePolicyInput{SecretId: aws.String("p"), ResourcePolicy: aws.String(policy)}); err != nil {
		t.Fatal(err)
	}
	gp, _ = e.sm.GetResourcePolicy(ctx, &awssm.GetResourcePolicyInput{SecretId: aws.String("p")})
	if aws.ToString(gp.ResourcePolicy) != policy {
		t.Errorf("policy = %v", gp.ResourcePolicy)
	}
	public := `{"Statement":[{"Effect":"Allow","Principal":"*","Action":"*","Resource":"*"}]}`
	if _, err := e.sm.PutResourcePolicy(ctx, &awssm.PutResourcePolicyInput{SecretId: aws.String("p"), ResourcePolicy: aws.String(public), BlockPublicPolicy: aws.Bool(true)}); code(err) != "MalformedPolicyDocumentException" {
		t.Errorf("public policy with BlockPublicPolicy: %v", err)
	}
	v, err := e.sm.ValidateResourcePolicy(ctx, &awssm.ValidateResourcePolicyInput{ResourcePolicy: aws.String(public)})
	if err != nil || v.PolicyValidationPassed || len(v.ValidationErrors) != 1 {
		t.Errorf("validate public = %+v, %v", v, err)
	}
	e.sm.DeleteResourcePolicy(ctx, &awssm.DeleteResourcePolicyInput{SecretId: aws.String("p")})
	gp, _ = e.sm.GetResourcePolicy(ctx, &awssm.GetResourcePolicyInput{SecretId: aws.String("p")})
	if gp.ResourcePolicy != nil {
		t.Error("policy still there after DeleteResourcePolicy")
	}

	if _, err := e.sm.RotateSecret(ctx, &awssm.RotateSecretInput{SecretId: aws.String("p"), RotationLambdaARN: aws.String("arn:aws:lambda:us-east-1:000000000000:function:rotate"),
		RotationRules: &types.RotationRulesType{AutomaticallyAfterDays: aws.Int64(30)}}); err != nil {
		t.Fatal(err)
	}
	d, _ := e.sm.DescribeSecret(ctx, &awssm.DescribeSecretInput{SecretId: aws.String("p")})
	if !aws.ToBool(d.RotationEnabled) || aws.ToInt64(d.RotationRules.AutomaticallyAfterDays) != 30 || d.NextRotationDate == nil || aws.ToString(d.RotationLambdaARN) == "" {
		t.Errorf("rotation = %+v", d)
	}
	e.sm.CancelRotateSecret(ctx, &awssm.CancelRotateSecretInput{SecretId: aws.String("p")})
	d, _ = e.sm.DescribeSecret(ctx, &awssm.DescribeSecretInput{SecretId: aws.String("p")})
	if aws.ToBool(d.RotationEnabled) {
		t.Error("rotation still enabled after CancelRotateSecret")
	}

	pw, err := e.sm.GetRandomPassword(ctx, &awssm.GetRandomPasswordInput{PasswordLength: aws.Int64(24), ExcludePunctuation: aws.Bool(true)})
	if err != nil || len(aws.ToString(pw.RandomPassword)) != 24 {
		t.Errorf("password = %v, %v", pw, err)
	}
}

func TestReplicaRegionsAreRecorded(t *testing.T) {
	e := start(t)
	ctx := context.Background()
	out, err := e.sm.CreateSecret(ctx, &awssm.CreateSecretInput{Name: aws.String("r"), SecretString: aws.String("v"),
		AddReplicaRegions: []types.ReplicaRegionType{{Region: aws.String("eu-west-1")}}})
	if err != nil || len(out.ReplicationStatus) != 1 || aws.ToString(out.ReplicationStatus[0].Region) != "eu-west-1" {
		t.Fatalf("create = %+v, %v", out, err)
	}
	d, _ := e.sm.DescribeSecret(ctx, &awssm.DescribeSecretInput{SecretId: aws.String("r")})
	if len(d.ReplicationStatus) != 1 || d.ReplicationStatus[0].Status != types.StatusTypeInSync {
		t.Errorf("describe replication = %+v", d.ReplicationStatus)
	}
}
