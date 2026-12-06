package stack_test

import (
	"fmt"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	sd "github.com/aws/aws-sdk-go-v2/service/servicediscovery"
)

// With IAM enforced, Cloud Map actions are checked against the namespace or
// service ARN a request names.
func TestCloudMapIAMEnforcement(t *testing.T) {
	e := openIAM(t, "enforce", nil)
	ctx := t.Context()
	admin := sd.NewFromConfig(e.edge.Config(), func(o *sd.Options) { o.HTTPSignerV4 = e.signer })
	namespace := func(name string) (id, arn string) {
		op := mustOK[*sd.CreateHttpNamespaceOutput](t)(admin.CreateHttpNamespace(ctx, &sd.CreateHttpNamespaceInput{Name: aws.String(name)}))
		id = mustOK[*sd.GetOperationOutput](t)(admin.GetOperation(ctx, &sd.GetOperationInput{OperationId: op.OperationId})).Operation.Targets["NAMESPACE"]
		return id, "arn:aws:servicediscovery:us-east-1:000000000000:namespace/" + id
	}
	mine, mineARN := namespace("mine")
	other, otherARN := namespace("other")

	principal, cfg := e.user(t, fmt.Sprintf(`{"Statement":[
		{"Effect":"Allow","Action":["servicediscovery:GetNamespace","servicediscovery:CreateService"],"Resource":%q},
		{"Effect":"Allow","Action":"servicediscovery:CreateService","Resource":"arn:aws:servicediscovery:us-east-1:000000000000:service/*"},
		{"Effect":"Allow","Action":"servicediscovery:ListNamespaces","Resource":"*"}]}`, mineARN))
	user := sd.NewFromConfig(cfg, func(o *sd.Options) { o.HTTPSignerV4 = e.signer })

	mustOK[*sd.ListNamespacesOutput](t)(user.ListNamespaces(ctx, &sd.ListNamespacesInput{}))
	mustOK[*sd.GetNamespaceOutput](t)(user.GetNamespace(ctx, &sd.GetNamespaceInput{Id: aws.String(mine)}))
	_, err := user.GetNamespace(ctx, &sd.GetNamespaceInput{Id: aws.String(other)})
	wantAPI(t, err, "AccessDeniedException", denied(principal, "servicediscovery:GetNamespace", otherARN, "identity"))
	_, err = user.CreateHttpNamespace(ctx, &sd.CreateHttpNamespaceInput{Name: aws.String("third")})
	wantAPI(t, err, "AccessDeniedException", denied(principal, "servicediscovery:CreateHttpNamespace", "*", "identity"))

	// CreateService needs the namespace it names and a service to be made.
	mustOK[*sd.CreateServiceOutput](t)(user.CreateService(ctx, &sd.CreateServiceInput{Name: aws.String("web"), NamespaceId: aws.String(mine)}))
	_, err = user.CreateService(ctx, &sd.CreateServiceInput{Name: aws.String("web"), NamespaceId: aws.String(other)})
	wantAPI(t, err, "AccessDeniedException", "")
}
