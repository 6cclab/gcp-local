package providers

import (
	"context"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

func init() {
	registry = map[string]Provider{
		"AWS::CertificateManager::Certificate": acmCertificate(),
		"AWS::IAM::Role":                       iamPrincipal("Role"),
		"AWS::IAM::Policy":                     iamPolicy(),
		"AWS::IAM::ManagedPolicy":              managedPolicy(),
		"AWS::IAM::User":                       iamPrincipal("User"),
		"AWS::IAM::Group":                      iamPrincipal("Group"),
		"AWS::IAM::InstanceProfile":            iamPrincipal("InstanceProfile"),
		"AWS::IAM::AccessKey":                  accessKey(),
		"AWS::S3::Bucket":                      bucket(),
		"AWS::S3::BucketPolicy":                bucketPolicy(),
		"AWS::SQS::Queue":                      queue(),
		"AWS::SQS::QueuePolicy":                messagingPolicy("sqs", "Queues"),
		"AWS::SNS::Topic":                      topic(),
		"AWS::SNS::Subscription":               subscription(),
		"AWS::SNS::TopicPolicy":                messagingPolicy("sns", "Topics"),
		"AWS::DynamoDB::Table":                 dynamoTable(),
		"AWS::Lambda::Function":                function(),
		"AWS::Lambda::Version":                 lambdaVersion(),
		"AWS::Lambda::Alias":                   lambdaAlias(),
		"AWS::Lambda::Permission":              lambdaPermission(),
		"AWS::Lambda::EventSourceMapping":      lambdaMapping(),
		"AWS::Lambda::LayerVersion":            lambdaLayer(),
		"AWS::Lambda::Url":                     lambdaURL(),
		"AWS::Logs::LogGroup":                  logGroup(),
		"AWS::Logs::LogStream":                 logStream(),
		"AWS::Logs::SubscriptionFilter":        logFilter("Subscription"),
		"AWS::Logs::MetricFilter":              logFilter("Metric"),
		"AWS::Events::Rule":                    eventRule(),
		"AWS::Events::EventBus":                eventBus(),
		"AWS::Scheduler::Schedule":             schedulerSchedule(),
		"AWS::Scheduler::ScheduleGroup":        schedulerGroup(),
		"AWS::KMS::Key":                        kmsKey(),
		"AWS::KMS::Alias":                      kmsAlias(),
		"AWS::SecretsManager::Secret":          secret(),
		"AWS::SSM::Parameter":                  parameter(),
		"AWS::Kinesis::Stream":                 stream(),
		"AWS::KinesisFirehose::DeliveryStream": deliveryStream(),
		"AWS::StepFunctions::StateMachine":     stateMachine(),
		"AWS::StepFunctions::Activity":         activity(),
		"AWS::ECR::Repository":                 repository(),
		"AWS::CloudWatch::AnomalyDetector":     anomalyDetector(),
		"AWS::CloudWatch::Alarm":               alarm(false),
		"AWS::CloudWatch::CompositeAlarm":      alarm(true),
		"AWS::CloudWatch::Dashboard":           dashboard(),
		"AWS::SES::EmailIdentity":              sesIdentity(),
		"AWS::SES::ConfigurationSet":           sesConfiguration(),
		"AWS::SES::Template":                   sesTemplate(),

		"AWS::Cognito::UserPool":                   userPool(),
		"AWS::Cognito::UserPoolClient":             userPoolClient(),
		"AWS::Cognito::UserPoolDomain":             userPoolDomain(),
		"AWS::Cognito::UserPoolGroup":              userPoolGroup(),
		"AWS::Cognito::UserPoolResourceServer":     userPoolResourceServer(),
		"AWS::Cognito::IdentityPool":               identityPool(),
		"AWS::Cognito::IdentityPoolRoleAttachment": identityPoolRoleAttachment(),
		"AWS::ApiGateway::RestApi":                 restAPI(),
		"AWS::ApiGateway::Resource":                apiResource(),
		"AWS::ApiGateway::Method":                  apiMethod(),
		"AWS::ApiGateway::Deployment":              apiDeployment(),
		"AWS::ApiGateway::Stage":                   apiStage(),
		"AWS::ApiGateway::Authorizer":              apiAuthorizer(),
		"AWS::ApiGateway::ApiKey":                  apiKey(),
		"AWS::ApiGateway::UsagePlan":               apiUsagePlan(),
		"AWS::ApiGateway::UsagePlanKey":            apiUsagePlanKey(),
		"AWS::ApiGateway::Model":                   apiModel(),
		"AWS::ApiGateway::RequestValidator":        apiRequestValidator(),
		"AWS::ApiGateway::GatewayResponse":         apiGatewayResponse(),
		"AWS::ApiGatewayV2::Api":                   apiV2API(),
		"AWS::ApiGatewayV2::Route":                 apiV2Route(),
		"AWS::ApiGatewayV2::Integration":           apiV2Integration(),
		"AWS::ApiGatewayV2::Stage":                 apiV2Stage(),
		"AWS::ApiGatewayV2::Deployment":            apiV2Deployment(),
		"AWS::ApiGatewayV2::Authorizer":            apiV2Authorizer(),
		"AWS::ApiGatewayV2::IntegrationResponse":   apiV2IntegrationResponse(),
		"AWS::ApiGatewayV2::RouteResponse":         apiV2RouteResponse(),
		"AWS::ApiGatewayV2::DomainName":            apiV2DomainName(),
		"AWS::ApiGatewayV2::ApiMapping":            apiV2Mapping(),
	}
}

func kmsAlias() Provider {
	p := operation{service: "kms", create: "CreateAlias", update: "UpdateAlias", remove: "DeleteAlias", name: "AliasName", fields: "TargetKeyId",
		result: func(ctx context.Context, name string, _, _ Object) State {
			return state(name, name, Object{"Arn": arn(ctx, "kms", name)})
		},
	}.provider()
	p.Read = func(ctx context.Context, c Client, s State, _ Object) (Object, error) {
		in := Object{}
		for {
			out, err := c.Call(ctx, "kms", "ListAliases", in)
			if err != nil {
				return nil, err
			}
			aliases, _ := out["Aliases"].([]any)
			for _, item := range aliases {
				if alias, ok := item.(Object); ok && alias["AliasName"] == s.Name {
					return alias, nil
				}
			}
			if out["Truncated"] != true {
				break
			}
			in["Marker"] = out["NextMarker"]
		}
		return nil, protocol.NotFound("NotFoundException", "Alias %s does not exist", s.Name)
	}
	return p
}

func eventBus() Provider {
	return operation{service: "events", create: "CreateEventBus", read: "DescribeEventBus", update: "UpdateEventBus", remove: "DeleteEventBus", name: "Name", fields: "Description EventSourceName KmsKeyIdentifier DeadLetterConfig LogConfig Tags",
		result: func(_ context.Context, name string, _ Object, out Object) State {
			return state(name, name, Object{"Arn": out["EventBusArn"], "Name": name, "Policy": out["Policy"]})
		},
	}.provider()
}
