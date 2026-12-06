package main

import "fmt"

func init() {
	examples = append(examples, []example{
		{
			dir: "spanner", files: []string{"main.tf"}, resources: 6, docker: true,
			// Importing the database would cause the provider to replay its DDL.
			// Applying after the instance import exercises UpdateInstance when
			// the provider restores labels.
			imports: []importCheck{
				{"google_spanner_backup_schedule.daily", "projects/my-project/instances/main/databases/shop/backupSchedules/daily", []string{`"604800s"`}},
				{"google_spanner_instance_config.custom", "projects/my-project/instanceConfigs/custom-nam3", []string{`"nam3"`}},
				{"google_spanner_instance.main", "my-project/main", []string{`"Main"`, `"projects/my-project/instanceConfigs/regional-europe-west1"`}},
			},
			applyAfterImport: true,
			leftURL: func(base int) string {
				return fmt.Sprintf("http://localhost:%d/v1/projects/my-project/instances", spannerPort(base))
			},
			listKey:      "instances",
			afterApply:   checkSpanner,
			afterRestart: checkSpannerRows,
		},
		{
			dir: "bigtable", files: []string{"main.tf"}, resources: 8, docker: true,
			imports: []importCheck{
				{"google_bigtable_app_profile.serving", "projects/my-project/instances/orders-bt/appProfiles/serving", []string{`"orders-bt-a"`, "allow_transactional_writes = true"}},
				{"google_bigtable_authorized_view.users", "projects/my-project/instances/orders-bt/tables/events/authorizedViews/users", []string{`"cf1"`}},
				{"google_bigtable_table.events", "projects/my-project/instances/orders-bt/tables/events", []string{`"cf1"`, `"cf2"`}},
			},
			applyAfterImport: true,
			leftURL: func(base int) string {
				return fmt.Sprintf("http://localhost:%d/v2/projects/my-project/instances", base+portIndex("bigtable"))
			},
			listKey:      "instances",
			afterApply:   checkBigtable,
			afterRestart: checkBigtableRows,
		},
	}...)
}
