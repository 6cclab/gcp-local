package stack_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	cidentity "github.com/aws/aws-sdk-go-v2/service/cognitoidentity"
	itypes "github.com/aws/aws-sdk-go-v2/service/cognitoidentity/types"
	cidp "github.com/aws/aws-sdk-go-v2/service/cognitoidentityprovider"
	"github.com/aws/aws-sdk-go-v2/service/cognitoidentityprovider/types"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
)

// A user pool token becomes identity pool credentials that work for S3, with
// every piece wired by the stack: Cognito, STS, the edge and the outbox.
func TestCognitoIdentityCredentialsReachS3(t *testing.T) {
	st, edge, _ := open(t)
	ctx := context.Background()
	cfg := edge.Config()
	idp, ident := cidp.NewFromConfig(cfg), cidentity.NewFromConfig(cfg)

	pool, err := idp.CreateUserPool(ctx, &cidp.CreateUserPoolInput{PoolName: aws.String("app"),
		AutoVerifiedAttributes: []types.VerifiedAttributeType{types.VerifiedAttributeTypeEmail}})
	if err != nil {
		t.Fatal(err)
	}
	poolID := aws.ToString(pool.UserPool.Id)
	client, err := idp.CreateUserPoolClient(ctx, &cidp.CreateUserPoolClientInput{UserPoolId: aws.String(poolID), ClientName: aws.String("web"),
		ExplicitAuthFlows: []types.ExplicitAuthFlowsType{"ALLOW_USER_PASSWORD_AUTH", "ALLOW_REFRESH_TOKEN_AUTH"}})
	if err != nil {
		t.Fatal(err)
	}
	clientID := client.UserPoolClient.ClientId
	if _, err := idp.SignUp(ctx, &cidp.SignUpInput{ClientId: clientID, Username: aws.String("a@example.test"), Password: aws.String("Passw0rd!"),
		UserAttributes: []types.AttributeType{{Name: aws.String("email"), Value: aws.String("a@example.test")}}}); err != nil {
		t.Fatal(err)
	}
	// The code is in the outbox every service shares.
	var code string
	for _, box := range st.Outboxes() {
		msgs, err := box.Messages(ctx, awslocal.DefaultAccount, awslocal.DefaultRegion, awslocal.MessageFilter{Service: "cognito", To: "a@example.test"})
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range msgs {
			code = m.Attributes["Code"]
		}
	}
	if code == "" {
		t.Fatal("the confirmation code isn't in the stack's outboxes")
	}
	if _, err := idp.ConfirmSignUp(ctx, &cidp.ConfirmSignUpInput{ClientId: clientID, Username: aws.String("a@example.test"), ConfirmationCode: aws.String(code)}); err != nil {
		t.Fatal(err)
	}
	auth, err := idp.InitiateAuth(ctx, &cidp.InitiateAuthInput{ClientId: clientID, AuthFlow: types.AuthFlowTypeUserPasswordAuth,
		AuthParameters: map[string]string{"USERNAME": "a@example.test", "PASSWORD": "Passw0rd!"}})
	if err != nil {
		t.Fatal(err)
	}
	res, err := http.Get(edge.URL + "/" + poolID + "/.well-known/jwks.json")
	if err != nil || res.StatusCode != 200 {
		t.Fatalf("JWKS through the stack's edge: %v %v", res, err)
	}
	res.Body.Close()

	provider := "cognito-idp." + awslocal.DefaultRegion + ".amazonaws.com/" + poolID
	ip, err := ident.CreateIdentityPool(ctx, &cidentity.CreateIdentityPoolInput{IdentityPoolName: aws.String("app"),
		CognitoIdentityProviders: []itypes.CognitoIdentityProvider{{ProviderName: aws.String(provider), ClientId: clientID}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ident.SetIdentityPoolRoles(ctx, &cidentity.SetIdentityPoolRolesInput{IdentityPoolId: ip.IdentityPoolId,
		Roles: map[string]string{"authenticated": "arn:aws:iam::000000000000:role/member"}}); err != nil {
		t.Fatal(err)
	}
	logins := map[string]string{provider: aws.ToString(auth.AuthenticationResult.IdToken)}
	id, err := ident.GetId(ctx, &cidentity.GetIdInput{IdentityPoolId: ip.IdentityPoolId, Logins: logins})
	if err != nil {
		t.Fatal(err)
	}
	creds, err := ident.GetCredentialsForIdentity(ctx, &cidentity.GetCredentialsForIdentityInput{IdentityId: id.IdentityId, Logins: logins})
	if err != nil {
		t.Fatal(err)
	}
	s3c := awss3.NewFromConfig(edge.ConfigAs(aws.ToString(creds.Credentials.AccessKeyId), aws.ToString(creds.Credentials.SecretKey), aws.ToString(creds.Credentials.SessionToken)),
		func(o *awss3.Options) { o.UsePathStyle = true })
	if _, err := s3c.CreateBucket(ctx, &awss3.CreateBucketInput{Bucket: aws.String("members-only")}); err != nil {
		t.Fatalf("CreateBucket with identity pool credentials: %v", err)
	}
	list, err := s3c.ListBuckets(ctx, &awss3.ListBucketsInput{})
	if err != nil || len(list.Buckets) != 1 || aws.ToString(list.Buckets[0].Name) != "members-only" {
		t.Fatalf("ListBuckets = %+v, %v", list, err)
	}
}
