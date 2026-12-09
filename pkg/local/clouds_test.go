package local

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestParseClouds(t *testing.T) {
	for in, want := range map[string][]string{
		"gcp":               {"gcp"},
		"github,aws":        {"aws", "github"}, // in the console's order
		" aws , gcp, aws ,": {"gcp", "aws"},    // once each
	} {
		if got, err := ParseClouds(in); err != nil || !slices.Equal(got, want) {
			t.Errorf("ParseClouds(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	for _, in := range []string{"", " , ", "gcp,azure"} {
		if got, err := ParseClouds(in); err == nil {
			t.Errorf("ParseClouds(%q) = %v; want an error", in, got)
		}
	}
}

// Only gcp is on until the config says otherwise; what's written is read back.
func TestStackyardConfig(t *testing.T) {
	t.Setenv(EnvStackyardHome, filepath.Join(t.TempDir(), "home"))
	c, err := ReadStackyardConfig()
	if err != nil || !c.On("gcp") || c.On("aws") || c.On("github") {
		t.Fatalf("default: %+v, %v", c, err)
	}
	if err := WriteStackyardConfig(StackyardConfig{Clouds: []string{"gcp", "aws"}}); err != nil {
		t.Fatal(err)
	}
	if c, err := ReadStackyardConfig(); err != nil || !c.On("aws") || c.On("github") {
		t.Errorf("after writing gcp,aws: %+v, %v", c, err)
	}
	os.WriteFile(filepath.Join(StackyardHome(), "config.json"), []byte("{"), 0o644)
	if _, err := ReadStackyardConfig(); err == nil {
		t.Error("a broken config file reads without an error")
	}
}
