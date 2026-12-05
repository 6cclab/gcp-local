package iamcondition

import (
	"testing"
	"time"
)

func TestMatch(t *testing.T) {
	a := Attributes{
		Time:                 time.Date(2026, time.December, 4, 16, 0, 0, 0, time.UTC),
		Name:                 "projects/123/secrets/prod-db/versions/latest",
		Service:              "secretmanager.googleapis.com",
		Type:                 "secretmanager.googleapis.com/SecretVersion",
		ModifiedGrantsByRole: []string{"roles/pubsub.publisher"},
	}
	for _, tc := range []struct {
		expression string
		want       bool
	}{
		{"request.time >= timestamp('2026-12-04T15:00:00Z') && request.time < timestamp('2026-12-04T17:00:00Z')", true},
		{"request.time < timestamp('2026-12-04T16:00:00Z')", false},
		{"request.time.getHours('America/New_York') == 11 && request.time.getDayOfWeek('America/New_York') == 5", true},
		{"resource.name.startsWith('projects/123/secrets/prod-') && resource.name.endsWith('/latest')", true},
		{"resource.name.extract('/secrets/{secret}/versions/') == 'prod-db'", true},
		{"resource.name.startsWith('projects/123/secrets/dev-')", false},
		{"resource.type == 'secretmanager.googleapis.com/SecretVersion' && resource.service == 'secretmanager.googleapis.com'", true},
		{"resource.matchTag('123/env', 'prod') || resource.matchTagId('tagKeys/1', 'tagValues/2')", false},
		{"api.getAttribute('iam.googleapis.com/modifiedGrantsByRole', []).hasOnly(['roles/pubsub.publisher'])", true},
		{"api.getAttribute('iam.googleapis.com/modifiedGrantsByRole', []).hasOnly(['roles/pubsub.viewer'])", false},
		{"request.time < timestamp('invalid')", false},
	} {
		t.Run(tc.expression, func(t *testing.T) {
			if err := Validate(tc.expression, false); err != nil {
				t.Fatal(err)
			}
			if got := Match(tc.expression, a, false); got != tc.want {
				t.Errorf("Match = %t, want %t", got, tc.want)
			}
		})
	}
	if Match("resource.matchTag('123/env', 'prod')", a, true) || !Match("invalid.attribute", a, true) {
		t.Error("deny conditions must skip false and apply on errors")
	}
}
