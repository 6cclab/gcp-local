package s3_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	s3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3control"
	controltypes "github.com/aws/aws-sdk-go-v2/service/s3control/types"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
)

// fakeLambda stands in for the Lambda service: it takes the synchronous
// invocations S3 makes.
type fakeLambda struct {
	mu     sync.Mutex
	events [][]byte
	handle func(ctx context.Context, arn string, event []byte) ([]byte, error)
}

func (f *fakeLambda) Receive(context.Context, string, awslocal.Message) error { return nil }

func (f *fakeLambda) InvokeTarget(ctx context.Context, arn string, payload []byte) ([]byte, error) {
	f.mu.Lock()
	f.events = append(f.events, payload)
	f.mu.Unlock()
	return f.handle(ctx, arn, payload)
}

func (f *fakeLambda) seen() [][]byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([][]byte(nil), f.events...)
}

const upperFunction = "arn:aws:lambda:us-east-1:000000000000:function:upper"

func TestObjectLambdaTransformsAGet(t *testing.T) {
	e := start(t)
	ctx := t.Context()
	control := e.controlClient(t)
	edge := e.edgeClient(t)
	cfg := e.st.Config()
	cfg.HTTPClient = edge
	data := s3.NewFromConfig(cfg)

	// The function does what a real one does: reads the object through the
	// presigned URL, transforms it, and answers with WriteGetObjectResponse.
	lambda := &fakeLambda{}
	lambda.handle = func(ctx context.Context, arn string, payload []byte) ([]byte, error) {
		var event struct {
			GetObjectContext struct{ InputS3Url, OutputRoute, OutputToken string }
			Configuration    struct{ Payload string }
		}
		if err := json.Unmarshal(payload, &event); err != nil {
			return nil, err
		}
		res, err := edge.Get(event.GetObjectContext.InputS3Url)
		if err != nil {
			return nil, err
		}
		defer res.Body.Close()
		if res.StatusCode != 200 {
			body, _ := io.ReadAll(res.Body)
			return nil, &netError{res.Status + " " + string(body)}
		}
		body, _ := io.ReadAll(res.Body)
		_, err = data.WriteGetObjectResponse(ctx, &s3.WriteGetObjectResponseInput{
			RequestRoute: aws.String(event.GetObjectContext.OutputRoute), RequestToken: aws.String(event.GetObjectContext.OutputToken),
			Body:        strings.NewReader(strings.ToUpper(string(body)) + event.Configuration.Payload),
			ContentType: aws.String("text/shouting"), Metadata: map[string]string{"transformed": "yes"},
		})
		return []byte(`{}`), err
	}
	e.targets.Register("lambda", lambda)

	e.bucket(t, "docs")
	e.put(t, "docs", "greeting", "hello world")
	if _, err := control.CreateAccessPoint(ctx, &s3control.CreateAccessPointInput{AccountId: aws.String(testAccount), Name: aws.String("docs-ap"), Bucket: aws.String("docs")}); err != nil {
		t.Fatal(err)
	}
	supporting := "arn:aws:s3:us-east-1:" + testAccount + ":accesspoint/docs-ap"
	configuration := &controltypes.ObjectLambdaConfiguration{
		SupportingAccessPoint: aws.String(supporting),
		TransformationConfigurations: []controltypes.ObjectLambdaTransformationConfiguration{{
			Actions: []controltypes.ObjectLambdaTransformationConfigurationAction{controltypes.ObjectLambdaTransformationConfigurationActionGetObject},
			ContentTransformation: &controltypes.ObjectLambdaContentTransformationMemberAwsLambda{Value: controltypes.AwsLambdaTransformation{
				FunctionArn: aws.String(upperFunction), FunctionPayload: aws.String("!")}},
		}},
	}
	if _, err := control.CreateAccessPointForObjectLambda(ctx, &s3control.CreateAccessPointForObjectLambdaInput{
		AccountId: aws.String(testAccount), Name: aws.String("shout"), Configuration: configuration}); err != nil {
		t.Fatal(err)
	}
	if _, err := control.CreateAccessPointForObjectLambda(ctx, &s3control.CreateAccessPointForObjectLambdaInput{
		AccountId: aws.String(testAccount), Name: aws.String("shout"), Configuration: configuration}); code(err) != "AccessPointAlreadyOwnedByYou" {
		t.Errorf("second create = %v", err)
	}
	got, err := control.GetAccessPointForObjectLambda(ctx, &s3control.GetAccessPointForObjectLambdaInput{AccountId: aws.String(testAccount), Name: aws.String("shout")})
	if err != nil || aws.ToString(got.Name) != "shout" || got.Alias == nil || !strings.HasSuffix(aws.ToString(got.Alias.Value), "--ol-s3") {
		t.Fatalf("access point = %+v, %v", got, err)
	}
	stored, err := control.GetAccessPointConfigurationForObjectLambda(ctx, &s3control.GetAccessPointConfigurationForObjectLambdaInput{AccountId: aws.String(testAccount), Name: aws.String("shout")})
	if err != nil || aws.ToString(stored.Configuration.SupportingAccessPoint) != supporting || len(stored.Configuration.TransformationConfigurations) != 1 {
		t.Fatalf("configuration = %+v, %v", stored, err)
	}
	list, err := control.ListAccessPointsForObjectLambda(ctx, &s3control.ListAccessPointsForObjectLambdaInput{AccountId: aws.String(testAccount)})
	if err != nil || len(list.ObjectLambdaAccessPointList) != 1 {
		t.Fatalf("list = %+v, %v", list, err)
	}

	olap := "arn:aws:s3-object-lambda:us-east-1:" + testAccount + ":accesspoint/shout"
	out, err := data.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(olap), Key: aws.String("greeting")})
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(out.Body)
	out.Body.Close()
	if string(body) != "HELLO WORLD!" || aws.ToString(out.ContentType) != "text/shouting" || out.Metadata["transformed"] != "yes" {
		t.Errorf("transformed GET = %q, %v, %v", body, aws.ToString(out.ContentType), out.Metadata)
	}
	var event struct {
		GetObjectContext struct{ InputS3Url, OutputRoute, OutputToken string }
		Configuration    struct{ AccessPointArn, SupportingAccessPointArn string }
		UserRequest      struct{ URL string }
		UserIdentity     struct{ AccountId string }
		ProtocolVersion  string
	}
	events := lambda.seen()
	if len(events) != 1 || json.Unmarshal(events[0], &event) != nil {
		t.Fatalf("function events = %q", events)
	}
	if event.GetObjectContext.OutputRoute == "" || event.GetObjectContext.OutputToken == "" || !strings.Contains(event.GetObjectContext.InputS3Url, "X-Amz-Signature=") ||
		event.Configuration.AccessPointArn != olap || event.Configuration.SupportingAccessPointArn != supporting ||
		!strings.HasSuffix(event.UserRequest.URL, "/greeting?x-id=GetObject") || event.UserIdentity.AccountId != testAccount || event.ProtocolVersion != "1.00" {
		t.Errorf("event = %+v", event)
	}
	// The function's presigned URL goes through the supporting access point.
	if res, err := edge.Get(event.GetObjectContext.InputS3Url); err != nil || res.StatusCode != http.StatusOK {
		t.Errorf("presigned URL = %v, %v", res, err)
	}
	if _, err := data.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(olap), Key: aws.String("greeting")}); err != nil {
		t.Errorf("second GET: %v", err)
	}
	if _, err := data.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(olap), Key: aws.String("greeting")}); err == nil {
		t.Error("HEAD has no transformation configured and should fail")
	}

	// A function that returns without answering leaves the caller an error.
	lambda.handle = func(context.Context, string, []byte) ([]byte, error) { return []byte(`{}`), nil }
	if _, err := data.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(olap), Key: aws.String("greeting")}); err == nil {
		t.Error("a function that never calls WriteGetObjectResponse should fail the GET")
	}

	if _, err := control.DeleteAccessPointForObjectLambda(ctx, &s3control.DeleteAccessPointForObjectLambdaInput{AccountId: aws.String(testAccount), Name: aws.String("shout")}); err != nil {
		t.Fatal(err)
	}
	if _, err := data.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(olap), Key: aws.String("greeting")}); err == nil {
		t.Error("GET after the access point is deleted should fail")
	}
}

type netError struct{ message string }

func (e *netError) Error() string { return e.message }
