package containers

import "testing"

func TestAdmission(t *testing.T) {
	warm := &instance{addr: "127.0.0.1:8080", busy: 1}
	tests := []struct {
		instances        []*instance
		concurrency, max int
		index            int
		start            bool
	}{
		{nil, 1, 2, -1, true},
		{[]*instance{warm}, 2, 2, 0, false},
		{[]*instance{warm}, 1, 2, -1, true},
		{[]*instance{warm, {}}, 1, 2, -1, false},
		{[]*instance{{addr: "ready", busy: 2}, {addr: "idle"}}, 2, 2, 1, false},
		{[]*instance{{addr: "ready", busy: 2}}, 2, 1, -1, false},
		{[]*instance{warm}, 0, 0, 0, false},
	}
	for _, tt := range tests {
		if index, start := admission(tt.instances, tt.concurrency, tt.max); index != tt.index || start != tt.start {
			t.Errorf("admission(%d instances, %d concurrency, %d max) = %d, %v, want %d, %v",
				len(tt.instances), tt.concurrency, tt.max, index, start, tt.index, tt.start)
		}
	}
}
