package elasticache

import "testing"

func TestKnowsHostnames(t *testing.T) {
	const a = "07c3 172.18.0.2:6379@16379,localhost myself,master - 0 0 1 connected 0-8191\n"
	const b = "9f1e 172.18.0.3:6380@16379,localhost,shard-id=4b2 master - 0 1 2 connected 8192-16383\n"
	for _, c := range []struct {
		name  string
		nodes string
		count int
		want  bool
	}{
		{"every hostname known", a + b, 2, true},
		{"hostname not gossiped yet", a + "9f1e 172.18.0.3:6380@16379 master - 0 1 2 connected\n", 2, false},
		{"empty hostname before auxiliary fields", a + "9f1e 172.18.0.3:6380@16379,,shard-id=4b2 master - 0 1 2 connected\n", 2, false},
		{"a node not met yet", a, 2, false},
	} {
		if got := knowsHostnames(c.nodes, c.count); got != c.want {
			t.Errorf("%s: knowsHostnames = %v, want %v", c.name, got, c.want)
		}
	}
}
