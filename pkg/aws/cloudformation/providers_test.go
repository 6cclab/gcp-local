package cloudformation_test

import (
	"archive/zip"
	"bytes"
	"io"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	cfn "github.com/aws/aws-sdk-go-v2/service/cloudformation"
	cfntypes "github.com/aws/aws-sdk-go-v2/service/cloudformation/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

func TestAdditionalProviders(t *testing.T) {
	f := setup(t, nil)
	ctx := t.Context()
	s3api := s3.NewFromConfig(f.cfg, func(o *s3.Options) { o.UsePathStyle = true })
	bucket := aws.String("fixture-artifacts")
	checked[*s3.CreateBucketOutput](t)(s3api.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: bucket}))
	var buf bytes.Buffer
	archive := zip.NewWriter(&buf)
	member := checked[io.Writer](t)(archive.Create("python/module.py"))
	if _, err := member.Write([]byte("value = 7\n")); err != nil {
		t.Fatal(err)
	}
	if err := archive.Close(); err != nil {
		t.Fatal(err)
	}
	checked[*s3.PutObjectOutput](t)(s3api.PutObject(ctx, &s3.PutObjectInput{Bucket: bucket, Key: aws.String("layer.zip"), Body: bytes.NewReader(buf.Bytes())}))
	const body = `
Resources:
  Role:
    Type: AWS::IAM::Role
    Properties:
      AssumeRolePolicyDocument:
        Version: '2012-10-17'
        Statement:
          - {Effect: Allow, Principal: {Service: lambda.amazonaws.com}, Action: sts:AssumeRole}
  Group: {Type: 'AWS::IAM::Group'}
  User:
    Type: AWS::IAM::User
    Properties: {Groups: [!Ref Group]}
  Profile:
    Type: AWS::IAM::InstanceProfile
    Properties: {Roles: [!Ref Role]}
  Key:
    Type: AWS::IAM::AccessKey
    Properties: {UserName: !Ref User}
  Policy:
    Type: AWS::IAM::Policy
    Properties:
      PolicyName: extra-policy
      Users: [!Ref User]
      PolicyDocument:
        Version: '2012-10-17'
        Statement: [{Effect: Allow, Action: 'sqs:*', Resource: '*'}]
  Managed:
    Type: AWS::IAM::ManagedPolicy
    Properties:
      Groups: [!Ref Group]
      PolicyDocument:
        Version: '2012-10-17'
        Statement: [{Effect: Allow, Action: 'sqs:*', Resource: '*'}]
  Bucket: {Type: 'AWS::S3::Bucket'}
  BucketPolicy:
    Type: AWS::S3::BucketPolicy
    Properties:
      Bucket: !Ref Bucket
      PolicyDocument:
        Version: '2012-10-17'
        Statement:
          - {Effect: Allow, Principal: '*', Action: s3:GetObject, Resource: !Sub '${Bucket.Arn}/*'}
  Queue: {Type: 'AWS::SQS::Queue'}
  QueuePolicy:
    Type: AWS::SQS::QueuePolicy
    Properties:
      Queues: [!Ref Queue]
      PolicyDocument:
        Version: '2012-10-17'
        Statement: [{Effect: Allow, Principal: '*', Action: 'sqs:SendMessage', Resource: !GetAtt Queue.Arn}]
  Topic: {Type: 'AWS::SNS::Topic'}
  TopicPolicy:
    Type: AWS::SNS::TopicPolicy
    Properties:
      Topics: [!Ref Topic]
      PolicyDocument:
        Version: '2012-10-17'
        Statement: [{Effect: Allow, Principal: '*', Action: 'sns:Publish', Resource: !Ref Topic}]
  Layer:
    Type: AWS::Lambda::LayerVersion
    Properties:
      Content: {S3Bucket: fixture-artifacts, S3Key: layer.zip}
  Function:
    Type: AWS::Lambda::Function
    Properties:
      Runtime: python3.13
      Handler: index.handler
      Role: !GetAtt Role.Arn
      Layers: [!Ref Layer]
      Code: {ZipFile: 'def handler(event, context): return event'}
  Version:
    Type: AWS::Lambda::Version
    Properties: {FunctionName: !Ref Function}
  Alias:
    Type: AWS::Lambda::Alias
    Properties: {FunctionName: !Ref Function, FunctionVersion: !GetAtt Version.Version, Name: live}
  Permission:
    Type: AWS::Lambda::Permission
    Properties: {FunctionName: !Ref Alias, Action: 'lambda:InvokeFunction', Principal: sns.amazonaws.com, SourceArn: !Ref Topic}
  Url:
    Type: AWS::Lambda::Url
    Properties: {TargetFunctionArn: !GetAtt Function.Arn, AuthType: NONE}
  Mapping:
    Type: AWS::Lambda::EventSourceMapping
    Properties: {FunctionName: !Ref Function, EventSourceArn: !GetAtt Queue.Arn, Enabled: false}
  LogGroup: {Type: 'AWS::Logs::LogGroup'}
  LogStream:
    Type: AWS::Logs::LogStream
    Properties: {LogGroupName: !Ref LogGroup}
  MetricFilter:
    Type: AWS::Logs::MetricFilter
    Properties:
      LogGroupName: !Ref LogGroup
      FilterPattern: Error
      MetricTransformations:
        - {MetricNamespace: Test, MetricName: Errors, MetricValue: '1'}
  SubscriptionFilter:
    Type: AWS::Logs::SubscriptionFilter
    Properties:
      LogGroupName: !Ref LogGroup
      FilterPattern: Error
      DestinationArn: !GetAtt Function.Arn
  Rule:
    Type: AWS::Events::Rule
    Properties:
      ScheduleExpression: 'rate(5 minutes)'
      Targets: [{Id: target, Arn: !GetAtt Queue.Arn}]
  KmsKey: {Type: 'AWS::KMS::Key'}
  KmsAlias:
    Type: AWS::KMS::Alias
    Properties: {AliasName: alias/example, TargetKeyId: !Ref KmsKey}
  Firehose:
    Type: AWS::KinesisFirehose::DeliveryStream
    Properties:
      ExtendedS3DestinationConfiguration: {BucketARN: !GetAtt Bucket.Arn, RoleARN: !GetAtt Role.Arn}
  StateMachine:
    Type: AWS::StepFunctions::StateMachine
    Properties:
      RoleArn: !GetAtt Role.Arn
      Definition:
        StartAt: Result
        States:
          Result: {Type: Pass, Result: '${Target}', End: true}
      DefinitionSubstitutions: {Target: !Ref Queue}
  Alarm:
    Type: AWS::CloudWatch::Alarm
    Properties:
      Namespace: Test
      MetricName: Errors
      Statistic: Sum
      Period: 60
      EvaluationPeriods: 1
      Threshold: 1
      ComparisonOperator: GreaterThanOrEqualToThreshold
  Composite:
    Type: AWS::CloudWatch::CompositeAlarm
    Properties:
      AlarmRule: !Sub 'ALARM("${Alarm}")'
  Dashboard:
    Type: AWS::CloudWatch::Dashboard
    Properties: {DashboardBody: '{"widgets":[]}'}
  Config: {Type: 'AWS::SES::ConfigurationSet'}
  Identity:
    Type: AWS::SES::EmailIdentity
    Properties:
      EmailIdentity: example.test
      ConfigurationSetAttributes: {ConfigurationSetName: !Ref Config}
  Template:
    Type: AWS::SES::Template
    Properties:
      Template: {TemplateName: welcome, SubjectPart: Welcome, TextPart: Thanks}
`
	id := f.create(t, "additional", body, cfntypes.CapabilityCapabilityIam)
	f.describe(t, id, "CREATE_COMPLETE")
	checked[*cfn.DeleteStackOutput](t)(f.client.DeleteStack(ctx, &cfn.DeleteStackInput{StackName: aws.String(id)}))
	f.describe(t, id, "DELETE_COMPLETE")
}
