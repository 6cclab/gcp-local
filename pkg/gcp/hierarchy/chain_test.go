package hierarchy

import (
	"slices"
	"testing"
)

func TestChain(t *testing.T) {
	parents := map[string]string{"projects/p": "folders/2", "folders/2": "folders/1", "folders/1": "organizations/9"}
	parent := func(n string) string { return parents[n] }
	if got := Chain("projects/p", parent); !slices.Equal(got, []string{"folders/2", "folders/1", "organizations/9"}) {
		t.Errorf("chain of a project: %v", got)
	}
	if got := Chain("organizations/9", parent); got != nil {
		t.Errorf("chain of the organization: %v", got)
	}
	if got := Chain("projects/orphan", parent); got != nil {
		t.Errorf("chain of a project with no parent: %v", got)
	}
	// A loop ends the walk.
	parents["organizations/9"] = "folders/2"
	if got := Chain("projects/p", parent); !slices.Equal(got, []string{"folders/2", "folders/1", "organizations/9"}) {
		t.Errorf("chain through a loop: %v", got)
	}
}

func TestFolderDepth(t *testing.T) {
	parents := map[string]string{"projects/p": "folders/2", "folders/2": "folders/1", "folders/1": "organizations/9"}
	parent := func(n string) string { return parents[n] }
	for name, want := range map[string]int{"organizations/9": 0, "folders/1": 1, "folders/2": 2, "projects/p": 2, "projects/orphan": 0} {
		if got := FolderDepth(name, parent); got != want {
			t.Errorf("FolderDepth(%s) = %d, want %d", name, got, want)
		}
	}
}

func TestClosure(t *testing.T) {
	// ana is in dev, dev is in eng and all, eng is in all; all is in dev
	// (a loop); bob is in ops.
	direct := map[string][]string{
		"ana@x.co": {"dev@x.co"}, "dev@x.co": {"eng@x.co", "all@x.co"}, "eng@x.co": {"all@x.co"},
		"all@x.co": {"dev@x.co"}, "bob@x.co": {"ops@x.co"},
	}
	groupsOf := func(m string) []string { return direct[m] }
	if got := Closure("Ana@X.co", groupsOf); !slices.Equal(got, []string{"all@x.co", "dev@x.co", "eng@x.co"}) {
		t.Errorf("ana's groups: %v", got)
	}
	if got := Closure("bob@x.co", groupsOf); !slices.Equal(got, []string{"ops@x.co"}) {
		t.Errorf("bob's groups: %v", got)
	}
	if got := Closure("nobody@x.co", groupsOf); len(got) != 0 {
		t.Errorf("a user in no group: %v", got)
	}
	// A group is in its own closure only when something puts it there.
	if got := Closure("ops@x.co", groupsOf); len(got) != 0 {
		t.Errorf("ops: %v", got)
	}
}
