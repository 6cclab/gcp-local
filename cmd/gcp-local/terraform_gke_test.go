package main

import "fmt"

func init() {
	const cluster = "projects/my-project/locations/europe-west1-b/clusters/local-cluster"
	examples = append(examples, example{
		dir: "gke", files: []string{"main.tf"}, resources: 7, docker: true,
		imports: []importCheck{
			{"google_container_cluster.local", cluster, []string{`"local-cluster"`, "cluster_ca_certificate"}},
			{"google_container_node_pool.workers", cluster + "/nodePools/workers", []string{`"workers"`, `"NO_SCHEDULE"`}},
			{"google_service_account_iam_member.workload_identity", "projects/my-project/serviceAccounts/gke-demo@my-project.iam.gserviceaccount.com roles/iam.workloadIdentityUser serviceAccount:my-project.svc.id.goog[gke-demo/demo]", []string{"roles/iam.workloadIdentityUser"}},
		},
		leftURL: func(base int) string {
			return fmt.Sprintf("http://localhost:%d/v1/projects/my-project/locations/-/clusters", base+portIndex("gke"))
		},
		listKey: "clusters",
		// The provider enables deletion protection on import. Reapply the
		// example configuration before destroying the imported cluster.
		applyAfterImport: true,
	})
}
