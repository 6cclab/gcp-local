package iam

import (
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestParseAccountName(t *testing.T) {
	ref, err := parseAccountName("projects/-/serviceAccounts/app@my-project.iam.gserviceaccount.com")
	if err != nil || ref.Project != "-" || ref.Email != "app@my-project.iam.gserviceaccount.com" {
		t.Fatalf("by email: %+v %v", ref, err)
	}
	ref, err = parseAccountName("projects/my-project/serviceAccounts/112233445566778899001")
	if err != nil || ref.ID != "112233445566778899001" {
		t.Fatalf("by ID: %+v %v", ref, err)
	}
	for _, bad := range []string{"projects/my-project/serviceAccounts/app", "projects/my-project/keys/x", "serviceAccounts/a@b.c"} {
		if _, err := parseAccountName(bad); status.Code(err) != codes.InvalidArgument {
			t.Errorf("%q: %v", bad, err)
		}
	}
	if p := emailProject("app@my-project.iam.gserviceaccount.com"); p != "my-project" {
		t.Errorf("email project %q", p)
	}
	if p := emailProject("123-compute@developer.gserviceaccount.com"); p != "" {
		t.Errorf("default account email project %q", p)
	}
}

func TestAccountIDPattern(t *testing.T) {
	for id, ok := range map[string]bool{"app-runner": true, "abcdef": true, "abcde": false, "1app-runner": false, "app-runner-": false, "App-runner": false, "a23456789012345678901234567890": true, "a234567890123456789012345678901": false} {
		if accountIDPattern.MatchString(id) != ok {
			t.Errorf("%q: want %v", id, ok)
		}
	}
}

func TestParseKeyName(t *testing.T) {
	ref, id, err := parseKeyName("projects/my-project/serviceAccounts/app@my-project.iam.gserviceaccount.com/keys/abc123")
	if err != nil || ref.Email == "" || id != "abc123" {
		t.Fatalf("%+v %q %v", ref, id, err)
	}
	if _, _, err := parseKeyName("projects/my-project/serviceAccounts/app@my-project.iam.gserviceaccount.com/keys/"); status.Code(err) != codes.InvalidArgument {
		t.Errorf("empty key ID: %v", err)
	}
}

func TestDefaultAccount(t *testing.T) {
	resolve := func(n string) (string, bool) { return "my-project", n == "123" }
	for email, want := range map[string]string{
		"123-compute@developer.gserviceaccount.com": "my-project",
		"456-compute@developer.gserviceaccount.com": "",
		"my-project@appspot.gserviceaccount.com":    "my-project",
		"app@my-project.iam.gserviceaccount.com":    "",
		"x-compute@developer.gserviceaccount.com":   "",
	} {
		project, _, ok := defaultAccount(email, resolve)
		if project != want || ok != (want != "") {
			t.Errorf("%s: %q %v", email, project, ok)
		}
	}
}
