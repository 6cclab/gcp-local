package main

import (
	"slices"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/route53"
)

func init() {
	awsExamples = append(awsExamples, awsExample{
		dir: "cloudmap", resources: 8,
		imports: []importCheck{
			{"aws_service_discovery_http_namespace.apps", "output:namespace_id", []string{`"apps"`, "Services found through the Cloud Map API"}},
			{"aws_service_discovery_service.orders", "output:service_id", []string{`"orders"`, `"HTTP"`}},
			{"aws_service_discovery_instance.orders", "output:instance_import_id", []string{"orders-1", "AWS_INSTANCE_PORT"}},
		},
		check: func(t *testing.T, inst *instance, tf func(...string) string) {
			// The private namespace's hosted zone holds its instance's records.
			zone := strings.TrimSpace(tf("output", "-raw", "private_zone_id"))
			client := route53.NewFromConfig(aws.Config{Region: "us-east-1", BaseEndpoint: aws.String(inst.url),
				Credentials: credentials.NewStaticCredentialsProvider("test", "test", "")})
			records, err := client.ListResourceRecordSets(t.Context(), &route53.ListResourceRecordSetsInput{HostedZoneId: &zone})
			if err != nil {
				t.Fatal(err)
			}
			var found []string
			for _, r := range records.ResourceRecordSets {
				if r.Type == "A" || r.Type == "SRV" {
					found = append(found, aws.ToString(r.Name)+" "+string(r.Type))
				}
			}
			slices.Sort(found)
			if want := []string{"web-1.web.internal.example. A", "web.internal.example. A", "web.internal.example. SRV"}; !slices.Equal(found, want) {
				t.Errorf("the private zone's records = %v, want %v", found, want)
			}
		},
	})
}
