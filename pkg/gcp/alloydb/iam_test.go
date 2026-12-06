package alloydb

import "testing"

func TestIAMLogin(t *testing.T) {
	const resource = "projects/p/locations/l/clusters/c"
	open := &Service{}
	for _, c := range []struct {
		user, member string
		want         bool
	}{
		{"tester@example.com", "user:tester@example.com", true},
		{"Tester@Example.com", "user:tester@example.com", true},
		{"tester@example.com", "user:another@example.com", false},
		{"sa@p.iam", "serviceAccount:sa@p.iam.gserviceaccount.com", true},
		{"sa@p.iam.gserviceaccount.com", "serviceAccount:sa@p.iam.gserviceaccount.com", true},
		{"sa@p.iam", "user:sa@p.iam.gserviceaccount.com", false},
		{"tester@example.com", "group:tester@example.com", false},
		{"tester@example.com", "tester@example.com", false},
	} {
		if got := open.iamLogin(c.user, c.member, resource); got != c.want {
			t.Errorf("iamLogin(%q, %q) = %v, want %v", c.user, c.member, got, c.want)
		}
	}

	var asked string
	denied := &Service{opts: Options{Allowed: func(member, permission, res string) bool {
		asked = member + " " + permission + " " + res
		return false
	}}}
	if denied.iamLogin("tester@example.com", "user:tester@example.com", resource) {
		t.Error("login allowed without alloydb.users.login")
	}
	if want := "user:tester@example.com alloydb.users.login " + resource; asked != want {
		t.Errorf("checked %q, want %q", asked, want)
	}
}
