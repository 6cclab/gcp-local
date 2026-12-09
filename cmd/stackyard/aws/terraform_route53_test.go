package aws

import (
	"net"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/6cclab/stackyard/pkg/local"

	"github.com/miekg/dns"
)

func init() {
	awsExamples = append(awsExamples, awsExample{
		dir: "route53", resources: 11,
		imports: []importCheck{
			{"aws_route53_zone.example", "output:zone_id", []string{"Local Route 53 example"}},
			{"aws_route53_record.www", "output:www_import_id", []string{"192.0.2.10"}},
			{"aws_route53_health_check.primary", "output:health_check_id", []string{"127.0.0.1"}},
		},
		check: checkRoute53DNS,
	})
}

func checkRoute53DNS(t *testing.T, inst *instance, _ func(...string) string) {
	t.Helper()
	state, err := local.ReadRunState(filepath.Join(inst.home, "aws-local.pid"))
	if err != nil || state == nil {
		t.Fatalf("read Route 53 listener: %v", err)
	}
	_, port, err := net.SplitHostPort(strings.TrimPrefix(state.URL(dnsName), "udp://"))
	if err != nil {
		t.Fatal(err)
	}
	client := &dns.Client{Timeout: time.Second}
	for _, tc := range []struct {
		name string
		typ  uint16
		want string
	}{
		{"www", dns.TypeA, "192.0.2.10"},
		{"redirect", dns.TypeA, "192.0.2.10"},
		{"", dns.TypeTXT, `"local-route53"`},
		{"", dns.TypeMX, "10 mail.route53.example."},
		{"weighted", dns.TypeA, "192.0.2.20"},
		{"failover", dns.TypeA, "192.0.2.30"},
		{"alias", dns.TypeA, "192.0.2.10"},
	} {
		name := "route53.example."
		if tc.name != "" {
			name = tc.name + "." + name
		}
		query := new(dns.Msg).SetQuestion(name, tc.typ)
		answer, _, err := client.Exchange(query, net.JoinHostPort("127.0.0.1", port))
		if err != nil {
			t.Fatal(err)
		}
		if answer.Rcode != dns.RcodeSuccess || !slices.ContainsFunc(answer.Answer, func(rr dns.RR) bool {
			return rr.Header().Rrtype == tc.typ && strings.HasSuffix(rr.String(), "\t"+tc.want)
		}) {
			t.Errorf("%s %s: want %s, got %s", name, dns.TypeToString[tc.typ], tc.want, answer)
		}
	}
}
