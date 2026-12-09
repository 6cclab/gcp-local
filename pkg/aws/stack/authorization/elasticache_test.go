package authorization

import (
	"slices"
	"testing"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

func TestElastiCacheResources(t *testing.T) {
	caller := protocol.Caller{Account: "000000000000", Region: "us-east-1"}
	const prefix = "arn:aws:elasticache:us-east-1:000000000000:"
	checks := []struct {
		action string
		input  map[string]any
		want   []string
	}{
		{"CreateReplicationGroup", map[string]any{"ReplicationGroupId": "example", "PrimaryClusterId": "primary", "UserGroupIds": []string{"access"}},
			[]string{prefix + "cluster:primary", prefix + "replicationgroup:example", prefix + "usergroup:access"}},
		{"CopySnapshot", map[string]any{"SourceSnapshotName": "source", "TargetSnapshotName": "copy"},
			[]string{prefix + "snapshot:copy", prefix + "snapshot:source"}},
		{"AddTagsToResource", map[string]any{"ResourceName": prefix + "cluster:example"},
			[]string{prefix + "cluster:example"}},
	}
	for _, tt := range checks {
		action, ok := Action("elasticache", tt.action)
		if !ok {
			t.Fatalf("no action for %s", tt.action)
		}
		if got := Resources(action, caller, tt.input); !slices.Equal(got, tt.want) {
			t.Errorf("%s resources = %v, want %v", action, got, tt.want)
		}
	}
}
