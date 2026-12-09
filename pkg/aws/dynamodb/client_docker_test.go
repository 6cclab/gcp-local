package dynamodb_test

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/aws-sdk-go-v2/service/dynamodbstreams"
	streamtypes "github.com/aws/aws-sdk-go-v2/service/dynamodbstreams/types"
	"github.com/aws/smithy-go"

	"github.com/6cclab/stackyard/pkg/aws/awstest"
	ddb "github.com/6cclab/stackyard/pkg/aws/dynamodb"
	"github.com/6cclab/stackyard/pkg/containers"
)

func code(err error) string {
	var ae smithy.APIError
	if errors.As(err, &ae) {
		return ae.ErrorCode()
	}
	return ""
}

func s(v string) types.AttributeValue { return &types.AttributeValueMemberS{Value: v} }

func n(v string) types.AttributeValue { return &types.AttributeValueMemberN{Value: v} }

// The real DynamoDB Local, through the edge, with the AWS SDK.
func TestDynamoDBLocal(t *testing.T) {
	if os.Getenv("STACKYARD_DOCKER_TESTS") != "1" {
		t.Skip("needs Docker: set STACKYARD_DOCKER_TESTS=1")
	}
	// A backstop: the first run pulls the image.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	st := awstest.New(t)
	open := func() *ddb.Service {
		svc, err := ddb.Open(st.StateDir, ddb.Options{Runtime: &containers.Docker{}})
		if err != nil {
			t.Fatal(err)
		}
		st.Edge.Handle("dynamodb", svc.Handler(), ddb.TargetPrefix, ddb.StreamsPrefix)
		return svc
	}
	svc := open()
	cfg := st.Config()
	cfg.Region = "eu-west-1"
	c := dynamodb.NewFromConfig(cfg)

	created, err := c.CreateTable(ctx, &dynamodb.CreateTableInput{
		TableName:            aws.String("orders"),
		AttributeDefinitions: []types.AttributeDefinition{{AttributeName: aws.String("customer"), AttributeType: types.ScalarAttributeTypeS}, {AttributeName: aws.String("at"), AttributeType: types.ScalarAttributeTypeN}},
		KeySchema:            []types.KeySchemaElement{{AttributeName: aws.String("customer"), KeyType: types.KeyTypeHash}, {AttributeName: aws.String("at"), KeyType: types.KeyTypeRange}},
		BillingMode:          types.BillingModePayPerRequest,
		StreamSpecification:  &types.StreamSpecification{StreamEnabled: aws.Bool(true), StreamViewType: types.StreamViewTypeNewAndOldImages},
		Tags:                 []types.Tag{{Key: aws.String("team"), Value: aws.String("shop")}},
	})
	if err != nil {
		t.Fatal(err)
	}
	arn := aws.ToString(created.TableDescription.TableArn)
	if arn != "arn:aws:dynamodb:eu-west-1:000000000000:table/orders" {
		t.Errorf("table ARN = %s", arn)
	}
	streamArn := aws.ToString(created.TableDescription.LatestStreamArn)
	if !strings.HasPrefix(streamArn, arn+"/stream/") {
		t.Errorf("stream ARN = %s", streamArn)
	}

	for i, cust := range []string{"ana", "ana", "bo"} {
		if _, err := c.PutItem(ctx, &dynamodb.PutItemInput{TableName: aws.String("orders"), Item: map[string]types.AttributeValue{
			"customer": s(cust), "at": n(string(rune('1' + i))), "total": n("10"),
		}}); err != nil {
			t.Fatal(err)
		}
	}
	q, err := c.Query(ctx, &dynamodb.QueryInput{TableName: aws.String("orders"), KeyConditionExpression: aws.String("customer = :c"),
		ExpressionAttributeValues: map[string]types.AttributeValue{":c": s("ana")}})
	if err != nil || q.Count != 2 {
		t.Fatalf("query = %+v, %v", q, err)
	}
	if _, err := c.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: []types.TransactWriteItem{
		{Update: &types.Update{TableName: aws.String("orders"), Key: map[string]types.AttributeValue{"customer": s("bo"), "at": n("3")},
			UpdateExpression: aws.String("SET #t = #t + :d"), ExpressionAttributeNames: map[string]string{"#t": "total"},
			ExpressionAttributeValues: map[string]types.AttributeValue{":d": n("5")}}},
	}}); err != nil {
		t.Fatal(err)
	}

	// Streams: the records come back with the caller's ARNs.
	sc := dynamodbstreams.NewFromConfig(cfg)
	desc, err := sc.DescribeStream(ctx, &dynamodbstreams.DescribeStreamInput{StreamArn: aws.String(streamArn)})
	if err != nil {
		t.Fatal(err)
	}
	if got := aws.ToString(desc.StreamDescription.StreamArn); got != streamArn {
		t.Errorf("described stream = %s", got)
	}
	it, err := sc.GetShardIterator(ctx, &dynamodbstreams.GetShardIteratorInput{StreamArn: aws.String(streamArn),
		ShardId: desc.StreamDescription.Shards[0].ShardId, ShardIteratorType: streamtypes.ShardIteratorTypeTrimHorizon})
	if err != nil {
		t.Fatal(err)
	}
	recs, err := sc.GetRecords(ctx, &dynamodbstreams.GetRecordsInput{ShardIterator: it.ShardIterator})
	if err != nil || len(recs.Records) != 4 { // three inserts and a modify
		t.Fatalf("stream records = %d, %v", len(recs.Records), err)
	}

	// Tags, point-in-time recovery and resource policies are aws-local's.
	tags, err := c.ListTagsOfResource(ctx, &dynamodb.ListTagsOfResourceInput{ResourceArn: aws.String(arn)})
	if err != nil || len(tags.Tags) != 1 || aws.ToString(tags.Tags[0].Value) != "shop" {
		t.Errorf("tags = %+v, %v", tags, err)
	}
	if _, err := c.UpdateContinuousBackups(ctx, &dynamodb.UpdateContinuousBackupsInput{TableName: aws.String("orders"),
		PointInTimeRecoverySpecification: &types.PointInTimeRecoverySpecification{PointInTimeRecoveryEnabled: aws.Bool(true)}}); err != nil {
		t.Fatal(err)
	}
	backups, err := c.DescribeContinuousBackups(ctx, &dynamodb.DescribeContinuousBackupsInput{TableName: aws.String("orders")})
	if err != nil || backups.ContinuousBackupsDescription.PointInTimeRecoveryDescription.PointInTimeRecoveryStatus != types.PointInTimeRecoveryStatusEnabled {
		t.Errorf("backups = %+v, %v", backups, err)
	}
	if _, err := c.DescribeContinuousBackups(ctx, &dynamodb.DescribeContinuousBackupsInput{TableName: aws.String("missing")}); code(err) != "TableNotFoundException" {
		t.Errorf("backups of a missing table: %v", err)
	}
	if _, err := c.GetResourcePolicy(ctx, &dynamodb.GetResourcePolicyInput{ResourceArn: aws.String(arn)}); code(err) != "PolicyNotFoundException" {
		t.Errorf("missing policy: %v", err)
	}

	// Another account, and another region, see none of this account's tables.
	other := st.ConfigAs("111111111111", "x", "")
	other.Region = "eu-west-1"
	if l, err := dynamodb.NewFromConfig(other).ListTables(ctx, &dynamodb.ListTablesInput{}); err != nil || len(l.TableNames) != 0 {
		t.Errorf("another account's tables = %v, %v", l, err)
	}
	if l, err := dynamodb.NewFromConfig(st.Config()).ListTables(ctx, &dynamodb.ListTablesInput{}); err != nil || len(l.TableNames) != 0 {
		t.Errorf("another region's tables = %v, %v", l, err)
	}

	// The data survives a restart.
	if err := svc.Close(); err != nil {
		t.Fatal(err)
	}
	svc = open()
	defer svc.Close()
	got, err := c.GetItem(ctx, &dynamodb.GetItemInput{TableName: aws.String("orders"), Key: map[string]types.AttributeValue{"customer": s("bo"), "at": n("3")}})
	if err != nil {
		t.Fatal(err)
	}
	if total, _ := got.Item["total"].(*types.AttributeValueMemberN); total == nil || total.Value != "15" {
		t.Errorf("after restart, total = %v", got.Item["total"])
	}

	if _, err := c.DeleteTable(ctx, &dynamodb.DeleteTableInput{TableName: aws.String("orders")}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ListTagsOfResource(ctx, &dynamodb.ListTagsOfResourceInput{ResourceArn: aws.String(arn)}); code(err) != "ResourceNotFoundException" {
		t.Errorf("tags of a deleted table: %v", err)
	}
}
