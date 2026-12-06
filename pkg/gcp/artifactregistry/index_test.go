package artifactregistry

import (
	"reflect"
	"testing"
	"time"

	"cloud.google.com/go/artifactregistry/apiv1/artifactregistrypb"
)

func TestMergeOSIndexes(t *testing.T) {
	for _, tc := range []struct {
		name      string
		identity  func(metaFile) string
		arch      string
		otherArch string
	}{
		{"apt", aptIdentity, "Architecture: amd64\n", "Architecture: arm64\n"},
		{"yum", yumIdentity, `{"Arch":"x86_64"}`, `{"Arch":"aarch64"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hi, lo := &artReq{rest: "high"}, &artReq{rest: "low"}
			file := func(version, filename, arch string) metaFile {
				return metaFile{fileRow: fileRow{Pkg: "demo", Version: version, Name: filename}, Meta: arch}
			}
			a := file("1", "first", tc.arch)
			b := file("1", "other-arch", tc.otherArch)
			c := file("2", "other-version", tc.arch)
			seen := map[string]bool{}
			got := mergeOSFiles(nil, seen, hi, []metaFile{a}, tc.identity)
			got = mergeOSFiles(got, seen, lo, []metaFile{file("1", "shadowed", tc.arch), b, c}, tc.identity)
			want := []osFile{{a, hi}, {b, lo}, {c, lo}}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("merge: %+v, want %+v", got, want)
			}
		})
	}
}

func TestMergeGoIndexes(t *testing.T) {
	hi, lo := &artReq{rest: "high"}, &artReq{rest: "low"}
	v1, v2 := versionRow{Version: "v1.0.0"}, versionRow{Version: "v2.0.0"}
	merged := map[string]goVersion{}
	mergeGoVersions(merged, hi, []versionRow{v1})
	mergeGoVersions(merged, lo, []versionRow{{Version: "v1.0.0", Description: "shadowed"}, v2})
	if want := map[string]goVersion{"v1.0.0": {v1, hi}, "v2.0.0": {v2, lo}}; !reflect.DeepEqual(merged, want) {
		t.Fatalf("merge: %+v, want %+v", merged, want)
	}
}

func TestCleanupConditionEvaluation(t *testing.T) {
	now := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
	makeCandidate := func(pkg, version string, age int, tags ...string) candidate {
		return candidate{pkg, version, now.Add(-days(age).AsDuration()), tags}
	}
	condition := &artifactregistrypb.CleanupPolicyCondition{
		TagState:    artifactregistrypb.CleanupPolicyCondition_TAGGED.Enum(),
		TagPrefixes: []string{"tmp-"}, PackageNamePrefixes: []string{"svc"}, VersionNamePrefixes: []string{"v1"},
		OlderThan: days(1), NewerThan: days(10),
	}
	first := makeCandidate("svc-app", "v1.0", 5, "stable", "tmp-1")
	keep := makeCandidate("svc-app", "v1.1", 4, "tmp-2")
	all := []candidate{first, keep,
		makeCandidate("svc-app", "v1.2", 1, "tmp-3"),
		makeCandidate("svc-app", "v1.3", 10, "tmp-4"),
		makeCandidate("svc-app", "v1.4", 4, "stable"),
		makeCandidate("svc-app", "v1.5", 4),
		makeCandidate("svc-app", "v2.0", 4, "tmp-6"),
		makeCandidate("tool", "v1.0", 4, "tmp-7"),
	}
	deletePolicy := &artifactregistrypb.CleanupPolicy{
		Action:        artifactregistrypb.CleanupPolicy_DELETE,
		ConditionType: &artifactregistrypb.CleanupPolicy_Condition{Condition: condition},
	}
	keepPolicy := &artifactregistrypb.CleanupPolicy{
		Action: artifactregistrypb.CleanupPolicy_KEEP,
		ConditionType: &artifactregistrypb.CleanupPolicy_Condition{Condition: &artifactregistrypb.CleanupPolicyCondition{
			VersionNamePrefixes: []string{"v1.1"},
		}},
	}
	policies := map[string]*artifactregistrypb.CleanupPolicy{"delete": deletePolicy, "keep": keepPolicy}
	if got := cleanupVersions(policies, all, now); !reflect.DeepEqual(got, []candidate{first}) {
		t.Fatalf("cleanup: %+v", got)
	}
	policies["keep"] = &artifactregistrypb.CleanupPolicy{
		Action: artifactregistrypb.CleanupPolicy_KEEP,
		ConditionType: &artifactregistrypb.CleanupPolicy_MostRecentVersions{MostRecentVersions: &artifactregistrypb.CleanupPolicyMostRecentVersions{
			KeepCount: ptr(int32(1)), PackageNamePrefixes: []string{"svc"},
		}},
	}
	if got := cleanupVersions(policies, all[:2], now); !reflect.DeepEqual(got, []candidate{first}) {
		t.Fatalf("keep most recent: %+v", got)
	}
}
