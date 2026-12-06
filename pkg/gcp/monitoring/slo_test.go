package monitoring

import (
	"testing"

	"cloud.google.com/go/monitoring/apiv3/v2/monitoringpb"
	"google.golang.org/genproto/googleapis/api/distribution"
)

// A distribution cut counts buckets inside the range as good. Open-ended
// buckets and bucketless distributions fall back to the mean, which here is
// outside the range.
func TestDistributionUnits(t *testing.T) {
	r := &monitoringpb.Range{Min: 0, Max: 200}
	explicit := &distribution.Distribution_BucketOptions{Options: &distribution.Distribution_BucketOptions_ExplicitBuckets{
		ExplicitBuckets: &distribution.Distribution_BucketOptions_Explicit{Bounds: []float64{100, 200}}}}
	cases := []struct {
		name        string
		d           *distribution.Distribution
		good, total float64
	}{
		{"buckets: (-inf,100) by mean, [100,200) good, [200,inf) bad", &distribution.Distribution{Count: 9, Mean: 500, BucketOptions: explicit, BucketCounts: []int64{2, 3, 4}}, 3, 9},
		{"no buckets, mean outside", &distribution.Distribution{Count: 7, Mean: 500}, 0, 7},
		{"no buckets, mean inside", &distribution.Distribution{Count: 7, Mean: 50}, 7, 7},
	}
	for _, c := range cases {
		got := distributionUnits(c.d, r)
		if got.good != c.good || got.total != c.total {
			t.Errorf("%s: got %+v, want good %v of %v", c.name, got, c.good, c.total)
		}
	}
}
