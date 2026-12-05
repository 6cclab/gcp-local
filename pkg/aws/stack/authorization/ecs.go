package authorization

func init() {
	const prefix = "arn:${Partition}:ecs:${Region}:${Account}:"
	table := map[string]specification{}
	add := func(resource string, templates []string, operations ...string) {
		for _, name := range operations {
			spec := table[name]
			if resource != "" {
				if spec.Resources == nil {
					spec.Resources = map[string][]string{}
				}
				spec.Resources[resource] = templates
			}
			table[name] = spec
		}
	}
	add("", nil, "ListClusters", "ListTaskDefinitions", "ListTaskDefinitionFamilies",
		"RegisterTaskDefinition", "DeregisterTaskDefinition", "ListAccountSettings",
		"PutAccountSetting", "PutAccountSettingDefault", "DeleteAccountSetting")
	add("cluster", []string{prefix + "cluster/${ClusterName}"},
		"CreateCluster", "DescribeClusters", "DeleteCluster", "UpdateCluster", "UpdateClusterSettings",
		"PutClusterCapacityProviders", "ListServices", "ListTasks")
	add("task-definition", []string{prefix + "task-definition/${TaskDefinitionName}"},
		"DescribeTaskDefinition", "DeleteTaskDefinitions", "RunTask", "StartTask")
	add("task", []string{prefix + "task/${ClusterName}/${TaskID}"},
		"DescribeTasks", "StopTask", "ExecuteCommand")
	add("service", []string{prefix + "service/${ClusterName}/${ServiceName}"},
		"CreateService", "DescribeServices", "UpdateService", "DeleteService")
	add("capacity-provider", []string{prefix + "capacity-provider/${ProviderName}"},
		"CreateCapacityProvider", "DescribeCapacityProviders", "UpdateCapacityProvider", "DeleteCapacityProvider")
	add("taggable", []string{prefix + "cluster/${ClusterName}", prefix + "service/${ClusterName}/${ServiceName}",
		prefix + "task/${ClusterName}/${TaskID}", prefix + "task-definition/${TaskDefinitionName}",
		prefix + "capacity-provider/${ProviderName}"}, "TagResource", "UntagResource", "ListTagsForResource")
	reference["ecs"] = table
}
