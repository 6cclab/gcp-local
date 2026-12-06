package secretmanager

import (
	"strings"
	"testing"
	"time"
)

type fakeResource map[string]Value

func (f fakeResource) Field(path string) (Value, bool) {
	v, ok := f[path]
	return v, ok
}

func str(s string) Value { return Value{Kind: String, S: s} }
func ts(s string) Value {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return Value{Kind: Timestamp, T: t}
}

func TestParseFilterMatches(t *testing.T) {
	secret := fakeResource{
		"name":                     str("projects/p/secrets/MySecret"),
		"labels.env":               str("production"),
		"create_time":              ts("2021-01-01T03:00:00Z"),
		"rotation.rotation_period": Value{Kind: Duration, D: 72 * time.Hour},
		"expire_time":              ts("2021-06-01T00:00:00Z"),
	}
	version := fakeResource{"state": str("ENABLED"), "destroy_time": ts("2021-03-01T00:00:00Z")}
	for _, tc := range []struct {
		name, filter string
		schema       Schema
		res          Resource
		want         bool
	}{
		{"substring ignores case", `name:mysecret`, SecretSchema, secret, true},
		{"substring misses", `name:other`, SecretSchema, secret, false},
		{"quoted substring", `name:"secrets/My"`, SecretSchema, secret, true},
		{"label equals", `labels.env=production`, SecretSchema, secret, true},
		{"label differs", `labels.env!=production`, SecretSchema, secret, false},
		{"unset label differs", `labels.team!=web`, SecretSchema, secret, true},
		{"unset label equals", `labels.team=web`, SecretSchema, secret, false},
		{"set", `labels.env:*`, SecretSchema, secret, true},
		{"not set", `NOT labels.team:*`, SecretSchema, secret, true},
		{"dash negates", `-labels.env:*`, SecretSchema, secret, false},
		{"time range", `create_time<2021-01-01T06:00:00Z AND create_time>2021-01-01T01:00:00Z`, SecretSchema, secret, true},
		{"time outside", `create_time>2021-01-01T06:00:00Z`, SecretSchema, secret, false},
		{"date only", `expire_time<2021-07-31`, SecretSchema, secret, true},
		{"duration", `rotation.rotation_period>259200s`, SecretSchema, secret, false},
		{"duration equal", `rotation.rotation_period>=259200s`, SecretSchema, secret, true},
		{"or", `name:asecret OR name:mysecret`, SecretSchema, secret, true},
		{"implicit and", `name:mysecret labels.env=staging`, SecretSchema, secret, false},
		{"or binds tighter than and", `name:mysecret labels.env=staging OR labels.env=production`, SecretSchema, secret, true},
		{"parentheses", `(name:nope OR labels.env=production) AND create_time>2020-01-01`, SecretSchema, secret, true},
		{"value group", `state:(ENABLED OR DISABLED)`, VersionSchema, version, true},
		{"value group misses", `state:(DISABLED OR DESTROYED)`, VersionSchema, version, false},
		{"state and time", `state:ENABLED AND destroy_time>2021-01-01`, VersionSchema, version, true},
		{"empty", ``, SecretSchema, secret, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, err := ParseFilter(tc.filter, tc.schema)
			if err != nil {
				t.Fatal(err)
			}
			if got := f.Match(tc.res); got != tc.want {
				t.Errorf("%q matched %v, want %v", tc.filter, got, tc.want)
			}
		})
	}
}

func TestParseFilterErrors(t *testing.T) {
	for filter, want := range map[string]string{
		`nope=1`:                     `unknown field "nope"`,
		`name`:                       "expected an operator",
		`name:`:                      "expected a value",
		`create_time>yesterday`:      "needs a timestamp",
		`rotation.rotation_period>3`: "needs a duration",
		`(name:a`:                    "missing )",
		`name:"open`:                 "unterminated",
		`name:a )`:                   "unexpected",
		`state=ENABLED`:              `unknown field "state"`, // a version field
	} {
		_, err := ParseFilter(filter, SecretSchema)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: error %v, want one with %q", filter, err, want)
		}
	}
}
