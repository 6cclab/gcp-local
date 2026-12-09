package local

import "testing"

func TestVersion(t *testing.T) {
	if got := moduleVersion("v0.2.1"); got != "v0.2.1" {
		t.Errorf("stamped by the release: %q", got)
	}
	for module, want := range map[string]string{"v0.2.1": "v0.2.1", "(devel)": "dev", "": "dev"} {
		if got := versionOf(module); got != want {
			t.Errorf("versionOf(%q) = %q, want %q", module, got, want)
		}
	}
}
