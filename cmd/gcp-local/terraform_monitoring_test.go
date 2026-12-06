package main

func init() {
	for i := range examples {
		if examples[i].dir == "monitoring" {
			examples[i].files = append(examples[i].files, "advanced.tf")
			examples[i].resources += 3
			examples[i].imports = append(examples[i].imports, importCheck{
				"google_monitoring_monitored_project.warehouse",
				"locations/global/metricsScopes/my-project/projects/warehouse",
				[]string{"locations/global/metricsScopes/"},
			})
			break
		}
	}
}
