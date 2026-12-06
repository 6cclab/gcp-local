package eventpattern

import "testing"

func TestResourcePathPatterns(t *testing.T) {
	for _, test := range []struct {
		pattern, path string
		want          bool
	}{
		{"/projects/*/topics/{id=orders-*}", "projects/my-project/topics/orders-new", true},
		{"projects/**/orders-*", "projects/my-project/topics/orders-new", true},
		{"projects/**/orders-*", "projects/orders-new", true},
		{"projects/*/orders-*", "projects/my-project/topics/orders-new", false},
		{"projects/*/topics/{id=orders-*}", "projects/my-project/topics/returns", false},
		{"projects/*/topics/*orders", "projects/my-project/topics/new-orders", true},
	} {
		if got := Match(test.pattern, test.path); got != test.want {
			t.Errorf("Match(%q, %q) = %v, want %v", test.pattern, test.path, got, test.want)
		}
	}
}
