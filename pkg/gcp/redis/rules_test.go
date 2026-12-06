package redis

import (
	"net/netip"
	"reflect"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/redis/apiv1/redispb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var testNow = time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)

var testName = instanceName{"my-project", "europe-west1", "cache"}

func TestParseInstanceName(t *testing.T) {
	good := "projects/my-project/locations/europe-west1/instances/cache"
	n, err := parseInstanceName(good)
	if err != nil || n != testName || n.String() != good {
		t.Fatalf("got %+v, %v", n, err)
	}
	for _, bad := range []string{
		"", "projects/my-project/locations/europe-west1/instances", "projects/my-project/locations/europe-west1/clusters/cache",
		"projects/x/locations/europe-west1/instances/cache", "projects/my-project/locations/Europe/instances/cache",
		"projects/my-project/locations/-/instances/cache",
		"projects/my-project/locations/europe-west1/instances/Cache", "projects/my-project/locations/europe-west1/instances/cache-",
		"projects/my-project/locations/europe-west1/instances/1cache",
		"projects/my-project/locations/europe-west1/instances/" + strings.Repeat("a", 41),
	} {
		if _, err := parseInstanceName(bad); status.Code(err) != codes.InvalidArgument {
			t.Errorf("%q: %v", bad, err)
		}
	}
	if _, err := parseInstanceName("projects/my-project/locations/europe-west1/instances/" + strings.Repeat("a", 40)); err != nil {
		t.Errorf("40 characters: %v", err)
	}
	if _, _, err := parseLocation("projects/my-project/locations/-"); err != nil {
		t.Errorf("the - location lists every region: %v", err)
	}
}

func prepared(t *testing.T, in *redispb.Instance) *redispb.Instance {
	t.Helper()
	if err := prepare(testName, in, nil, testNow); err != nil {
		t.Fatal(err)
	}
	return in
}

func TestPrepareDefaultsBasic(t *testing.T) {
	got := prepared(t, &redispb.Instance{MemorySizeGb: 2})
	checks := map[string]bool{
		"tier BASIC":                  got.Tier == redispb.Instance_BASIC,
		"version REDIS_7_2":           got.RedisVersion == "REDIS_7_2",
		"DIRECT_PEERING":              got.ConnectMode == redispb.Instance_DIRECT_PEERING,
		"TLS off":                     got.TransitEncryptionMode == redispb.Instance_DISABLED,
		"read replicas off":           got.ReadReplicasMode == redispb.Instance_READ_REPLICAS_DISABLED,
		"no replicas":                 got.ReplicaCount == 0,
		"zone a":                      got.LocationId == "europe-west1-a" && got.CurrentLocationId == "europe-west1-a",
		"no alternative zone":         got.AlternativeLocationId == "",
		"default network":             got.AuthorizedNetwork == "projects/my-project/global/networks/default",
		"persistence disabled":        got.PersistenceConfig.GetPersistenceMode() == redispb.PersistenceConfig_DISABLED,
		"one node":                    len(got.Nodes) == 1 && got.Nodes[0].Id == "node-0" && got.Nodes[0].Zone == "europe-west1-a",
		"service agent":               strings.HasPrefix(got.PersistenceIamIdentity, "serviceAccount:service-") && strings.HasSuffix(got.PersistenceIamIdentity, "@cloud-redis.iam.gserviceaccount.com"),
		"create time":                 got.CreateTime.AsTime().Equal(testNow),
		"no secondary range":          got.SecondaryIpRange == "",
		"reserved /29":                strings.HasSuffix(got.ReservedIpRange, "/29"),
		"reserved range is a network": validPrefix(got.ReservedIpRange),
	}
	for what, ok := range checks {
		if !ok {
			t.Errorf("%s: %v", what, got)
		}
	}
}

func validPrefix(s string) bool {
	p, err := netip.ParsePrefix(s)
	return err == nil && p.Masked() == p && strings.HasPrefix(s, "10.")
}

func TestPrepareStandardHA(t *testing.T) {
	got := prepared(t, &redispb.Instance{Tier: redispb.Instance_STANDARD_HA, MemorySizeGb: 1})
	if got.ReplicaCount != 1 || got.AlternativeLocationId != "europe-west1-b" || len(got.Nodes) != 2 ||
		got.Nodes[0].Zone != "europe-west1-a" || got.Nodes[1].Zone != "europe-west1-b" {
		t.Errorf("standard pair: %v", got)
	}
	got = prepared(t, &redispb.Instance{Tier: redispb.Instance_STANDARD_HA, MemorySizeGb: 1, LocationId: "europe-west1-b"})
	if got.AlternativeLocationId != "europe-west1-a" {
		t.Errorf("alternative zone is the other one: %q", got.AlternativeLocationId)
	}
	got = prepared(t, &redispb.Instance{Tier: redispb.Instance_STANDARD_HA, MemorySizeGb: 1, ReadReplicasMode: redispb.Instance_READ_REPLICAS_ENABLED})
	if got.ReplicaCount != 2 || len(got.Nodes) != 3 || got.SecondaryIpRange == "" || !strings.HasSuffix(got.ReservedIpRange, "/28") ||
		got.SecondaryIpRange == got.ReservedIpRange || !validPrefix(got.SecondaryIpRange) {
		t.Errorf("read replicas: %v", got)
	}
	got = prepared(t, &redispb.Instance{Tier: redispb.Instance_STANDARD_HA, MemorySizeGb: 1, ReadReplicasMode: redispb.Instance_READ_REPLICAS_ENABLED, ReplicaCount: 5})
	if len(got.Nodes) != 6 || got.Nodes[2].Zone != "europe-west1-a" || got.Nodes[3].Zone != "europe-west1-b" {
		t.Errorf("nodes alternate between zones: %v", got.Nodes)
	}
}

func TestPrepareKeepsWhatWasGiven(t *testing.T) {
	got := prepared(t, &redispb.Instance{
		MemorySizeGb: 5, RedisVersion: "REDIS_6_X", ReservedIpRange: "10.9.9.0/29", AuthorizedNetwork: "projects/my-project/global/networks/vpc",
		ConnectMode: redispb.Instance_PRIVATE_SERVICE_ACCESS, LocationId: "europe-west1-c",
	})
	if got.RedisVersion != "REDIS_6_X" || got.ReservedIpRange != "10.9.9.0/29" || got.AuthorizedNetwork != "projects/my-project/global/networks/vpc" ||
		got.ConnectMode != redispb.Instance_PRIVATE_SERVICE_ACCESS || got.CurrentLocationId != "europe-west1-c" {
		t.Errorf("got %v", got)
	}
	// With private service access, the reserved range names an allocation, which is the user's to give.
	got = prepared(t, &redispb.Instance{MemorySizeGb: 1, ConnectMode: redispb.Instance_PRIVATE_SERVICE_ACCESS})
	if got.ReservedIpRange != "" {
		t.Errorf("range invented for private service access: %q", got.ReservedIpRange)
	}
}

func TestPrepareRDB(t *testing.T) {
	got := prepared(t, &redispb.Instance{MemorySizeGb: 1, PersistenceConfig: &redispb.PersistenceConfig{
		PersistenceMode: redispb.PersistenceConfig_RDB, RdbSnapshotPeriod: redispb.PersistenceConfig_SIX_HOURS}})
	if got.PersistenceConfig.RdbSnapshotPeriod != redispb.PersistenceConfig_SIX_HOURS ||
		!got.PersistenceConfig.RdbNextSnapshotTime.AsTime().Equal(testNow.Add(6*time.Hour)) {
		t.Errorf("persistence: %v", got.PersistenceConfig)
	}
	got = prepared(t, &redispb.Instance{MemorySizeGb: 1, PersistenceConfig: &redispb.PersistenceConfig{
		PersistenceMode: redispb.PersistenceConfig_DISABLED, RdbSnapshotPeriod: redispb.PersistenceConfig_ONE_HOUR}})
	if got.PersistenceConfig.RdbSnapshotPeriod != 0 || got.PersistenceConfig.RdbNextSnapshotTime != nil {
		t.Errorf("snapshot settings kept while disabled: %v", got.PersistenceConfig)
	}
}

func TestPrepareRejects(t *testing.T) {
	ha := redispb.Instance_STANDARD_HA
	on := redispb.Instance_READ_REPLICAS_ENABLED
	tests := []struct {
		what string
		in   *redispb.Instance
		code codes.Code
		msg  string
	}{
		{"no memory size", &redispb.Instance{}, codes.InvalidArgument, "memory_size_gb"},
		{"memory above 300", &redispb.Instance{MemorySizeGb: 301}, codes.InvalidArgument, "memory_size_gb"},
		{"unknown version", &redispb.Instance{MemorySizeGb: 1, RedisVersion: "REDIS_9_0"}, codes.InvalidArgument, "REDIS_7_2"},
		{"unknown tier", &redispb.Instance{MemorySizeGb: 1, Tier: 9}, codes.InvalidArgument, "tier"},
		{"TLS", &redispb.Instance{MemorySizeGb: 1, RedisVersion: "REDIS_5_0", TransitEncryptionMode: redispb.Instance_SERVER_AUTHENTICATION}, codes.InvalidArgument, "In-transit encryption"},
		{"read replicas on basic", &redispb.Instance{MemorySizeGb: 1, ReadReplicasMode: on}, codes.InvalidArgument, "STANDARD_HA"},
		{"replica count on basic", &redispb.Instance{MemorySizeGb: 1, ReplicaCount: 2}, codes.InvalidArgument, "STANDARD_HA"},
		{"replica count without read replicas", &redispb.Instance{MemorySizeGb: 1, Tier: ha, ReplicaCount: 3}, codes.InvalidArgument, "READ_REPLICAS_ENABLED"},
		{"replica count above 5", &redispb.Instance{MemorySizeGb: 1, Tier: ha, ReadReplicasMode: on, ReplicaCount: 6}, codes.InvalidArgument, "1 to 5"},
		{"zone of another region", &redispb.Instance{MemorySizeGb: 1, LocationId: "us-central1-a"}, codes.InvalidArgument, "location_id"},
		{"a region as zone", &redispb.Instance{MemorySizeGb: 1, LocationId: "europe-west1"}, codes.InvalidArgument, "location_id"},
		{"alternative zone on basic", &redispb.Instance{MemorySizeGb: 1, AlternativeLocationId: "europe-west1-b"}, codes.InvalidArgument, "STANDARD_HA"},
		{"same zones", &redispb.Instance{MemorySizeGb: 1, Tier: ha, LocationId: "europe-west1-b", AlternativeLocationId: "europe-west1-b"}, codes.InvalidArgument, "different"},
		{"bad alternative zone", &redispb.Instance{MemorySizeGb: 1, Tier: ha, AlternativeLocationId: "asia-east1-a"}, codes.InvalidArgument, "alternative_location_id"},
		{"unknown config", &redispb.Instance{MemorySizeGb: 1, RedisConfigs: map[string]string{"appendonly": "no"}}, codes.InvalidArgument, "appendonly"},
	}
	for _, tt := range tests {
		err := prepare(testName, tt.in, nil, testNow)
		if status.Code(err) != tt.code || !strings.Contains(err.Error(), tt.msg) {
			t.Errorf("%s: got %v, want %v mentioning %q", tt.what, err, tt.code, tt.msg)
		}
	}
}

func TestCheckConfigs(t *testing.T) {
	good := map[string]string{"maxmemory-policy": "allkeys-lru", "notify-keyspace-events": "KEA", "activedefrag": "yes", "lfu-decay-time": "5",
		"lfu-log-factor": "100", "stream-node-max-bytes": "0", "stream-node-max-entries": "10", "maxmemory-gb": "1.5"}
	if err := checkConfigs(good, 2); err != nil {
		t.Errorf("good configs: %v", err)
	}
	for k, v := range map[string]string{
		"maxmemory-policy": "random", "notify-keyspace-events": "XYZ", "activedefrag": "true", "lfu-decay-time": "-1", "lfu-log-factor": "101",
		"stream-node-max-bytes": "big", "maxmemory-gb": "3", "maxmemory": "100",
	} {
		if err := checkConfigs(map[string]string{k: v}, 2); status.Code(err) != codes.InvalidArgument || !strings.Contains(err.Error(), k) {
			t.Errorf("%s=%s: %v", k, v, err)
		}
	}
}

func cmdStrings(cmds [][]string) []string {
	var out []string
	for _, c := range cmds {
		out = append(out, strings.Join(c[2:], "="))
	}
	return out
}

func TestConfigCommands(t *testing.T) {
	gb := int32(2)
	tests := []struct {
		what     string
		old, new *redispb.Instance
		want     []string
	}{
		{"a new server gets the size and the eviction default", nil, &redispb.Instance{MemorySizeGb: gb},
			[]string{"save=", "maxmemory=2147483648", "maxmemory-policy=volatile-lru"}},
		{"the user's settings win", nil, &redispb.Instance{MemorySizeGb: gb, RedisConfigs: map[string]string{"maxmemory-policy": "noeviction", "activedefrag": "yes"}},
			[]string{"save=", "maxmemory=2147483648", "activedefrag=yes", "maxmemory-policy=noeviction"}},
		{"maxmemory-gb sets maxmemory", nil, &redispb.Instance{MemorySizeGb: gb, RedisConfigs: map[string]string{"maxmemory-gb": "1.5"}},
			[]string{"save=", "maxmemory=1610612736", "maxmemory-policy=volatile-lru"}},
		{"a dropped setting goes back to its default", &redispb.Instance{MemorySizeGb: gb, RedisConfigs: map[string]string{"maxmemory-policy": "noeviction", "notify-keyspace-events": "KEA"}},
			&redispb.Instance{MemorySizeGb: gb, RedisConfigs: map[string]string{"maxmemory-policy": "noeviction"}},
			[]string{"maxmemory=2147483648", "maxmemory-policy=noeviction", "notify-keyspace-events="}},
		{"a dropped maxmemory-gb goes back to the size", &redispb.Instance{MemorySizeGb: gb, RedisConfigs: map[string]string{"maxmemory-gb": "1"}},
			&redispb.Instance{MemorySizeGb: gb}, []string{"maxmemory=2147483648"}},
		{"a resize moves maxmemory", &redispb.Instance{MemorySizeGb: gb}, &redispb.Instance{MemorySizeGb: 4}, []string{"maxmemory=4294967296"}},
		{"RDB snapshots each period", nil, &redispb.Instance{MemorySizeGb: gb, PersistenceConfig: rdb(redispb.PersistenceConfig_TWELVE_HOURS)},
			[]string{"save=43200 1", "maxmemory=2147483648", "maxmemory-policy=volatile-lru"}},
		{"RDB without a period snapshots daily", nil, &redispb.Instance{MemorySizeGb: gb, PersistenceConfig: rdb(0)},
			[]string{"save=86400 1", "maxmemory=2147483648", "maxmemory-policy=volatile-lru"}},
		{"turning persistence off stops snapshots", &redispb.Instance{MemorySizeGb: gb, PersistenceConfig: rdb(redispb.PersistenceConfig_ONE_HOUR)},
			&redispb.Instance{MemorySizeGb: gb, PersistenceConfig: &redispb.PersistenceConfig{PersistenceMode: redispb.PersistenceConfig_DISABLED}}, []string{"save=", "maxmemory=2147483648"}},
		{"a new period", &redispb.Instance{MemorySizeGb: gb, PersistenceConfig: rdb(redispb.PersistenceConfig_ONE_HOUR)},
			&redispb.Instance{MemorySizeGb: gb, PersistenceConfig: rdb(redispb.PersistenceConfig_SIX_HOURS)}, []string{"save=21600 1", "maxmemory=2147483648"}},
	}
	for _, tt := range tests {
		if got := cmdStrings(configCommands(tt.old, tt.new)); !reflect.DeepEqual(got, tt.want) {
			t.Errorf("%s:\n got %v\nwant %v", tt.what, got, tt.want)
		}
	}
}

func rdb(p redispb.PersistenceConfig_SnapshotPeriod) *redispb.PersistenceConfig {
	return &redispb.PersistenceConfig{PersistenceMode: redispb.PersistenceConfig_RDB, RdbSnapshotPeriod: p}
}

func TestImageFor(t *testing.T) {
	for v, want := range map[string]string{"REDIS_7_2": "redis:7.2", "REDIS_6_X": "redis:6.2", "REDIS_3_2": "redis:3.2", "nope": ""} {
		if got := imageFor(v); got != want {
			t.Errorf("%s: %q", v, got)
		}
	}
	if !(versionIndex("REDIS_7_0") > versionIndex("REDIS_6_X") && versionIndex("REDIS_6_X") > versionIndex("REDIS_5_0")) {
		t.Error("versions aren't in order, which upgrades rely on")
	}
}

func TestCheckMask(t *testing.T) {
	if err := checkMask([]string{"display_name", "labels", "persistence_config.persistence_mode", "redis_configs"}); err != nil {
		t.Error(err)
	}
	for _, p := range []string{"tier", "redis_version", "location_id", "authorized_network", "connect_mode", "name", "host"} {
		if err := checkMask([]string{"labels", p}); status.Code(err) != codes.InvalidArgument || !strings.Contains(err.Error(), p) {
			t.Errorf("%s: %v", p, err)
		}
	}
}
