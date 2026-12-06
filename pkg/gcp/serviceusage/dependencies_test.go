package serviceusage

import (
	"slices"
	"testing"
)

func TestDependencyClosure(t *testing.T) {
	want := []string{"artifactregistry.googleapis.com", "cloudbuild.googleapis.com", "cloudfunctions.googleapis.com", "containerregistry.googleapis.com", "run.googleapis.com"}
	got := dependencyClosure([]string{"cloudfunctions.googleapis.com", "run.googleapis.com"}, false)
	if !slices.Equal(got, want) {
		t.Fatalf("enable closure = %v, want %v", got, want)
	}
	want = []string{"cloudfunctions.googleapis.com", "containerregistry.googleapis.com", "run.googleapis.com"}
	got = dependencyClosure([]string{"containerregistry.googleapis.com"}, true)
	if !slices.Equal(got, want) {
		t.Fatalf("disable closure = %v, want %v", got, want)
	}
}
