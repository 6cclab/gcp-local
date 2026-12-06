package main

import "fmt"

func init() {
	examples = append(examples,
		example{
			dir: "secretmanager", files: []string{"main.tf"}, resources: 5,
			imports: []importCheck{
				{"google_secret_manager_secret.rotating", "projects/my-project/secrets/rotating-password",
					[]string{`"rotating-password"`, "rotation_period", "2592000s", "version_destroy_ttl", "86400s", "secret-events"}},
				{"google_secret_manager_regional_secret.regional", "projects/my-project/locations/europe-west1/secrets/regional-token",
					[]string{`"regional-token"`, "europe-west1", "7776000s", "172800s"}},
			},
			leftURL: func(base int) string {
				return fmt.Sprintf("http://localhost:%d/v1/projects/my-project/secrets", base+portIndex("secretmanager"))
			},
			listKey: "secrets",
		},
		example{
			dir: "iam-federation", files: []string{"main.tf"}, resources: 4,
			imports: []importCheck{
				{"google_iam_workload_identity_pool.ci", "projects/my-project/locations/global/workloadIdentityPools/ci-pool", []string{`"ci-pool"`, `"CI"`}},
				{"google_iam_workload_identity_pool_provider.github", "projects/my-project/locations/global/workloadIdentityPools/ci-pool/providers/github",
					[]string{"token.actions.githubusercontent.com", "api://ci", "assertion.repository.startsWith"}},
			},
			// Pools, not service accounts: other examples leave accounts in
			// my-project (Compute's default one). Deleted pools are listed
			// only with showDeleted, as at Google.
			leftURL: func(base int) string {
				return fmt.Sprintf("http://localhost:%d/v1/projects/my-project/locations/global/workloadIdentityPools", base+portIndex("iam"))
			},
			listKey: "workloadIdentityPools",
		})
}
