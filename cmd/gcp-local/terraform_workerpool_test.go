package main

import "fmt"

func init() {
	examples = append(examples, example{
		dir: "workerpool", files: []string{"main.tf"}, resources: 1, docker: true,
		imports: []importCheck{{"google_cloud_run_v2_worker_pool.workers", "projects/my-project/locations/europe-west1/workerPools/background-workers",
			[]string{`"alpine:3.20"`, "manual_instance_count = 2"}}},
		applyAfterImport: true,
		leftURL: func(base int) string {
			return fmt.Sprintf("http://localhost:%d/v2/projects/my-project/locations/europe-west1/workerPools", base+6)
		},
		listKey: "workerPools",
	})
}
