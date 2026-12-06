package iamcheck

import (
	"testing"

	"cloud.google.com/go/redis/apiv1/redispb"
	"cloud.google.com/go/secretmanager/apiv1/secretmanagerpb"
	"google.golang.org/protobuf/proto"
)

// Admin activity covers mutations of every guarded API, those with derived
// permissions too, and leaves reads out.
func TestAdminActivity(t *testing.T) {
	for _, tc := range []struct {
		method string
		in     proto.Message
		ok     bool
	}{
		{"google.cloud.secretmanager.v1.SecretManagerService.CreateSecret", &secretmanagerpb.CreateSecretRequest{Parent: "projects/p"}, true},
		{"google.cloud.redis.v1.CloudRedis.CreateInstance", &redispb.CreateInstanceRequest{Parent: "projects/p/locations/l"}, true},
		{"google.cloud.redis.v1.CloudRedis.GetInstance", &redispb.GetInstanceRequest{Name: "projects/p/locations/l/instances/i"}, false},
	} {
		if _, _, ok := AdminActivity(tc.method, tc.in, nil); ok != tc.ok {
			t.Errorf("%s: got %v, want %v", tc.method, ok, tc.ok)
		}
	}
}
