package iam

// Pure rules of the IAM API, kept free of I/O so they can be unit-tested.

import (
	"regexp"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

// accountIDPattern is the rule for service account IDs: 6 to 30 lowercase
// letters, digits and hyphens, starting with a letter and not ending with a
// hyphen.
var accountIDPattern = regexp.MustCompile(`^[a-z][-a-z0-9]{4,28}[a-z0-9]$`)

const emailDomain = ".iam.gserviceaccount.com"

// accountEmail is the email of a user-created service account.
func accountEmail(accountID, project string) string {
	return accountID + "@" + project + emailDomain
}

// accountRef is a parsed "projects/{project}/serviceAccounts/{email or unique ID}".
// Project may be "-" (any project).
type accountRef struct {
	Project string
	Email   string // set when the reference is an email
	ID      string // set when it's a unique ID
}

func parseAccountName(name string) (accountRef, error) {
	parts := strings.Split(name, "/")
	if len(parts) != 4 || parts[0] != "projects" || parts[2] != "serviceAccounts" {
		return accountRef{}, status.Errorf(codes.InvalidArgument, "Invalid service account name %q: use projects/PROJECT_ID/serviceAccounts/EMAIL.", name)
	}
	ref := accountRef{Project: parts[1]}
	if ref.Project != "-" && gcplocal.ValidateProjectID(ref.Project) != nil {
		return accountRef{}, status.Errorf(codes.InvalidArgument, "Invalid project ID in %q.", name)
	}
	switch {
	case strings.Contains(parts[3], "@"):
		ref.Email = parts[3]
	case parts[3] != "" && strings.Trim(parts[3], "0123456789") == "":
		ref.ID = parts[3]
	default:
		return accountRef{}, status.Errorf(codes.InvalidArgument, "Invalid service account %q: use its email or unique ID.", parts[3])
	}
	return ref, nil
}

// emailProject is the project in a user-created service account's email
// (name@PROJECT.iam.gserviceaccount.com), or "".
func emailProject(email string) string {
	_, domain, ok := strings.Cut(email, "@")
	if !ok {
		return ""
	}
	p, ok := strings.CutSuffix(domain, emailDomain)
	if !ok || gcplocal.ValidateProjectID(p) != nil {
		return ""
	}
	return p
}

// parseKeyName splits "projects/p/serviceAccounts/{account}/keys/{key}".
func parseKeyName(name string) (accountRef, string, error) {
	i := strings.LastIndex(name, "/keys/")
	if i < 0 {
		return accountRef{}, "", status.Errorf(codes.InvalidArgument, "Invalid key name %q: use projects/PROJECT_ID/serviceAccounts/EMAIL/keys/KEY_ID.", name)
	}
	ref, err := parseAccountName(name[:i])
	if err != nil {
		return accountRef{}, "", err
	}
	id := name[i+len("/keys/"):]
	if id == "" || strings.Contains(id, "/") {
		return accountRef{}, "", status.Errorf(codes.InvalidArgument, "Invalid key name %q.", name)
	}
	return ref, id, nil
}

var (
	computeDefaultEmail = regexp.MustCompile(`^([0-9]+)-compute@developer\.gserviceaccount\.com$`)
	appEngineEmail      = regexp.MustCompile(`^([a-z][a-z0-9-]{4,28}[a-z0-9])@appspot\.gserviceaccount\.com$`)
)

// defaultAccount recognises the service accounts Google creates in every
// project: Compute Engine's default (PROJECT_NUMBER-compute@developer...)
// and App Engine's (PROJECT_ID@appspot...). resolve maps a project number to
// its ID. It returns the account's project and display name.
func defaultAccount(email string, resolve func(number string) (string, bool)) (project, displayName string, ok bool) {
	if m := computeDefaultEmail.FindStringSubmatch(email); m != nil {
		if project, ok = resolve(m[1]); ok {
			return project, "Compute Engine default service account", true
		}
	}
	if m := appEngineEmail.FindStringSubmatch(email); m != nil {
		return m[1], "App Engine default service account", true
	}
	return "", "", false
}
