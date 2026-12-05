package artifactregistry

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/artifactregistry/apiv1/artifactregistrypb"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

func days(n int) *durationpb.Duration { return durationpb.New(time.Duration(n) * 24 * time.Hour) }

func (e *env) step(d time.Duration) {
	e.clock.mu.Lock()
	e.clock.t = e.clock.t.Add(d)
	e.clock.mu.Unlock()
}

func (e *env) tick() {
	e.t.Helper()
	if err := e.svc.Tick(); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) versionIDs(pkg string) []string {
	var out []string
	for _, v := range e.versions(pkg) {
		out = append(out, v.Name[strings.LastIndex(v.Name, "/")+1:])
	}
	return out
}

// publishNPM publishes versions ten days apart on the stepped clock.
func (e *env) publishNPM(repo, pkg string, versions ...string) {
	for _, v := range versions {
		e.want("PUT", "/npm/my-project/"+repo+"/"+pkg, npmPublishBody(pkg, v, "v"+v, []byte(v)), 200)
		e.step(10 * 24 * time.Hour)
	}
}

func TestCleanupDeletesOldKeepsRecent(t *testing.T) {
	e := newEnv(t)
	e.repo("npm", &artifactregistrypb.Repository{Format: artifactregistrypb.Repository_NPM,
		CleanupPolicies: map[string]*artifactregistrypb.CleanupPolicy{
			"delete-old": {Id: "delete-old", Action: artifactregistrypb.CleanupPolicy_DELETE,
				ConditionType: &artifactregistrypb.CleanupPolicy_Condition{Condition: &artifactregistrypb.CleanupPolicyCondition{OlderThan: days(35)}}},
			"keep-two": {Id: "keep-two", Action: artifactregistrypb.CleanupPolicy_KEEP,
				ConditionType: &artifactregistrypb.CleanupPolicy_MostRecentVersions{MostRecentVersions: &artifactregistrypb.CleanupPolicyMostRecentVersions{KeepCount: ptr(int32(2))}}},
		}})
	// Published at day 0, 10, 20 and 30; it is day 40 when the last one lands.
	e.publishNPM("npm", "app", "1.0.0", "2.0.0", "3.0.0", "4.0.0")
	pkg := repoPath("npm") + "/packages/app"

	// It is day 40, and the repository is older than a day: the first run
	// deletes 1.0.0, the only version older than 35 days.
	e.tick()
	got := e.versionIDs(pkg)
	if want := []string{"2.0.0", "3.0.0", "4.0.0"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("after the first run: %v, want %v", got, want)
	}
	e.want("GET", "/npm/my-project/npm/app/-/app-1.0.0.tgz", nil, 404)

	// It doesn't run again within a day, then deletes 2.0.0 once it is older
	// than 35 days. 3.0.0 is older too, but the two newest are kept.
	e.step(12 * time.Hour)
	e.tick()
	e.step(11 * 24 * time.Hour)
	e.tick()
	if got, want := e.versionIDs(pkg), []string{"3.0.0", "4.0.0"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("after later runs: %v, want %v", got, want)
	}
	e.step(40 * 24 * time.Hour)
	e.tick()
	if got, want := e.versionIDs(pkg), []string{"3.0.0", "4.0.0"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("the two newest versions must stay: %v", got)
	}
	log, err := e.svc.CleanupLog(repoPath("npm"))
	if err != nil || len(log) != 2 || log[0].Version != pkg+"/versions/1.0.0" || log[1].DryRun {
		t.Fatalf("log: %+v %v", log, err)
	}
}

func ptr[T any](v T) *T { return &v }

func TestCleanupDoesNotRunBeforeADay(t *testing.T) {
	e := newEnv(t)
	e.repo("npm", &artifactregistrypb.Repository{Format: artifactregistrypb.Repository_NPM,
		CleanupPolicies: map[string]*artifactregistrypb.CleanupPolicy{
			"all": {Id: "all", Action: artifactregistrypb.CleanupPolicy_DELETE,
				ConditionType: &artifactregistrypb.CleanupPolicy_Condition{Condition: &artifactregistrypb.CleanupPolicyCondition{}}}}})
	e.want("PUT", "/npm/my-project/npm/app", npmPublishBody("app", "1.0.0", "latest", []byte("x")), 200)
	e.step(23 * time.Hour)
	e.tick()
	if len(e.packages("npm")) != 1 {
		t.Fatal("cleanup ran before a day passed")
	}
	e.step(2 * time.Hour)
	e.tick()
	if len(e.packages("npm")) != 0 {
		t.Fatal("cleanup didn't run after a day")
	}
}

func TestCleanupDryRunOnlyLogs(t *testing.T) {
	e := newEnv(t)
	policy := map[string]*artifactregistrypb.CleanupPolicy{
		"untagged": {Id: "untagged", Action: artifactregistrypb.CleanupPolicy_DELETE,
			ConditionType: &artifactregistrypb.CleanupPolicy_Condition{Condition: &artifactregistrypb.CleanupPolicyCondition{
				TagState: artifactregistrypb.CleanupPolicyCondition_TAGGED.Enum(), TagPrefixes: []string{"v"}, OlderThan: days(1)}}}}
	e.repo("npm", &artifactregistrypb.Repository{Format: artifactregistrypb.Repository_NPM, CleanupPolicies: policy, CleanupPolicyDryRun: true})
	e.want("PUT", "/npm/my-project/npm/app", npmPublishBody("app", "1.0.0", "v1", []byte("x")), 200)
	e.want("PUT", "/npm/my-project/npm/app", npmPublishBody("app", "2.0.0", "stable", []byte("y")), 200)
	e.step(48 * time.Hour)
	e.tick()
	pkg := repoPath("npm") + "/packages/app"
	if got := e.versionIDs(pkg); len(got) != 2 {
		t.Fatalf("a dry run deleted: %v", got)
	}
	log, _ := e.svc.CleanupLog(repoPath("npm"))
	if len(log) != 1 || !log[0].DryRun || log[0].Version != pkg+"/versions/1.0.0" {
		t.Fatalf("dry-run log: %+v", log)
	}

	// Turn the dry run off: the next run deletes what the policy matches, and only that.
	if _, err := e.client.UpdateRepository(e.ctx, &artifactregistrypb.UpdateRepositoryRequest{
		Repository: &artifactregistrypb.Repository{Name: repoPath("npm"), CleanupPolicyDryRun: false},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"cleanup_policy_dry_run"}}}); err != nil {
		t.Fatal(err)
	}
	e.step(25 * time.Hour)
	e.tick()
	if got := e.versionIDs(pkg); len(got) != 1 || got[0] != "2.0.0" {
		t.Fatalf("after the real run: %v", got)
	}
}

func TestCleanupContainerImages(t *testing.T) {
	e := newEnv(t)
	e.repo("docker", &artifactregistrypb.Repository{Format: artifactregistrypb.Repository_DOCKER,
		CleanupPolicies: map[string]*artifactregistrypb.CleanupPolicy{
			"tmp": {Id: "tmp", Action: artifactregistrypb.CleanupPolicy_DELETE,
				ConditionType: &artifactregistrypb.CleanupPolicy_Condition{Condition: &artifactregistrypb.CleanupPolicyCondition{
					TagState: artifactregistrypb.CleanupPolicyCondition_TAGGED.Enum(), TagPrefixes: []string{"tmp-"}, OlderThan: days(1)}}}}})
	for _, tag := range []string{"tmp-1", "v1"} {
		img, err := random.Image(256, 1)
		if err != nil {
			t.Fatal(err)
		}
		if err := remote.Write(e.ref("my-project/docker/app:"+tag), img); err != nil {
			t.Fatal(err)
		}
	}
	e.step(2 * 24 * time.Hour)
	e.tick()
	var tags []string
	it := e.client.ListTags(e.ctx, &artifactregistrypb.ListTagsRequest{Parent: repoPath("docker") + "/packages/app"})
	for {
		tag, err := it.Next()
		if err != nil {
			break
		}
		tags = append(tags, tag.Name[strings.LastIndex(tag.Name, "/")+1:])
	}
	if !reflect.DeepEqual(tags, []string{"v1"}) {
		t.Fatal(fmt.Sprintf("tags after cleanup: %v", tags))
	}
}
