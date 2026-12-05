package registry

import "testing"

func TestParsePath(t *testing.T) {
	for _, tc := range []struct {
		path string
		want Path
	}{
		{"/v2/team/blobs/app/manifests/latest", Path{"team/blobs/app", "manifests", "latest"}},
		{"/v2/team/app/blobs/uploads/", Path{"team/app", "uploads", ""}},
		{"/v2/team/app/blobs/uploads/id", Path{"team/app", "uploads", "id"}},
		{"/v2/team/app/blobs/sha256:123", Path{"team/app", "blobs", "sha256:123"}},
		{"/v2/team/app/tags/list", Path{"team/app", "tags", ""}},
		{"/v2/team/../app/tags/list", Path{}},
		{"/v2/team/app/tags/no", Path{}},
	} {
		got, ok := ParsePath(tc.path)
		if got != tc.want || ok != (tc.want != Path{}) {
			t.Errorf("%q = %+v, %t, want %+v", tc.path, got, ok, tc.want)
		}
	}
}
