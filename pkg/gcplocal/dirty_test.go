package gcplocal

import (
	"reflect"
	"sort"
	"testing"
	"time"
)

func TestDirty(t *testing.T) {
	now := time.Unix(1000, 0)
	d := &Dirty{Delay: 5 * time.Second, Now: func() time.Time { return now }}
	if d.Pending() || len(d.Take(false)) != 0 {
		t.Fatal("nothing was marked")
	}
	d.Mark("a")
	now = now.Add(3 * time.Second)
	d.Mark("a") // a later write doesn't push the save back
	d.Mark("b")
	if got := d.Take(false); len(got) != 0 {
		t.Errorf("after 3s: %v", got)
	}
	now = now.Add(2 * time.Second)
	if got := d.Take(false); !reflect.DeepEqual(got, []string{"a"}) {
		t.Errorf("after 5s: %v, want [a]", got)
	}
	if !d.Pending() {
		t.Error("b still waits")
	}
	d.Mark("c")
	got := d.Take(true) // stopping saves everything
	sort.Strings(got)
	if !reflect.DeepEqual(got, []string{"b", "c"}) || d.Pending() {
		t.Errorf("take all: %v, pending %v", got, d.Pending())
	}
	d.Mark("a") // taken keys start a new window
	now = now.Add(4 * time.Second)
	if got := d.Take(false); len(got) != 0 {
		t.Errorf("new window: %v", got)
	}
}
