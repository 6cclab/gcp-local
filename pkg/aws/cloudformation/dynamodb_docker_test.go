package cloudformation_test

import (
	"os"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	cfn "github.com/aws/aws-sdk-go-v2/service/cloudformation"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"

	"github.com/6cclab/stackyard/pkg/containers"
)

func TestDynamoDBProvider(t *testing.T) {
	if os.Getenv("STACKYARD_DOCKER_TESTS") != "1" {
		t.Skip("needs Docker: set STACKYARD_DOCKER_TESTS=1")
	}
	f := setup(t, &containers.Docker{})
	ctx := t.Context()
	id := f.create(t, "dynamo", `
Resources:
  Table:
    Type: AWS::DynamoDB::Table
    Properties:
      BillingMode: PAY_PER_REQUEST
      AttributeDefinitions:
        - {AttributeName: pk, AttributeType: S}
        - {AttributeName: other, AttributeType: S}
      KeySchema: [{AttributeName: pk, KeyType: HASH}]
      GlobalSecondaryIndexes:
        - IndexName: alternate
          KeySchema: [{AttributeName: other, KeyType: HASH}]
          Projection: {ProjectionType: ALL}
      StreamSpecification: {StreamViewType: NEW_AND_OLD_IMAGES}
      TimeToLiveSpecification: {AttributeName: expires, Enabled: true}
Outputs:
  Stream: {Value: !GetAtt Table.StreamArn}
`)
	created := f.describe(t, id, "CREATE_COMPLETE")
	name := aws.String(f.resources(t, id)["Table"])
	ddb := dynamodb.NewFromConfig(f.cfg)
	table := checked[*dynamodb.DescribeTableOutput](t)(ddb.DescribeTable(ctx, &dynamodb.DescribeTableInput{TableName: name}))
	if len(table.Table.GlobalSecondaryIndexes) != 1 || aws.ToString(table.Table.LatestStreamArn) != outputValue(t, created, "Stream") {
		t.Fatalf("table = %+v", table.Table)
	}
	ttl := checked[*dynamodb.DescribeTimeToLiveOutput](t)(ddb.DescribeTimeToLive(ctx, &dynamodb.DescribeTimeToLiveInput{TableName: name}))
	if aws.ToString(ttl.TimeToLiveDescription.AttributeName) != "expires" {
		t.Fatalf("TTL = %+v", ttl.TimeToLiveDescription)
	}
	checked[*cfn.DeleteStackOutput](t)(f.client.DeleteStack(ctx, &cfn.DeleteStackInput{StackName: aws.String(id)}))
	f.describe(t, id, "DELETE_COMPLETE")
}
