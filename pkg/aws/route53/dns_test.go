package route53

import (
	"context"
	"net/netip"
	"slices"
	"testing"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
)

type metricRecorder struct{ metrics []awslocal.Metric }

func (r *metricRecorder) EmitMetrics(_ context.Context, _, _ string, metrics ...awslocal.Metric) error {
	r.metrics = append(r.metrics, metrics...)
	return nil
}

func TestSelectRecords(t *testing.T) {
	weighted := []ResourceRecordSet{
		{SetIdentifier: "a", Weight: new(int64(1))},
		{SetIdentifier: "b", Weight: new(int64(3))},
		{SetIdentifier: "c", Weight: new(int64(0))},
	}
	failover := []ResourceRecordSet{{SetIdentifier: "a", Failover: "PRIMARY"}, {SetIdentifier: "b", Failover: "SECONDARY"}}
	multi := []ResourceRecordSet{{SetIdentifier: "a", MultiValueAnswer: true}, {SetIdentifier: "b", MultiValueAnswer: true}, {SetIdentifier: "c", MultiValueAnswer: true}}
	for _, tc := range []struct {
		name      string
		records   []ResourceRecordSet
		unhealthy []string
		draw      int64
		want      []string
	}{
		{"simple", []ResourceRecordSet{{SetIdentifier: "a"}}, nil, 0, []string{"a"}},
		{"weighted first", weighted, nil, 0, []string{"a"}},
		{"weighted boundary", weighted, nil, 1, []string{"b"}},
		{"weighted zero fallback", weighted, []string{"a", "b"}, 0, []string{"c"}},
		{"healthy primary", failover, nil, 0, []string{"a"}},
		{"failover", failover, []string{"a"}, 0, []string{"b"}},
		{"both unhealthy", failover, []string{"a", "b"}, 0, []string{"a"}},
		{"latency", []ResourceRecordSet{{SetIdentifier: "a", Region: "us-east-1"}, {SetIdentifier: "b", Region: "us-west-2"}}, nil, 0, []string{"b"}},
		{"geo default", []ResourceRecordSet{{SetIdentifier: "a", GeoLocation: &GeoLocation{CountryCode: "US"}}, {SetIdentifier: "b", GeoLocation: &GeoLocation{CountryCode: "*"}}}, nil, 0, []string{"b"}},
		{"geo no default", []ResourceRecordSet{{SetIdentifier: "a", GeoLocation: &GeoLocation{CountryCode: "US"}}}, nil, 0, nil},
		{"multivalue", multi, []string{"b"}, 0, []string{"a", "c"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := selectRecords(tc.records, "us-west-2", func(r ResourceRecordSet) bool { return !slices.Contains(tc.unhealthy, r.SetIdentifier) }, func(n int64) int64 {
				if tc.draw >= n {
					t.Fatalf("draw %d outside [0,%d)", tc.draw, n)
				}
				return tc.draw
			})
			var ids []string
			for _, r := range got {
				ids = append(ids, r.SetIdentifier)
			}
			if !slices.Equal(ids, tc.want) {
				t.Fatalf("selected %v, want %v", ids, tc.want)
			}
		})
	}
}

func TestProbeAddressScope(t *testing.T) {
	for _, tc := range []struct {
		address string
		allowed bool
	}{
		{"127.0.0.1", true}, {"::1", true}, {"10.2.3.4", true}, {"fd00::1", true}, {"::ffff:192.168.1.1", true},
		{"169.254.169.254", false}, {"0.0.0.0", false}, {"203.0.113.1", false}, {"::ffff:8.8.8.8", false},
	} {
		if allowedProbeIP(netip.MustParseAddr(tc.address)) != tc.allowed {
			t.Errorf("unexpected address decision for %s", tc.address)
		}
	}
}
