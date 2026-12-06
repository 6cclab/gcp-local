package stack_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ecr"
	ecrtypes "github.com/aws/aws-sdk-go-v2/service/ecr/types"
	"github.com/aws/aws-sdk-go-v2/service/firehose"
	fhtypes "github.com/aws/aws-sdk-go-v2/service/firehose/types"
	"github.com/aws/aws-sdk-go-v2/service/kinesis"
	ktypes "github.com/aws/aws-sdk-go-v2/service/kinesis/types"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/static"
	media "github.com/google/go-containerregistry/pkg/v1/types"
)

func (e iamTest) kinesis(cfg aws.Config) *kinesis.Client {
	return kinesis.NewFromConfig(cfg, func(o *kinesis.Options) { o.HTTPSignerV4 = e.signer })
}

func (e iamTest) firehose(cfg aws.Config) *firehose.Client {
	return firehose.NewFromConfig(cfg, func(o *firehose.Options) { o.HTTPSignerV4 = e.signer })
}

func (e iamTest) ecr(cfg aws.Config) *ecr.Client {
	return ecr.NewFromConfig(cfg, func(o *ecr.Options) { o.HTTPSignerV4 = e.signer })
}

func TestKinesisResourcePolicyLetsAnotherAccountRead(t *testing.T) {
	ctx := t.Context()
	e := openIAM(t, "enforce", nil)
	owner := e.kinesis(e.edge.Config())
	other := e.kinesis(e.edge.ConfigAs("111111111111", "test", ""))
	mustOK[*kinesis.CreateStreamOutput](t)(owner.CreateStream(ctx, &kinesis.CreateStreamInput{StreamName: aws.String("shared"), ShardCount: aws.Int32(1)}))
	summary := mustOK[*kinesis.DescribeStreamSummaryOutput](t)(owner.DescribeStreamSummary(ctx, &kinesis.DescribeStreamSummaryInput{StreamName: aws.String("shared")}))
	arn := summary.StreamDescriptionSummary.StreamARN
	put := mustOK[*kinesis.PutRecordOutput](t)(owner.PutRecord(ctx, &kinesis.PutRecordInput{StreamName: aws.String("shared"), PartitionKey: aws.String("k"), Data: []byte("hello")}))

	iterator := func() (*kinesis.GetShardIteratorOutput, error) {
		return other.GetShardIterator(ctx, &kinesis.GetShardIteratorInput{StreamARN: arn, ShardId: put.ShardId, ShardIteratorType: ktypes.ShardIteratorTypeTrimHorizon})
	}
	_, err := iterator()
	wantAPI(t, err, "AccessDeniedException", "")

	policy := func(actions ...string) string {
		quoted := make([]string, len(actions))
		for i, a := range actions {
			quoted[i] = fmt.Sprintf("%q", a)
		}
		return fmt.Sprintf(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"AWS":"arn:aws:iam::111111111111:root"},"Action":[%s],"Resource":%q}]}`,
			strings.Join(quoted, ","), aws.ToString(arn))
	}
	mustOK[*kinesis.PutResourcePolicyOutput](t)(owner.PutResourcePolicy(ctx, &kinesis.PutResourcePolicyInput{ResourceARN: arn, Policy: aws.String(policy("kinesis:GetShardIterator"))}))
	it := mustOK[*kinesis.GetShardIteratorOutput](t)(iterator())

	// GetRecords carries only the iterator; it is checked against the stream's policy.
	_, err = other.GetRecords(ctx, &kinesis.GetRecordsInput{ShardIterator: it.ShardIterator})
	wantAPI(t, err, "AccessDeniedException", "")
	mustOK[*kinesis.PutResourcePolicyOutput](t)(owner.PutResourcePolicy(ctx, &kinesis.PutResourcePolicyInput{ResourceARN: arn, Policy: aws.String(policy("kinesis:GetShardIterator", "kinesis:GetRecords"))}))
	got := mustOK[*kinesis.GetRecordsOutput](t)(other.GetRecords(ctx, &kinesis.GetRecordsInput{ShardIterator: it.ShardIterator}))
	if len(got.Records) != 1 || string(got.Records[0].Data) != "hello" {
		t.Fatalf("records = %+v", got.Records)
	}

	// The policy names no write action, and the stream's policy is the owner's.
	_, err = other.PutRecord(ctx, &kinesis.PutRecordInput{StreamARN: arn, PartitionKey: aws.String("k"), Data: []byte("nope")})
	wantAPI(t, err, "AccessDeniedException", "")
	_, err = other.GetShardIterator(ctx, &kinesis.GetShardIteratorInput{StreamARN: arn, ShardId: put.ShardId, ShardIteratorType: ktypes.ShardIteratorTypeLatest})
	if err != nil {
		t.Errorf("another iterator the policy allows: %v", err)
	}
}

func TestKinesisEncryptionNeedsKeyPermissions(t *testing.T) {
	ctx := t.Context()
	e := openIAM(t, "enforce", nil)
	root := e.edge.Config()
	keys := e.kms(root)
	key := mustOK[*kms.CreateKeyOutput](t)(keys.CreateKey(ctx, &kms.CreateKeyInput{})).KeyMetadata
	streams := e.kinesis(root)
	mustOK[*kinesis.CreateStreamOutput](t)(streams.CreateStream(ctx, &kinesis.CreateStreamInput{StreamName: aws.String("secure"), ShardCount: aws.Int32(1)}))
	mustOK[*kinesis.StartStreamEncryptionOutput](t)(streams.StartStreamEncryption(ctx, &kinesis.StartStreamEncryptionInput{
		StreamName: aws.String("secure"), EncryptionType: ktypes.EncryptionTypeKms, KeyId: key.KeyId}))

	// A producer with kms:GenerateDataKey but not kms:Decrypt can write, not read.
	arn, user := e.user(t, `{"Statement":[{"Effect":"Allow","Action":"kinesis:*","Resource":"*"},{"Effect":"Allow","Action":"kms:GenerateDataKey","Resource":"*"}]}`)
	producer := e.kinesis(user)
	put, err := producer.PutRecord(ctx, &kinesis.PutRecordInput{StreamName: aws.String("secure"), PartitionKey: aws.String("k"), Data: []byte("secret")})
	if err != nil || put.EncryptionType != ktypes.EncryptionTypeKms {
		t.Fatalf("put with kms:GenerateDataKey: %+v, %v", put, err)
	}
	it := mustOK[*kinesis.GetShardIteratorOutput](t)(producer.GetShardIterator(ctx, &kinesis.GetShardIteratorInput{StreamName: aws.String("secure"), ShardId: put.ShardId, ShardIteratorType: ktypes.ShardIteratorTypeTrimHorizon}))
	_, err = producer.GetRecords(ctx, &kinesis.GetRecordsInput{ShardIterator: it.ShardIterator})
	wantAPI(t, err, "KMSAccessDeniedException", denied(arn, "kms:Decrypt", aws.ToString(key.Arn), "identity"))

	// The administrator reads, then disables the key: puts and reads fail as AWS does.
	got := mustOK[*kinesis.GetRecordsOutput](t)(streams.GetRecords(ctx, &kinesis.GetRecordsInput{ShardIterator: it.ShardIterator}))
	if len(got.Records) != 1 {
		t.Fatalf("records = %+v", got.Records)
	}
	mustOK[*kms.DisableKeyOutput](t)(keys.DisableKey(ctx, &kms.DisableKeyInput{KeyId: key.KeyId}))
	_, err = streams.PutRecord(ctx, &kinesis.PutRecordInput{StreamName: aws.String("secure"), PartitionKey: aws.String("k"), Data: []byte("refused")})
	wantAPI(t, err, "KMSDisabledException", "")
}

func TestFirehoseEncryptionNeedsAGrantAndAnEnabledKey(t *testing.T) {
	ctx := t.Context()
	e := openIAM(t, "enforce", nil)
	root := e.edge.Config()
	keys := e.kms(root)
	key := mustOK[*kms.CreateKeyOutput](t)(keys.CreateKey(ctx, &kms.CreateKeyInput{})).KeyMetadata
	streams := e.firehose(root)
	mustOK[*firehose.CreateDeliveryStreamOutput](t)(streams.CreateDeliveryStream(ctx, &firehose.CreateDeliveryStreamInput{
		DeliveryStreamName: aws.String("events"),
		ExtendedS3DestinationConfiguration: &fhtypes.ExtendedS3DestinationConfiguration{
			BucketARN: aws.String("arn:aws:s3:::archive"), RoleARN: aws.String("arn:aws:iam::000000000000:role/firehose"),
		},
	}))
	start := func(c *firehose.Client) error {
		_, err := c.StartDeliveryStreamEncryption(ctx, &firehose.StartDeliveryStreamEncryptionInput{DeliveryStreamName: aws.String("events"),
			DeliveryStreamEncryptionConfigurationInput: &fhtypes.DeliveryStreamEncryptionConfigurationInput{KeyType: fhtypes.KeyTypeCustomerManagedCmk, KeyARN: key.Arn}})
		return err
	}
	status := func() fhtypes.DeliveryStreamEncryptionConfiguration {
		out := mustOK[*firehose.DescribeDeliveryStreamOutput](t)(streams.DescribeDeliveryStream(ctx, &firehose.DescribeDeliveryStreamInput{DeliveryStreamName: aws.String("events")}))
		return *out.DeliveryStreamDescription.DeliveryStreamEncryptionConfiguration
	}

	// The caller must be allowed to create the grant Firehose uses.
	arn, user := e.user(t, `{"Statement":{"Effect":"Allow","Action":"firehose:*","Resource":"*"}}`)
	wantAPI(t, start(e.firehose(user)), "AccessDeniedException", denied(arn, "kms:CreateGrant", aws.ToString(key.Arn), "identity"))
	if err := start(streams); err != nil {
		t.Fatal(err)
	}
	e.clock.Advance(time.Second)
	e.stack.Tick(ctx)
	if s := status(); s.Status != fhtypes.DeliveryStreamEncryptionStatusEnabled {
		t.Fatalf("status = %+v", s)
	}

	// A disabled key fails enabling.
	mustOK[*kms.DisableKeyOutput](t)(keys.DisableKey(ctx, &kms.DisableKeyInput{KeyId: key.KeyId}))
	if err := start(streams); err != nil {
		t.Fatal(err)
	}
	e.clock.Advance(time.Second)
	e.stack.Tick(ctx)
	if s := status(); s.Status != fhtypes.DeliveryStreamEncryptionStatusEnablingFailed || s.FailureDescription == nil || s.FailureDescription.Type != fhtypes.DeliveryStreamFailureTypeDisabledKmsKey {
		t.Fatalf("status with a disabled key = %+v", s)
	}
}

func TestECRReplicationToAnotherAccountNeedsARegistryPolicy(t *testing.T) {
	ctx := t.Context()
	e := openIAM(t, "enforce", nil)
	source := e.ecr(e.edge.Config())
	otherConfig := e.edge.ConfigAs("111111111111", "test", "")
	otherConfig.Region = "eu-west-1"
	destination := e.ecr(otherConfig)

	mustOK[*ecr.CreateRepositoryOutput](t)(source.CreateRepository(ctx, &ecr.CreateRepositoryInput{RepositoryName: aws.String("team/app")}))
	mustOK[*ecr.PutReplicationConfigurationOutput](t)(source.PutReplicationConfiguration(ctx, &ecr.PutReplicationConfigurationInput{ReplicationConfiguration: &ecrtypes.ReplicationConfiguration{
		Rules: []ecrtypes.ReplicationRule{{Destinations: []ecrtypes.ReplicationDestination{{Region: aws.String("eu-west-1"), RegistryId: aws.String("111111111111")}}}},
	}}))
	e.clock.Advance(time.Minute)
	layer, err := mutate.AppendLayers(empty.Image, static.NewLayer([]byte("layer"), media.DockerLayer))
	if err != nil {
		t.Fatal(err)
	}
	ref, err := name.ParseReference(strings.TrimPrefix(e.edge.URL, "http://")+"/000000000000/us-east-1/team/app:v1", name.Insecure)
	if err != nil {
		t.Fatal(err)
	}
	if err := remote.Write(ref, layer, remote.WithContext(ctx)); err != nil {
		t.Fatal(err)
	}

	// Without a registry policy in the destination, nothing is copied.
	e.stack.Tick(ctx)
	_, err = destination.DescribeRepositories(ctx, &ecr.DescribeRepositoriesInput{RepositoryNames: []string{"team/app"}})
	wantAPI(t, err, "RepositoryNotFoundException", "")

	policy := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"AWS":"arn:aws:iam::000000000000:root"},"Action":["ecr:ReplicateImage","ecr:CreateRepository"],"Resource":"arn:aws:ecr:eu-west-1:111111111111:repository/*"}]}`
	mustOK[*ecr.PutRegistryPolicyOutput](t)(destination.PutRegistryPolicy(ctx, &ecr.PutRegistryPolicyInput{PolicyText: aws.String(policy)}))
	e.stack.Tick(ctx)
	images := mustOK[*ecr.DescribeImagesOutput](t)(destination.DescribeImages(ctx, &ecr.DescribeImagesInput{RepositoryName: aws.String("team/app")}))
	if len(images.ImageDetails) != 1 || images.ImageDetails[0].ImageTags[0] != "v1" {
		t.Fatalf("replicated images = %+v", images.ImageDetails)
	}
}
