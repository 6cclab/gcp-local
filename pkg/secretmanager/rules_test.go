package secretmanager

import (
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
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
	if _, err := parseSecretName("projects/my-project/locations/europe-west1/secrets/s"); status.Code(err) != codes.Unimplemented {
		t.Errorf("regional: %v", err)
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
