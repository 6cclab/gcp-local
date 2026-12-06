package secretmanager

import (
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/secretmanager/apiv1/secretmanagerpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestParseNames(t *testing.T) {
	sn, v, err := parseVersionName("projects/my-project/secrets/db_password/versions/latest")
	if err != nil || sn.Project != "my-project" || sn.ID != "db_password" || v != "latest" {
		t.Fatalf("got %+v %q %v", sn, v, err)
	}
	for _, bad := range []string{"projects/my-project/secrets/a.b", "projects/x/secrets/ok", "secrets/ok", "projects/my-project/topics/ok"} {
		if _, err := parseSecretName(bad); status.Code(err) != codes.InvalidArgument {
			t.Errorf("%q: %v", bad, err)
		}
	}
	rn, err := parseSecretName("projects/my-project/locations/europe-west1/secrets/s")
	if err != nil || rn.Location != "europe-west1" || rn.String() != "projects/my-project/locations/europe-west1/secrets/s" {
		t.Errorf("regional: %+v %v", rn, err)
	}
	if n, err := parseSecretName("projects/123456789012/secrets/s"); err != nil || n.Project != "123456789012" {
		t.Errorf("project number: %+v %v", n, err)
	}
	if _, err := parseSecretName("projects/my-project/locations/Europe/secrets/s"); status.Code(err) != codes.InvalidArgument {
		t.Errorf("bad location: %v", err)
	}
	if p, l, err := parseParent("projects/my-project/locations/us-central1"); err != nil || p != "my-project" || l != "us-central1" {
		t.Errorf("regional parent: %q %q %v", p, l, err)
	}
}

func TestNextRotation(t *testing.T) {
	at := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	period := durationpb.New(24 * time.Hour)
	// A tick that finds the time just passed moves to the next period; one
	// that finds several periods passed skips to the next one still ahead.
	if got := nextRotation(at, at.Add(time.Minute), period); !got.Equal(at.Add(24 * time.Hour)) {
		t.Errorf("one period: %v", got)
	}
	if got := nextRotation(at, at.Add(50*time.Hour), period); !got.Equal(at.Add(72 * time.Hour)) {
		t.Errorf("skipped periods: %v", got)
	}
	if got := nextRotation(at, at.Add(time.Minute), nil); !got.IsZero() {
		t.Errorf("no period: %v", got)
	}
}

func TestValidateSecret(t *testing.T) {
	auto := &secretmanagerpb.Replication{Replication: &secretmanagerpb.Replication_Automatic_{Automatic: &secretmanagerpb.Replication_Automatic{}}}
	topic := []*secretmanagerpb.Topic{{Name: "projects/p/topics/rotation"}}
	soon := timestamppb.New(time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC))
	for name, tc := range map[string]struct {
		sec      *secretmanagerpb.Secret
		regional bool
		want     string // "" is valid
	}{
		"global needs replication": {&secretmanagerpb.Secret{}, false, "replication policy"},
		"regional has none":        {&secretmanagerpb.Secret{Replication: auto}, true, "regional secret has no replication"},
		"regional":                 {&secretmanagerpb.Secret{}, true, ""},
		"bad topic":                {&secretmanagerpb.Secret{Replication: auto, Topics: []*secretmanagerpb.Topic{{Name: "rotation"}}}, false, "Invalid topic"},
		"rotation needs a topic":   {&secretmanagerpb.Secret{Replication: auto, Rotation: &secretmanagerpb.Rotation{NextRotationTime: soon}}, false, "at least one topic"},
		"period needs a time":      {&secretmanagerpb.Secret{Replication: auto, Topics: topic, Rotation: &secretmanagerpb.Rotation{RotationPeriod: durationpb.New(2 * time.Hour)}}, false, "next_rotation_time is required"},
		"period too short":         {&secretmanagerpb.Secret{Replication: auto, Topics: topic, Rotation: &secretmanagerpb.Rotation{NextRotationTime: soon, RotationPeriod: durationpb.New(time.Minute)}}, false, "at least 3600s"},
		"rotation":                 {&secretmanagerpb.Secret{Replication: auto, Topics: topic, Rotation: &secretmanagerpb.Rotation{NextRotationTime: soon, RotationPeriod: durationpb.New(2 * time.Hour)}}, false, ""},
		"destroy ttl too short":    {&secretmanagerpb.Secret{Replication: auto, VersionDestroyTtl: durationpb.New(time.Hour)}, false, "at least 86400s"},
		"destroy ttl":              {&secretmanagerpb.Secret{Replication: auto, VersionDestroyTtl: durationpb.New(48 * time.Hour)}, false, ""},
	} {
		err := validateSecret(tc.sec, tc.regional)
		if (tc.want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%s: %v, want %q", name, err, tc.want)
		}
	}
}

func TestResolveVersion(t *testing.T) {
	aliases := map[string]int64{"stable": 2}
	for ref, want := range map[string]int64{"latest": 3, "1": 1, "stable": 2} {
		if n, err := resolveVersion(ref, 3, aliases); err != nil || n != want {
			t.Errorf("%s: %d %v", ref, n, err)
		}
	}
	if _, err := resolveVersion("latest", 0, nil); status.Code(err) != codes.NotFound {
		t.Errorf("latest with no versions: %v", err)
	}
	if _, err := resolveVersion("0", 3, nil); status.Code(err) != codes.InvalidArgument {
		t.Errorf("version 0: %v", err)
	}
	if _, err := resolveVersion("beta", 3, aliases); status.Code(err) != codes.NotFound {
		t.Errorf("unknown alias: %v", err)
	}
}

func TestCheckPayload(t *testing.T) {
	data := []byte("hunter2")
	good := crc32c(data)
	bad := good + 1
	if err := checkPayload(data, &good); err != nil {
		t.Error(err)
	}
	if err := checkPayload(data, nil); err != nil {
		t.Error(err)
	}
	if err := checkPayload(data, &bad); status.Code(err) != codes.InvalidArgument {
		t.Errorf("bad checksum: %v", err)
	}
	if err := checkPayload(make([]byte, maxPayload+1), nil); status.Code(err) != codes.InvalidArgument {
		t.Errorf("too large: %v", err)
	}
}
