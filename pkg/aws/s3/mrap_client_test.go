package s3_test

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	s3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/aws-sdk-go-v2/service/s3control"
	controltypes "github.com/aws/aws-sdk-go-v2/service/s3control/types"
)

const testAccount = "000000000000"

// controlClient is an S3 Control client for the test edge.
func (e *env) controlClient(t *testing.T) *s3control.Client {
	t.Helper()
	cfg := e.st.Config()
	cfg.HTTPClient = e.edgeClient(t)
	return s3control.NewFromConfig(cfg)
}

func TestMultiRegionAccessPoint(t *testing.T) {
	e := start(t)
	ctx := t.Context()
	control := e.controlClient(t)
	e.bucket(t, "mrap-east")
	if _, err := e.c.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String("mrap-west"),
		CreateBucketConfiguration: &types.CreateBucketConfiguration{LocationConstraint: types.BucketLocationConstraintUsWest2}}); err != nil {
		t.Fatal(err)
	}
	e.put(t, "mrap-east", "greeting", "hello from east")
	e.put(t, "mrap-west", "greeting", "hello from west")

	if _, err := control.CreateMultiRegionAccessPoint(ctx, &s3control.CreateMultiRegionAccessPointInput{AccountId: aws.String(testAccount),
		Details: &controltypes.CreateMultiRegionAccessPointInput{Name: aws.String("global"), Regions: []controltypes.Region{{Bucket: aws.String("missing")}}}}); code(err) != "NoSuchBucket" {
		t.Errorf("create with a missing bucket = %v", err)
	}
	created, err := control.CreateMultiRegionAccessPoint(ctx, &s3control.CreateMultiRegionAccessPointInput{AccountId: aws.String(testAccount),
		Details: &controltypes.CreateMultiRegionAccessPointInput{Name: aws.String("global"),
			Regions: []controltypes.Region{{Bucket: aws.String("mrap-east")}, {Bucket: aws.String("mrap-west")}}}})
	if err != nil {
		t.Fatal(err)
	}
	describe := func() controltypes.AsyncOperation {
		t.Helper()
		out, err := control.DescribeMultiRegionAccessPointOperation(ctx, &s3control.DescribeMultiRegionAccessPointOperationInput{
			AccountId: aws.String(testAccount), RequestTokenARN: created.RequestTokenARN})
		if err != nil {
			t.Fatal(err)
		}
		return *out.AsyncOperation
	}
	if op := describe(); aws.ToString(op.RequestStatus) != "IN_PROGRESS" || string(op.Operation) != "CreateMultiRegionAccessPoint" {
		t.Errorf("operation just after create = %+v", op)
	}
	e.clock.Advance(2 * time.Second)
	if op := describe(); aws.ToString(op.RequestStatus) != "SUCCEEDED" {
		t.Errorf("operation after the delay = %+v", op)
	}

	got, err := control.GetMultiRegionAccessPoint(ctx, &s3control.GetMultiRegionAccessPointInput{AccountId: aws.String(testAccount), Name: aws.String("global")})
	if err != nil {
		t.Fatal(err)
	}
	point := got.AccessPoint
	if string(point.Status) != "READY" || len(point.Regions) != 2 || !strings.HasSuffix(aws.ToString(point.Alias), ".mrap") {
		t.Fatalf("access point = %+v", point)
	}
	list, err := control.ListMultiRegionAccessPoints(ctx, &s3control.ListMultiRegionAccessPointsInput{AccountId: aws.String(testAccount)})
	if err != nil || len(list.AccessPoints) != 1 {
		t.Fatalf("list = %+v, %v", list, err)
	}

	policy := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"AWS":"arn:aws:iam::000000000000:root"},"Action":"s3:GetObject","Resource":"arn:aws:s3::000000000000:accesspoint/` + aws.ToString(point.Alias) + `/object/*"}]}`
	if _, err := control.PutMultiRegionAccessPointPolicy(ctx, &s3control.PutMultiRegionAccessPointPolicyInput{AccountId: aws.String(testAccount),
		Details: &controltypes.PutMultiRegionAccessPointPolicyInput{Name: aws.String("global"), Policy: aws.String(policy)}}); err != nil {
		t.Fatal(err)
	}
	stored, err := control.GetMultiRegionAccessPointPolicy(ctx, &s3control.GetMultiRegionAccessPointPolicyInput{AccountId: aws.String(testAccount), Name: aws.String("global")})
	if err != nil || stored.Policy == nil || stored.Policy.Established == nil || aws.ToString(stored.Policy.Established.Policy) != policy {
		t.Fatalf("policy = %+v, %v", stored, err)
	}
	status, err := control.GetMultiRegionAccessPointPolicyStatus(ctx, &s3control.GetMultiRegionAccessPointPolicyStatusInput{AccountId: aws.String(testAccount), Name: aws.String("global")})
	if err != nil || status.Established == nil || status.Established.IsPublic {
		t.Errorf("policy status = %+v, %v", status, err)
	}

	// Requests to the access point, signed with SigV4A by the SDK, reach the
	// first bucket whose traffic dial is above zero.
	arn := "arn:aws:s3::" + testAccount + ":accesspoint/" + aws.ToString(point.Alias)
	cfg := e.st.Config()
	signedV4A := false
	cfg.HTTPClient = countingClient{e.edgeClient(t), func(r *http.Request) {
		signedV4A = signedV4A || strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-ECDSA-P256-SHA256")
	}}
	data := s3.NewFromConfig(cfg)
	read := func() string {
		t.Helper()
		out, err := data.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(arn), Key: aws.String("greeting")})
		if err != nil {
			t.Fatal(err)
		}
		defer out.Body.Close()
		body, _ := io.ReadAll(out.Body)
		return string(body)
	}
	if got := read(); got != "hello from east" {
		t.Errorf("read through the access point = %q", got)
	}
	if !signedV4A {
		t.Error("the SDK didn't sign the access point request with SigV4A")
	}

	routes, err := control.GetMultiRegionAccessPointRoutes(ctx, &s3control.GetMultiRegionAccessPointRoutesInput{AccountId: aws.String(testAccount), Mrap: aws.String(arn)})
	if err != nil || len(routes.Routes) != 2 || aws.ToInt32(routes.Routes[0].TrafficDialPercentage) != 100 {
		t.Fatalf("routes = %+v, %v", routes, err)
	}
	if _, err := control.SubmitMultiRegionAccessPointRoutes(ctx, &s3control.SubmitMultiRegionAccessPointRoutesInput{AccountId: aws.String(testAccount), Mrap: aws.String(arn),
		RouteUpdates: []controltypes.MultiRegionAccessPointRoute{{Region: aws.String("us-east-1"), TrafficDialPercentage: aws.Int32(0)}}}); err != nil {
		t.Fatal(err)
	}
	if got := read(); got != "hello from west" {
		t.Errorf("read with east dialed down = %q", got)
	}
	if _, err := control.SubmitMultiRegionAccessPointRoutes(ctx, &s3control.SubmitMultiRegionAccessPointRoutesInput{AccountId: aws.String(testAccount), Mrap: aws.String(arn),
		RouteUpdates: []controltypes.MultiRegionAccessPointRoute{{Region: aws.String("us-west-2"), TrafficDialPercentage: aws.Int32(0)}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := data.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(arn), Key: aws.String("greeting")}); code(err) != "ServiceUnavailable" {
		t.Errorf("read with every dial at 0 = %v", err)
	}

	deleted, err := control.DeleteMultiRegionAccessPoint(ctx, &s3control.DeleteMultiRegionAccessPointInput{AccountId: aws.String(testAccount),
		Details: &controltypes.DeleteMultiRegionAccessPointInput{Name: aws.String("global")}})
	if err != nil {
		t.Fatal(err)
	}
	e.clock.Advance(2 * time.Second)
	e.svc.Tick(ctx)
	op, err := control.DescribeMultiRegionAccessPointOperation(ctx, &s3control.DescribeMultiRegionAccessPointOperationInput{AccountId: aws.String(testAccount), RequestTokenARN: deleted.RequestTokenARN})
	if err != nil || aws.ToString(op.AsyncOperation.RequestStatus) != "SUCCEEDED" {
		t.Errorf("delete operation = %+v, %v", op, err)
	}
	if _, err := control.GetMultiRegionAccessPoint(ctx, &s3control.GetMultiRegionAccessPointInput{AccountId: aws.String(testAccount), Name: aws.String("global")}); code(err) != "NoSuchMultiRegionAccessPoint" {
		t.Errorf("get after delete = %v", err)
	}
}
