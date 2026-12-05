package authorization

// RDS operations with resource-scoped permissions use the names from their
// Query messages. Describe and tag operations also accept a full ARN.
func init() {
	const prefix = "arn:${Partition}:rds:${Region}:${Account}:"
	types := map[string]string{
		"DBInstance": "db", "DBCluster": "cluster", "DBSnapshot": "snapshot",
		"DBClusterSnapshot": "cluster-snapshot", "DBSubnetGroup": "subgrp",
		"DBParameterGroup": "pg", "DBClusterParameterGroup": "cluster-pg", "OptionGroup": "og",
	}
	actions := make(map[string]specification)
	for shape, kind := range types {
		member := shape + "Identifier"
		switch kind {
		case "subgrp", "pg", "cluster-pg", "og":
			member = shape + "Name"
		}
		resource := specification{Resources: map[string][]string{kind: {prefix + kind + ":${" + member + "}"}}}
		for _, verb := range []string{"Create", "Modify", "Delete", "Describe"} {
			op := verb + shape
			if verb == "Describe" {
				op += "s"
				actions[op] = specification{}
				continue
			}
			actions[op] = resource
		}
		switch kind {
		case "db":
			for _, op := range []string{"RebootDBInstance", "StartDBInstance", "StopDBInstance", "CreateDBInstanceReadReplica", "RestoreDBInstanceFromDBSnapshot"} {
				actions[op] = resource
			}
		case "cluster":
			actions["FailoverDBCluster"] = resource
			actions["RestoreDBClusterFromSnapshot"] = resource
		case "pg", "cluster-pg":
			actions["Reset"+shape] = resource
			actions["Describe"+shape[:len(shape)-len("Group")]+"s"] = resource
		case "snapshot", "cluster-snapshot":
			actions["Copy"+shape] = specification{Resources: map[string][]string{kind: {prefix + kind + ":${Source" + member + "}", prefix + kind + ":${Target" + member + "}"}}}
		}
	}
	for _, op := range []string{"DescribePendingMaintenanceActions", "DescribeDBEngineVersions", "DescribeGlobalClusters"} {
		actions[op] = specification{}
	}
	tags := specification{Resources: make(map[string][]string)}
	for _, kind := range types {
		tags.Resources[kind] = []string{prefix + kind + ":${ResourceArn}"}
	}
	for _, op := range []string{"AddTagsToResource", "ListTagsForResource", "RemoveTagsFromResource"} {
		actions[op] = tags
	}
	reference["rds"] = actions
}
