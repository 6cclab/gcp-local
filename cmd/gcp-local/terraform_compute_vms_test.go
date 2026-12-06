package main

import "fmt"

func init() {
	examples = append(examples, example{
		dir: "compute-vms", files: []string{"main.tf"}, resources: 10,
		disableVMContainers: true,
		imports: []importCheck{
			{"google_compute_instance.vm", "projects/my-project/zones/europe-west1-b/instances/local-vm", []string{"e2-small", "vm-workload@"}},
			{"google_compute_disk.data", "projects/my-project/zones/europe-west1-b/disks/vm-data", []string{"pd-standard"}},
			{"google_compute_instance_template.worker", "projects/my-project/global/instanceTemplates/vm-worker", []string{"e2-small"}},
			{"google_compute_instance_group_manager.workers", "projects/my-project/zones/europe-west1-b/instanceGroupManagers/vm-workers", []string{"vm-worker"}},
			{"google_compute_snapshot.data", "projects/my-project/global/snapshots/vm-data-snapshot", []string{"vm-data"}},
			{"google_compute_disk.restored", "projects/my-project/zones/europe-west1-b/disks/vm-data-restored", []string{"vm-data-snapshot"}},
			{"google_compute_autoscaler.workers", "projects/my-project/zones/europe-west1-b/autoscalers/vm-workers", []string{"vm-workers"}},
		},
		leftURL: func(base int) string {
			return fmt.Sprintf("http://localhost:%d/compute/v1/projects/my-project/zones/europe-west1-b/instances", base+portIndex("compute"))
		},
		listKey: "items",
	})
}
