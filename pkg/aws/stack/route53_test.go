package stack_test

import (
	"testing"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
	"github.com/6cclab/stackyard/pkg/aws/route53"
	"github.com/6cclab/stackyard/pkg/aws/stack"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	apigw "github.com/aws/aws-sdk-go-v2/service/apigateway"
	gatewaytypes "github.com/aws/aws-sdk-go-v2/service/apigateway/types"
	sdk "github.com/aws/aws-sdk-go-v2/service/route53"
	"github.com/aws/aws-sdk-go-v2/service/route53/types"
	s3 "github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/miekg/dns"
)

func TestRoute53ResourceAliases(t *testing.T) {
	st, edge, _ := open(t)
	ctx := t.Context()
	cfg := edge.Config()
	buckets := s3.NewFromConfig(cfg, func(o *s3.Options) { o.UsePathStyle = true })
	const bucket = "route53-alias-example"
	if _, err := buckets.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(bucket)}); err != nil {
		t.Fatal(err)
	}
	if _, err := buckets.PutBucketWebsite(ctx, &s3.PutBucketWebsiteInput{
		Bucket: aws.String(bucket), WebsiteConfiguration: &s3types.WebsiteConfiguration{IndexDocument: &s3types.IndexDocument{Suffix: aws.String("index.html")}},
	}); err != nil {
		t.Fatal(err)
	}
	gateway := apigw.NewFromConfig(cfg)
	domain, err := gateway.CreateDomainName(ctx, &apigw.CreateDomainNameInput{
		DomainName: aws.String("custom.example"), EndpointConfiguration: &gatewaytypes.EndpointConfiguration{Types: []gatewaytypes.EndpointType{gatewaytypes.EndpointTypeRegional}},
	})
	if err != nil {
		t.Fatal(err)
	}
	client := sdk.NewFromConfig(cfg)
	z, err := client.CreateHostedZone(ctx, &sdk.CreateHostedZoneInput{Name: aws.String("aliases.example"), CallerReference: aws.String("example")})
	if err != nil {
		t.Fatal(err)
	}
	var changes []types.Change
	for _, target := range []struct{ name, host, id string }{
		{"site", bucket + ".s3-website-us-east-1.amazonaws.com", "Z3AQBSTGFYJSTF"},
		{"gateway", aws.ToString(domain.RegionalDomainName), aws.ToString(domain.RegionalHostedZoneId)},
		{"unknown", "missing.s3-website-us-east-1.amazonaws.com", "Z3AQBSTGFYJSTF"},
	} {
		changes = append(changes, types.Change{Action: types.ChangeActionCreate, ResourceRecordSet: &types.ResourceRecordSet{
			Name: aws.String(target.name + ".aliases.example."), Type: types.RRTypeA,
			AliasTarget: &types.AliasTarget{DNSName: aws.String(target.host), HostedZoneId: aws.String(target.id)},
		}})
	}
	if _, err := client.ChangeResourceRecordSets(ctx, &sdk.ChangeResourceRecordSetsInput{HostedZoneId: z.HostedZone.Id, ChangeBatch: &types.ChangeBatch{Changes: changes}}); err != nil {
		t.Fatal(err)
	}
	server := stack.Get[*route53.Service](st, "route53")
	for _, name := range []string{"site", "gateway", "unknown"} {
		out := server.Answer(new(dns.Msg).SetQuestion(name+".aliases.example.", dns.TypeA))
		if out.Rcode != dns.RcodeSuccess || !out.Authoritative {
			t.Fatalf("%s: %s", name, out)
		}
		if name == "unknown" {
			if len(out.Answer) != 0 {
				t.Fatalf("unknown alias returned data: %s", out)
			}
			continue
		}
		if len(out.Answer) != 1 {
			t.Fatalf("%s: expected address, got %s", name, out)
		}
		a, ok := out.Answer[0].(*dns.A)
		if !ok || a.A.String() != "127.0.0.1" {
			t.Fatalf("%s: expected loopback address, got %s", name, out)
		}
	}
	// The catalog supplies the parent zone's Id under its own identifier.
	body, err := st.Tables["route53"].CallJSON(protocol.WithCaller(ctx, protocol.Caller{Account: "000000000000", Region: "us-east-1"}), "ListResourceRecordSets", []byte(`{"Id":"`+aws.ToString(z.HostedZone.Id)+`"}`))
	if err != nil || !strings.Contains(string(body), "site.aliases.example.") {
		t.Fatalf("console record list: %s, %v", body, err)
	}
}
