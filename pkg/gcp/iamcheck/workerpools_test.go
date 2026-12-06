package iamcheck

import "testing"

// Worker pool methods ask for Google's run.workerpools.* permissions, which
// roles/run.admin holds.
func TestWorkerPoolPermissions(t *testing.T) {
	for method, want := range map[string]string{
		"google.cloud.run.v2.WorkerPools.CreateWorkerPool": "run.workerpools.create",
		"google.cloud.run.v2.WorkerPools.DeleteWorkerPool": "run.workerpools.delete",
	} {
		if perms, ok := MethodPermissions(method); !ok || len(perms) != 1 || perms[0] != want {
			t.Errorf("%s: %v %v, want %s", method, perms, ok, want)
		}
	}
	mt, _ := lookup("google.cloud.run.v2.WorkerPools.SetIamPolicy")
	if got := mt.permissionFor("projects/p/locations/l/workerPools/w"); got != "run.workerpools.setIamPolicy" {
		t.Errorf("SetIamPolicy: %s", got)
	}
	if !roleHas("roles/run.admin", "run.workerpools.create") {
		t.Error("roles/run.admin lacks worker pool permissions")
	}
}
