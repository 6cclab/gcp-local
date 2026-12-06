package alloydb

import (
	"slices"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/alloydb/apiv1/alloydbpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestParseNames(t *testing.T) {
	good := "projects/my-project/locations/europe-west1/clusters/orders"
	n, err := parseCluster(good)
	if err != nil || n != (clusterName{"my-project", "europe-west1", "orders"}) || n.String() != good {
		t.Errorf("cluster: %v %v", n, err)
	}
	cn, id, err := parseChild(good+"/instances/primary", "instances")
	if err != nil || cn != n || id != "primary" {
		t.Errorf("instance: %v %v %v", cn, id, err)
	}
	if _, id, err = parseChild(good+"/users/Mixed.Case-user", "users"); err != nil || id != "Mixed.Case-user" {
		t.Errorf("user ids keep their case: %v %v", id, err)
	}
	if b, err := parseBackup("projects/my-project/locations/europe-west1/backups/nightly"); err != nil || b.ID != "nightly" {
		t.Errorf("backup: %v %v", b, err)
	}
	for _, bad := range []string{
		"", "projects/my-project", "projects/my-project/locations/europe-west1/clusters", "projects/my-project/locations/-/clusters/a",
		"projects/my-project/locations/europe-west1/clusters/Orders", "projects/my-project/locations/europe-west1/clusters/a-",
		"projects/my-project/locations/europe-west1/clusters/" + strings.Repeat("a", 64), "projects/MY-PROJECT/locations/europe-west1/clusters/a",
		"projects/my-project/locations/europe-west1/instances/a",
	} {
		if _, err := parseCluster(bad); status.Code(err) != codes.InvalidArgument {
			t.Errorf("cluster name %q: %v", bad, err)
		}
	}
	if _, _, err := parseChild(good+"/instances/Bad", "instances"); status.Code(err) != codes.InvalidArgument {
		t.Errorf("instance ID with capitals: %v", err)
	}
	if _, _, err := parseChild(good+"/users/u", "instances"); status.Code(err) != codes.InvalidArgument {
		t.Errorf("a user path as an instance: %v", err)
	}
	if _, err := parseBackup("projects/my-project/locations/europe-west1/clusters/a"); status.Code(err) != codes.InvalidArgument {
		t.Errorf("a cluster path as a backup: %v", err)
	}
}

func TestVersions(t *testing.T) {
	for v, image := range map[alloydbpb.DatabaseVersion]string{
		alloydbpb.DatabaseVersion_POSTGRES_14: "postgres:14", alloydbpb.DatabaseVersion_POSTGRES_15: "postgres:15", alloydbpb.DatabaseVersion_POSTGRES_16: "postgres:16",
		alloydbpb.DatabaseVersion_POSTGRES_13: "postgres:13", alloydbpb.DatabaseVersion_POSTGRES_17: "postgres:17", alloydbpb.DatabaseVersion_POSTGRES_18: "postgres:18", alloydbpb.DatabaseVersion_DATABASE_VERSION_UNSPECIFIED: "",
	} {
		if got := imageFor(v); got != image {
			t.Errorf("%v: image %q, want %q", v, got, image)
		}
	}
	if got := strings.Join(PullImages, " "); got != "postgres:13 postgres:14 postgres:15 postgres:16 postgres:17 postgres:18" {
		t.Errorf("pull images: %s", got)
	}
	if imageFor(defaultVersion) == "" {
		t.Error("the default version has no image")
	}
}

func TestNewClusterDefaults(t *testing.T) {
	n := clusterName{"p", "europe-west1", "c"}
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	c, pw, err := newCluster(n, nil, now, "uid-1")
	if err != nil || pw != "" {
		t.Fatalf("%v %q", err, pw)
	}
	if c.InitialUser.GetUser() != "postgres" || c.State != alloydbpb.Cluster_READY || c.DatabaseVersion != defaultVersion || c.Uid != "uid-1" ||
		c.SubscriptionType != alloydbpb.SubscriptionType_STANDARD || !c.ContinuousBackupConfig.GetEnabled() || c.ContinuousBackupConfig.RecoveryWindowDays != 14 ||
		!c.CreateTime.AsTime().Equal(now) {
		t.Errorf("cluster: %v", c)
	}
	// The password is returned apart from the cluster, so it isn't stored with it.
	in := &alloydbpb.Cluster{InitialUser: &alloydbpb.UserPassword{User: "app", Password: "pw"}, Network: "projects/p/global/networks/n",
		State: alloydbpb.Cluster_FAILED, Etag: "x", ContinuousBackupConfig: &alloydbpb.ContinuousBackupConfig{}}
	c, pw, err = newCluster(n, in, now, "uid-2")
	if err != nil || pw != "pw" || c.InitialUser.GetPassword() != "" || c.InitialUser.User != "app" {
		t.Errorf("initial user: %v %q %v", c.InitialUser, pw, err)
	}
	if c.State != alloydbpb.Cluster_READY || c.Etag != "" || c.Network != "" || c.NetworkConfig.GetNetwork() != "projects/p/global/networks/n" {
		t.Errorf("output fields and the deprecated network: %v", c)
	}
	if !c.ContinuousBackupConfig.GetEnabled() || c.ContinuousBackupConfig.RecoveryWindowDays != 14 {
		t.Errorf("an empty continuous backup config gets AlloyDB's defaults: %v", c.ContinuousBackupConfig)
	}
	off := false
	c, _, _ = newCluster(n, &alloydbpb.Cluster{ContinuousBackupConfig: &alloydbpb.ContinuousBackupConfig{Enabled: &off, RecoveryWindowDays: 2}}, now, "u")
	if c.ContinuousBackupConfig.GetEnabled() || c.ContinuousBackupConfig.RecoveryWindowDays != 2 {
		t.Errorf("a continuous backup config that turns it off: %v", c.ContinuousBackupConfig)
	}
	if in.InitialUser.Password != "pw" {
		t.Error("the request was changed")
	}
}

func TestNewInstance(t *testing.T) {
	cn := clusterName{"p", "europe-west1", "c"}
	now := time.Now()
	i, err := newInstance(cn, "pri", &alloydbpb.Instance{InstanceType: alloydbpb.Instance_PRIMARY, State: alloydbpb.Instance_READY, IpAddress: "1.2.3.4"}, now, "u")
	if err != nil || i.Name != cn.String()+"/instances/pri" || i.State != alloydbpb.Instance_CREATING || i.IpAddress != "" ||
		i.MachineConfig.CpuCount != 2 || i.AvailabilityType != alloydbpb.Instance_REGIONAL {
		t.Errorf("primary: %v %v", i, err)
	}
	i, err = newInstance(cn, "p", &alloydbpb.Instance{InstanceType: alloydbpb.Instance_PRIMARY, MachineConfig: &alloydbpb.Instance_MachineConfig{CpuCount: 16}, AvailabilityType: alloydbpb.Instance_ZONAL}, now, "u")
	if err != nil || i.MachineConfig.CpuCount != 16 || i.AvailabilityType != alloydbpb.Instance_ZONAL {
		t.Errorf("a primary keeps what it sets: %v %v", i, err)
	}
	for name, in := range map[string]*alloydbpb.Instance{
		"nil":                  nil,
		"no type":              {},
		"secondary":            {InstanceType: alloydbpb.Instance_SECONDARY},
		"primary with a pool":  {InstanceType: alloydbpb.Instance_PRIMARY, ReadPoolConfig: &alloydbpb.Instance_ReadPoolConfig{NodeCount: 1}},
		"pool without nodes":   {InstanceType: alloydbpb.Instance_READ_POOL},
		"pool with zero nodes": {InstanceType: alloydbpb.Instance_READ_POOL, ReadPoolConfig: &alloydbpb.Instance_ReadPoolConfig{}},
		"pool, negative nodes": {InstanceType: alloydbpb.Instance_READ_POOL, ReadPoolConfig: &alloydbpb.Instance_ReadPoolConfig{NodeCount: -1}},
	} {
		if _, err := newInstance(cn, "x", in, now, "u"); status.Code(err) != codes.InvalidArgument {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestAddress(t *testing.T) {
	if address(0) != "" || address(5432) != "127.0.0.1:5432" {
		t.Errorf("%q %q", address(0), address(5432))
	}
}

func TestRoleChanges(t *testing.T) {
	for _, tt := range []struct {
		name          string
		have, want    []string
		keep          bool
		grant, revoke []string
	}{
		{"nothing", nil, nil, false, nil, nil},
		{"add", nil, []string{"a", "b"}, false, []string{"a", "b"}, nil},
		{"replace", []string{"a"}, []string{"b"}, false, []string{"b"}, []string{"a"}},
		{"keep extras", []string{"a"}, []string{"b"}, true, []string{"b"}, nil},
		{"already there", []string{"a", "b"}, []string{"b", "a"}, false, nil, nil},
		{"duplicates in the request", nil, []string{"a", "a"}, false, []string{"a"}, nil},
		{"clear", []string{"a", "b"}, nil, false, nil, []string{"a", "b"}},
	} {
		grant, revoke := roleChanges(tt.have, tt.want, tt.keep)
		if !slices.Equal(grant, tt.grant) || !slices.Equal(revoke, tt.revoke) {
			t.Errorf("%s: grant %v revoke %v, want %v and %v", tt.name, grant, revoke, tt.grant, tt.revoke)
		}
	}
}

func TestCheckNewUser(t *testing.T) {
	for id, ok := range map[string]bool{
		"app": true, "App_1": true, "a.b-c": true, "_x": true, strings.Repeat("a", 63): true,
		"": false, "1app": false, "pg_monitor": false, "gcp_local_admin": false, "has space": false, `quo"te`: false, strings.Repeat("a", 64): false,
	} {
		err := checkNewUser(id, &alloydbpb.User{})
		if (err == nil) != ok {
			t.Errorf("user %q: %v", id, err)
		}
	}
	if err := checkNewUser("app", &alloydbpb.User{UserType: alloydbpb.User_ALLOYDB_IAM_USER}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("IAM user: %v", err)
	}
}

func TestCheckMask(t *testing.T) {
	if err := checkMask([]string{"labels", "automated_backup_policy.enabled"}, updatableCluster); err != nil {
		t.Error(err)
	}
	for _, p := range []string{"name", "database_version", "state", "uid", "cluster_type"} {
		if err := checkMask([]string{p}, updatableCluster); status.Code(err) != codes.InvalidArgument || !strings.Contains(err.Error(), p+" can't be updated") {
			t.Errorf("%s: %v", p, err)
		}
	}
	if err := checkMask([]string{"instance_type"}, updatableInstance); err == nil {
		t.Error("instance_type is updatable")
	}
}

func TestMaskPaths(t *testing.T) {
	if got := maskPaths([]string{"labels"}, &alloydbpb.Cluster{DisplayName: "x"}, updatableCluster); !slices.Equal(got, []string{"labels"}) {
		t.Errorf("an explicit mask: %v", got)
	}
	c := &alloydbpb.Cluster{DisplayName: "x", Labels: map[string]string{"a": "b"}, DatabaseVersion: alloydbpb.DatabaseVersion_POSTGRES_14}
	if got := maskPaths(nil, c, updatableCluster); !slices.Equal(got, []string{"display_name", "labels"}) {
		t.Errorf("no mask updates the updatable fields the request sets: %v", got)
	}
}

func TestSetupSQL(t *testing.T) {
	if got := initSQL("", ""); got != "CREATE ROLE alloydbsuperuser NOLOGIN CREATEDB CREATEROLE;\nALTER DATABASE postgres OWNER TO alloydbsuperuser;\nCREATE ROLE \"postgres\" LOGIN CREATEDB CREATEROLE IN ROLE alloydbsuperuser;\n" {
		t.Errorf("default: %q", got)
	}
	if got := initSQL(`we"ird`, `a'b\c`); !strings.Contains(got, `CREATE ROLE "we""ird" LOGIN`) || !strings.HasSuffix(got, " PASSWORD E'a''b\\\\c';\n") {
		t.Errorf("quoting: %q", got)
	}
	if quoteLiteral("plain") != "'plain'" || quoteLiteral("it's") != "'it''s'" || quoteLiteral(`a\b`) != `E'a\\b'` {
		t.Errorf("literals: %s %s %s", quoteLiteral("plain"), quoteLiteral("it's"), quoteLiteral(`a\b`))
	}
}

func TestNewBackup(t *testing.T) {
	cluster := &alloydbpb.Cluster{Uid: "cu", DatabaseVersion: alloydbpb.DatabaseVersion_POSTGRES_14}
	bn := backupName{"p", "europe-west1", "b"}
	b, err := newBackup(bn, &alloydbpb.Backup{ClusterName: "projects/p/locations/europe-west1/clusters/c", State: alloydbpb.Backup_READY, SizeBytes: 9, Labels: map[string]string{"a": "b"}}, cluster, time.Now(), "u")
	if err != nil || b.State != alloydbpb.Backup_CREATING || b.SizeBytes != 0 || b.ClusterUid != "cu" || b.DatabaseVersion != alloydbpb.DatabaseVersion_POSTGRES_14 ||
		b.Type != alloydbpb.Backup_ON_DEMAND || b.Labels["a"] != "b" {
		t.Errorf("backup: %v %v", b, err)
	}
	for name, in := range map[string]*alloydbpb.Backup{
		"no cluster": {},
		"automated":  {ClusterName: "x", Type: alloydbpb.Backup_AUTOMATED},
		"continuous": {ClusterName: "x", Type: alloydbpb.Backup_CONTINUOUS},
	} {
		if _, err := newBackup(bn, in, cluster, time.Now(), "u"); status.Code(err) != codes.InvalidArgument {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestAppliedPaths(t *testing.T) {
	got := appliedPaths([]string{"labels", "initial_user", "initial_user.password", "display_name"})
	if !slices.Equal(got, []string{"labels", "display_name"}) {
		t.Errorf("applied: %v", got)
	}
}
