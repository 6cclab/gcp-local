package compute

import (
	"testing"
	"time"

	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

func TestVMStateMachine(t *testing.T) {
	now := time.Unix(100, 0)
	for _, test := range []struct {
		state string
		delay time.Duration
		want  string
	}{
		{vmProvisioning, vmStageDuration - 1, vmProvisioning},
		{vmProvisioning, vmStageDuration, vmStaging},
		{vmProvisioning, 2 * vmStageDuration, vmRunning},
		{vmStopping, vmStageDuration, vmTerminated},
		{vmSuspending, vmStageDuration, vmSuspended},
		{vmSuspended, time.Hour, vmSuspended},
	} {
		got, since := advanceVM(test.state, now, now.Add(test.delay))
		if got != test.want || since.Before(now) || since.After(now.Add(test.delay)) {
			t.Errorf("%s after %v = %s since %s, want %s", test.state, test.delay, got, since, test.want)
		}
	}
	for _, test := range []struct{ state, action, next string }{
		{vmTerminated, "start", vmProvisioning}, {vmRunning, "reset", vmStaging},
		{vmRunning, "suspend", vmSuspending}, {vmSuspended, "resume", vmStaging},
		{vmRunning, "stop", vmStopping}, {vmTerminated, "stop", vmTerminated},
	} {
		if got, err := requestVMState(test.state, test.action); got != test.next || err != nil {
			t.Errorf("%s from %s = %s, %v", test.action, test.state, got, err)
		}
	}
	if _, err := requestVMState(vmTerminated, "reset"); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("reset terminated: %v", err)
	}
}

func TestMachineTypeParsing(t *testing.T) {
	for name, want := range map[string]machineSpec{
		"e2-small": {2, 2048, true}, "e2-standard-4": {4, 16384, false},
		"n2-highmem-16": {16, 131072, false}, "n2d-highcpu-32": {32, 32768, false},
		"c3-highcpu-22": {22, 45056, false}, "t2d-standard-60": {60, 245760, false},
		"f1-micro": {1, 614, true}, "g1-small": {1, 1740, true}, "custom-4-8192": {4, 8192, false},
	} {
		if got, ok := parseMachineType(name); !ok || got != want {
			t.Errorf("%s = %+v, %t, want %+v", name, got, ok, want)
		}
	}
	for _, name := range []string{"n2-highmem-5", "custom-0-1024", "custom-3-4096", "custom-2-1055", "custom-2-65536", "custom-4-x"} {
		if _, ok := parseMachineType(name); ok {
			t.Errorf("accepted %s", name)
		}
	}
}

func TestVMImageFamily(t *testing.T) {
	if img, ok := findPublicImage("debian-cloud", "debian-12"); !ok || img.container != "debian:12" {
		t.Fatalf("Debian 12 family = %+v, %t", img, ok)
	}
	makeImage := func(name, family, date, state string) *computepb.Image {
		return &computepb.Image{Name: &name, Family: &family, CreationTimestamp: &date, Deprecated: &computepb.DeprecationStatus{State: &state}}
	}
	images := []*computepb.Image{
		makeImage("old", "stable", "2025-01-01", ""),
		makeImage("new", "stable", "2025-01-02", "ACTIVE"),
		makeImage("obsolete", "stable", "2025-01-03", "OBSOLETE"),
		makeImage("preview", "unstable", "2025-01-04", ""),
	}
	if got := imageFamily(images, "stable").GetName(); got != "new" {
		t.Errorf("stable = %q", got)
	}
	if got := imageFamily(images, "missing"); got != nil {
		t.Errorf("missing = %v", got)
	}
}

func TestVMFingerprints(t *testing.T) {
	m := &computepb.Metadata{Items: []*computepb.Items{{Key: proto.String("example"), Value: proto.String("a")}}}
	metadataDefaults(m)
	first := m.GetFingerprint()
	metadataDefaults(m)
	if first == "" || first != m.GetFingerprint() {
		t.Fatal("identical metadata changed fingerprint")
	}
	m.Items[0].Value = proto.String("b")
	metadataDefaults(m)
	if err := checkVMFingerprint(m.GetFingerprint(), first); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("stale metadata fingerprint: %v", err)
	}
	if err := checkVMFingerprint(m.GetFingerprint(), ""); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("missing metadata fingerprint: %v", err)
	}
	if err := checkVMFingerprint(m.GetFingerprint(), m.GetFingerprint()); err != nil {
		t.Errorf("current metadata fingerprint: %v", err)
	}
	a := labelsFingerprint(map[string]string{"one": "1", "two": "2"})
	b := labelsFingerprint(map[string]string{"two": "2", "one": "1"})
	if a != b || a == labelsFingerprint(map[string]string{"one": "11", "two": "2"}) {
		t.Fatal("label fingerprint depends on order or missed a changed value")
	}
}
