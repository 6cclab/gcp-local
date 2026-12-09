package secretsmanager

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

func vers(ids ...string) map[string]*versionRec {
	m := map[string]*versionRec{}
	for _, id := range ids {
		m[id] = &versionRec{}
	}
	return m
}

func TestAddVersionMovesCurrentAndKeepsPrevious(t *testing.T) {
	v := vers()
	addVersion(v, "v1", &versionRec{}, nil)
	addVersion(v, "v2", &versionRec{}, nil)
	addVersion(v, "v3", &versionRec{}, nil)
	got := stagesOf(v)
	want := map[string][]string{"v3": {current}, "v2": {previous}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("stages = %v, want %v (v1 has no label left)", got, want)
	}
}

func TestPendingVersionLeavesCurrentAlone(t *testing.T) {
	v := vers()
	addVersion(v, "v1", &versionRec{}, nil)
	addVersion(v, "v2", &versionRec{}, []string{pending})
	if got := stagesOf(v); !reflect.DeepEqual(got, map[string][]string{"v1": {current}, "v2": {pending}}) {
		t.Errorf("stages = %v", got)
	}
	// Promoting the pending version, as a rotation does.
	if err := moveStage(v, &moveStageIn{VersionStage: current, RemoveFromVersionId: "v1", MoveToVersionId: "v2"}); err != nil {
		t.Fatal(err)
	}
	if got := stagesOf(v); !reflect.DeepEqual(got, map[string][]string{"v2": {pending, current}, "v1": {previous}}) {
		t.Errorf("stages after promote = %v", got)
	}
}

func TestMoveStageRules(t *testing.T) {
	v := vers("a", "b")
	attach(v, current, "a")
	err := moveStage(v, &moveStageIn{VersionStage: current, MoveToVersionId: "b"})
	if err == nil || !strings.Contains(err.Error(), "RemoveFromVersionId") {
		t.Errorf("moving a label without naming its holder: %v", err)
	}
	if err := moveStage(v, &moveStageIn{VersionStage: "X", RemoveFromVersionId: "a"}); err == nil {
		t.Error("removed a label that isn't attached")
	}
	if err := moveStage(v, &moveStageIn{VersionStage: "X", MoveToVersionId: "ghost"}); err == nil {
		t.Error("moved a label to a version that doesn't exist")
	}
	if err := moveStage(v, &moveStageIn{VersionStage: "custom", MoveToVersionId: "b"}); err != nil || !slices.Contains(v["b"].Stages, "custom") {
		t.Errorf("attach custom label: %v", err)
	}
	if err := moveStage(v, &moveStageIn{VersionStage: "custom", RemoveFromVersionId: "b"}); err != nil || slices.Contains(v["b"].Stages, "custom") {
		t.Errorf("remove custom label: %v", err)
	}
}

func TestParseSecretID(t *testing.T) {
	c := protocol.Caller{Account: "111111111111", Region: "eu-west-1"}
	cases := []struct {
		id      string
		region  string
		account string
		names   []string
		fails   bool
	}{
		{"app/db", "eu-west-1", "111111111111", []string{"app/db"}, false},
		{"arn:aws:secretsmanager:us-east-1:222222222222:secret:app/db-AbC123", "us-east-1", "222222222222", []string{"app/db", "app/db-AbC123"}, false},
		{"arn:aws:secretsmanager:us-east-1:222222222222:secret:app/db", "us-east-1", "222222222222", []string{"app/db"}, false},
		{"arn:aws:s3:::x", "", "", nil, true},
		{"", "", "", nil, true},
	}
	for _, tc := range cases {
		region, account, names, err := parseSecretID(c, tc.id)
		if (err != nil) != tc.fails || (!tc.fails && (region != tc.region || account != tc.account || !slices.Equal(names, tc.names))) {
			t.Errorf("parseSecretID(%q) = %s %s %v, %v", tc.id, region, account, names, err)
		}
	}
}

func TestSecretARNSuffix(t *testing.T) {
	arn := secretARN("us-east-1", "000000000000", "app/db")
	if !suffixPattern.MatchString(arn) || !strings.HasPrefix(arn, "arn:aws:secretsmanager:us-east-1:000000000000:secret:app/db-") {
		t.Errorf("arn = %s", arn)
	}
	if arn == secretARN("us-east-1", "000000000000", "app/db") {
		t.Error("two ARNs for one name are the same: the suffix isn't random")
	}
}

func TestMatchesFilters(t *testing.T) {
	r := &secretRec{Name: "prod/db/password", Description: "Database password for billing", Tags: []Tag{{"team", "payments"}},
		ARN: "arn:aws:secretsmanager:us-east-1:000000000000:secret:prod/db/password-AbCdEf"}
	cases := []struct {
		f    Filter
		want bool
	}{
		{Filter{"name", []string{"prod/"}}, true},
		{Filter{"name", []string{"Prod/"}}, false}, // names match case-sensitively
		{Filter{"name", []string{"dev/", "prod/"}}, true},
		{Filter{"name", []string{"!prod/"}}, false},
		{Filter{"name", []string{"!dev/"}}, true},
		{Filter{"description", []string{"BILL"}}, true},
		{Filter{"description", []string{"ase"}}, false}, // a prefix of a word, not any substring
		{Filter{"tag-key", []string{"te"}}, true},
		{Filter{"tag-value", []string{"pay"}}, true},
		{Filter{"tag-value", []string{"!pay"}}, false},
		{Filter{"all", []string{"payments"}}, true},
		{Filter{"all", []string{"db"}}, true},
		{Filter{"all", []string{"nothing"}}, false},
		{Filter{"primary-region", []string{"us-"}}, true},
	}
	for _, tc := range cases {
		if got := matches(r, []Filter{tc.f}); got != tc.want {
			t.Errorf("filter %+v = %v, want %v", tc.f, got, tc.want)
		}
	}
	if matches(r, []Filter{{"name", []string{"prod/"}}, {"tag-key", []string{"owner"}}}) {
		t.Error("filters aren't ANDed")
	}
}

func TestRandomPassword(t *testing.T) {
	no := false
	cases := []struct {
		name string
		o    passwordOptions
		ok   func(string) bool
	}{
		{"default is 32 with every type", passwordOptions{}, func(p string) bool {
			return len(p) == 32 && strings.ContainsAny(p, lowerChars) && strings.ContainsAny(p, upperChars) &&
				strings.ContainsAny(p, digitChars) && strings.ContainsAny(p, punctChars) && !strings.Contains(p, " ")
		}},
		{"no punctuation or digits", passwordOptions{PasswordLength: 20, ExcludePunctuation: true, ExcludeNumbers: true}, func(p string) bool {
			return len(p) == 20 && !strings.ContainsAny(p, punctChars+digitChars)
		}},
		{"excluded characters", passwordOptions{PasswordLength: 200, ExcludeCharacters: "abc123"}, func(p string) bool {
			return !strings.ContainsAny(p, "abc123")
		}},
		{"only digits", passwordOptions{PasswordLength: 10, ExcludeLowercase: true, ExcludeUppercase: true, ExcludePunctuation: true}, func(p string) bool {
			return strings.Trim(p, digitChars) == ""
		}},
		{"types not required", passwordOptions{PasswordLength: 1, RequireEachIncludedType: &no}, func(p string) bool { return len(p) == 1 }},
	}
	for _, tc := range cases {
		for range 50 {
			p, err := randomPassword(tc.o, cryptoPick)
			if err != nil || !tc.ok(p) {
				t.Fatalf("%s: %q, %v", tc.name, p, err)
			}
		}
	}
	if _, err := randomPassword(passwordOptions{PasswordLength: 2}, cryptoPick); err == nil {
		t.Error("a 2-character password with 4 required types was made")
	}
	if _, err := randomPassword(passwordOptions{ExcludeLowercase: true, ExcludeUppercase: true, ExcludeNumbers: true, ExcludePunctuation: true}, cryptoPick); err == nil {
		t.Error("a password with every type excluded was made")
	}
}

func TestPublicPolicy(t *testing.T) {
	cases := map[string]bool{
		`{"Statement":[{"Effect":"Allow","Principal":"*","Action":"*","Resource":"*"}]}`:                                        true,
		`{"Statement":{"Effect":"Allow","Principal":{"AWS":"*"},"Action":"*","Resource":"*"}}`:                                  true,
		`{"Statement":[{"Effect":"Allow","Principal":{"AWS":"arn:aws:iam::1:root"},"Action":"*","Resource":"*"}]}`:              false,
		`{"Statement":[{"Effect":"Allow","Principal":"*","Action":"*","Resource":"*","Condition":{"StringEquals":{"a":"b"}}}]}`: false,
		`{"Statement":[{"Effect":"Deny","Principal":"*","Action":"*","Resource":"*"}]}`:                                         false,
	}
	for doc, want := range cases {
		if got := publicPolicy(doc); got != want {
			t.Errorf("publicPolicy(%s) = %v, want %v", doc, got, want)
		}
	}
}
