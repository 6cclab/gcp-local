package ecr

import (
	"slices"
	"testing"
	"time"
)

func TestRepositoryURIName(t *testing.T) {
	for _, tc := range []struct {
		name  string
		want  repoRef
		valid bool
	}{
		{"team/service", repoRef{"000000000000", "us-east-1", "team/service"}, true},
		{"123456789012/eu-west-1/team/service", repoRef{"123456789012", "eu-west-1", "team/service"}, true},
		{"123456789012/eu-west-1", repoRef{}, false},
		{"123456789012/wrong/team/service", repoRef{}, false},
		{"Team/service", repoRef{}, false},
		{"team/../service", repoRef{}, false},
		{"team/service:latest", repoRef{}, false},
	} {
		got, ok := parseName(tc.name, "000000000000", "us-east-1")
		if ok != tc.valid || ok && got != tc.want {
			t.Errorf("%q = %+v, %t, want %+v, %t", tc.name, got, ok, tc.want, tc.valid)
		}
	}
}

func TestLifecycleEvaluation(t *testing.T) {
	now := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
	daysAgo := func(n int) time.Time { return now.AddDate(0, 0, -n) }
	images := []lifecycleImage{
		{Digest: "new", Tags: []string{"prod-main", "stable-v1"}, Pushed: daysAgo(1)},
		{Digest: "prior", Tags: []string{"prod-main", "stable-v0"}, Pushed: daysAgo(2)},
		{Digest: "index", Tags: []string{"prod-main"}, Pushed: daysAgo(1), Children: []string{"child"}},
		{Digest: "child", Pushed: daysAgo(9)},
		{Digest: "untagged", Pushed: daysAgo(5)},
		{Digest: "boundary", Pushed: daysAgo(3)},
		{Digest: "other", Tags: []string{"develop"}, Pushed: daysAgo(6)},
	}
	policy, err := decodePolicy(`{"rules":[
  {"rulePriority":3,"selection":{"tagStatus":"any","countType":"imageCountMoreThan","countNumber":2},"action":{"type":"expire"}},
  {"rulePriority":1,"selection":{"tagStatus":"tagged","tagPrefixList":["prod","stable"],"countType":"imageCountMoreThan","countNumber":1},"action":{"type":"expire"}},
  {"rulePriority":2,"selection":{"tagStatus":"untagged","countType":"sinceImagePushed","countUnit":"days","countNumber":3},"action":{"type":"expire"}}
 ]}`)
	if err != nil {
		t.Fatal(err)
	}
	results := evaluateLifecycle(policy, images, now)
	var digests []string
	var priorities []int
	for _, result := range results {
		digests = append(digests, result.Digest)
		priorities = append(priorities, result.Priority)
	}
	if !slices.Equal(digests, []string{"prior", "untagged", "other"}) || !slices.Equal(priorities, []int{1, 2, 3}) {
		t.Fatalf("expiration: %v from rules %v", digests, priorities)
	}
	if images[0].Digest != "new" || policy.Rules[0].Priority != 3 {
		t.Fatal("evaluator mutated its input")
	}
}
