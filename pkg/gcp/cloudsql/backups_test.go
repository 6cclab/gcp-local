package cloudsql

import (
	"slices"
	"testing"
)

func TestExpiredBackups(t *testing.T) {
	item := func(id int64, status string) spec { return spec{"id": id, "status": status} }
	// Newest first, as backupList returns them.
	items := []spec{item(5, "SUCCESSFUL"), item(4, "FAILED"), item(3, "SUCCESSFUL"), item(2, "SUCCESSFUL"), item(1, "SUCCESSFUL")}
	if got := expiredBackups(items, 2); !slices.Equal(got, []int64{2, 1}) {
		t.Errorf("retain 2: expired %v, want [2 1]", got)
	}
	if got := expiredBackups(items, 7); len(got) != 0 {
		t.Errorf("retain 7: expired %v, want none", got)
	}
}
