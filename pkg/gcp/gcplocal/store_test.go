package gcplocal

import (
	"reflect"
	"testing"
)

func TestOpenProjectDBRejectsBadProject(t *testing.T) {
	if _, err := OpenProjectDB(t.TempDir(), "../outside"); err == nil {
		t.Fatal("want error")
	}
}

func TestListProjects(t *testing.T) {
	stateDir := t.TempDir()
	for _, p := range []string{"project-b", "project-a"} {
		db, err := OpenProjectDB(stateDir, p)
		if err != nil {
			t.Fatal(err)
		}
		db.Close()
	}
	got, err := ListProjects(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"project-a", "project-b"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}

	none, err := ListProjects(t.TempDir())
	if err != nil || len(none) != 0 {
		t.Fatalf("empty state dir: %v %v", none, err)
	}
}
