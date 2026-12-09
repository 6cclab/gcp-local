package rds

import (
	"encoding/base64"
	"os"
	"slices"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
	"github.com/6cclab/stackyard/pkg/local"
)

type apiResource struct{ single, list string }

var resourceAPI = map[string]apiResource{
	"db": {"DBInstance", "DBInstances"}, "cluster": {"DBCluster", "DBClusters"},
	"snapshot": {"DBSnapshot", "DBSnapshots"}, "cluster-snapshot": {"DBClusterSnapshot", "DBClusterSnapshots"},
	"pg": {"DBParameterGroup", "DBParameterGroups"}, "cluster-pg": {"DBClusterParameterGroup", "DBClusterParameterGroups"},
	"subgrp": {"DBSubnetGroup", "DBSubnetGroups"}, "og": {"OptionGroup", "OptionGroupsList"},
}

func (q session) call(op string, in fields) (fields, error) {
	switch op {
	case "CreateDBInstanceReadReplica":
		return q.replica(in)
	case "RestoreDBInstanceFromDBSnapshot":
		return q.restore("db", in)
	case "RestoreDBClusterFromSnapshot":
		return q.restore("cluster", in)
	case "CopyDBSnapshot":
		return q.copySnapshot("snapshot", in)
	case "CopyDBClusterSnapshot":
		return q.copySnapshot("cluster-snapshot", in)
	case "RebootDBInstance", "StartDBInstance", "StopDBInstance", "FailoverDBCluster":
		kind := "db"
		if op == "FailoverDBCluster" {
			kind = "cluster"
		}
		r, err := q.get(kind, in.str(identifiers[kind]))
		if err != nil {
			return nil, err
		}
		return q.lifecycle(r, op, in)
	case "DescribeDBParameters", "DescribeDBClusterParameters", "ResetDBParameterGroup", "ResetDBClusterParameterGroup":
		kind := "pg"
		if strings.Contains(op, "Cluster") {
			kind = "cluster-pg"
		}
		return q.parameters(kind, op, in)
	case "AddTagsToResource", "ListTagsForResource", "RemoveTagsFromResource":
		return q.tags(op, in)
	case "DescribePendingMaintenanceActions", "DescribeGlobalClusters":
		return fields{}, nil
	case "DescribeDBEngineVersions":
		return engineVersions(in)
	}
	for kind, api := range resourceAPI {
		switch op {
		case "Create" + api.single:
			switch kind {
			case "db", "cluster":
				return q.create(kind, in, nil, "")
			case "snapshot", "cluster-snapshot":
				source := "db"
				if kind == "cluster-snapshot" {
					source = "cluster"
				}
				r, err := q.get(source, in.str(identifiers[source]))
				if err != nil {
					return nil, err
				}
				if !ownsServer(r) {
					return nil, invalid("Create a cluster snapshot for an Aurora DB instance.")
				}
				return q.makeSnapshot(r, in.str(identifiers[kind]), in["Tags"])
			default:
				return q.createGroup(kind, in)
			}
		case "Describe" + api.list, "Describe" + api.single + "s":
			return q.describe(kind, in)
		case "Modify" + api.single, "Modify" + api.single + "s":
			r, err := q.get(kind, in.str(identifiers[kind]))
			if err != nil {
				return nil, err
			}
			if kind == "db" || kind == "cluster" {
				return q.modify(r, in)
			}
			return q.modifyGroup(r, in)
		case "Delete" + api.single:
			r, err := q.get(kind, in.str(identifiers[kind]))
			if err != nil {
				return nil, err
			}
			switch kind {
			case "db", "cluster":
				return q.deleteServer(r, in)
			case "snapshot", "cluster-snapshot":
				if err := os.RemoveAll(q.dir(r)); err != nil {
					return nil, err
				}
				r.Status = "deleted"
				if err := q.erase(r); err != nil {
					return nil, err
				}
				return q.result(r)
			default:
				return nil, q.deleteGroup(r)
			}
		}
	}
	return nil, protocol.Errorf(400, "InvalidAction", "Unknown RDS operation %s.", op)
}

func (q session) result(r *resource) (fields, error) {
	value, err := q.render(r)
	if err != nil {
		return nil, err
	}
	return fields{resourceAPI[r.Kind].single: value}, nil
}

func listMaps(data any) []fields {
	if data == nil {
		return nil
	}
	var out []fields
	_ = convert(data, &out)
	return out
}

func listStrings(data any) []string {
	if data == nil {
		return nil
	}
	var out []string
	_ = convert(data, &out)
	return out
}

func groupARN(kind string) string {
	switch kind {
	case "pg":
		return "DBParameterGroupArn"
	case "cluster-pg":
		return "DBClusterParameterGroupArn"
	case "subgrp":
		return "DBSubnetGroupArn"
	case "og":
		return "OptionGroupArn"
	case "snapshot":
		return "DBSnapshotArn"
	case "cluster-snapshot":
		return "DBClusterSnapshotArn"
	case "db":
		return "DBInstanceArn"
	case "cluster":
		return "DBClusterArn"
	}
	return ""
}

func (q session) render(r *resource) (fields, error) {
	out := fields{}
	for k, v := range r.Data {
		out[k] = v
	}
	out[groupARN(r.Kind)] = r.arn(q.account)
	out["TagList"] = r.Data["Tags"]
	out["IAMDatabaseAuthenticationEnabled"] = r.Data.flag("EnableIAMDatabaseAuthentication")
	switch r.Kind {
	case "db", "cluster":
		if out["EnabledCloudwatchLogsExports"] == nil {
			out["EnabledCloudwatchLogsExports"] = r.Data["EnableCloudwatchLogsExports"]
		}
		if out["PerformanceInsightsEnabled"] == nil {
			out["PerformanceInsightsEnabled"] = r.Data["EnablePerformanceInsights"]
		}

		var vpcs []fields
		for _, id := range listStrings(r.Data["VpcSecurityGroupIds"]) {
			vpcs = append(vpcs, fields{"VpcSecurityGroupId": id, "Status": "active"})
		}
		out["VpcSecurityGroups"] = vpcs
		out["PendingModifiedValues"] = nil
		if len(r.Pending) > 0 {
			pending := fields{}
			for key, value := range r.Pending {
				if key != "MasterUserPassword" {
					pending[key] = value
				}
			}
			if r.Pending.str("MasterUserPassword") != "" {
				pending["MasterUserPassword"] = "****"
			}
			out["PendingModifiedValues"] = pending
		}
		rows, err := q.resources("db")
		if err != nil {
			return nil, err
		}
		if r.Kind == "cluster" {
			out["Status"] = r.Status
			out["Endpoint"], out["ReaderEndpoint"], out["Port"] = "localhost", "localhost", r.Port
			out["DBClusterParameterGroup"] = q.parameterGroupName(r, "cluster-pg")
			out["DBSubnetGroup"] = fallback(r.Data.str("DBSubnetGroupName"), "default")
			out["ClusterCreateTime"] = r.Created
			out["DbClusterResourceId"] = "cluster-" + local.StateKey(r.arn(q.account))
			var members []fields
			for _, db := range rows {
				if db.Data.str("DBClusterIdentifier") == r.Name {
					members = append(members, fields{"DBInstanceIdentifier": db.Name, "IsClusterWriter": db.Name == r.Data.str("_Writer"), "PromotionTier": db.Data.number("PromotionTier"), "DBClusterParameterGroupStatus": "in-sync"})
				}
			}
			out["DBClusterMembers"] = members
		} else {
			out["DBInstanceStatus"] = r.Status
			out["InstanceCreateTime"] = r.Created
			out["DbiResourceId"] = "db-" + local.StateKey(r.arn(q.account))
			out["DbInstancePort"] = r.Data.number("Port")

			port := r.Port
			if clusterID := r.Data.str("DBClusterIdentifier"); clusterID != "" {
				cluster, err := q.get("cluster", clusterID)
				if err != nil {
					return nil, err
				}
				port = cluster.Port
				out["EngineVersion"] = cluster.Data.str("EngineVersion")
			}
			out["Endpoint"] = fields{"Address": "localhost", "Port": port, "HostedZoneId": "ZLOCALRDS"}
			group := q.parameterGroupName(r, "pg")
			status := "in-sync"
			if r.Data.flag("_PendingParameters") {
				status = "pending-reboot"
			}
			out["DBParameterGroups"] = []fields{{"DBParameterGroupName": group, "ParameterApplyStatus": status}}
			option := fallback(r.Data.str("OptionGroupName"), "default:"+family(r.Data.str("Engine"), r.Data.str("EngineVersion")))
			out["OptionGroupMemberships"] = []fields{{"OptionGroupName": option, "Status": "in-sync"}}
			subnet := fallback(r.Data.str("DBSubnetGroupName"), "default")
			out["DBSubnetGroup"] = fields{"DBSubnetGroupName": subnet, "SubnetGroupStatus": "Complete"}
			if subnet != "default" {
				g, err := q.get("subgrp", subnet)
				if err != nil {
					return nil, err
				}
				value, err := q.render(g)
				if err != nil {
					return nil, err
				}
				out["DBSubnetGroup"] = value
			}
			var replicas []string
			for _, db := range rows {
				if db.Data.str("ReadReplicaSourceDBInstanceIdentifier") == r.Name {
					replicas = append(replicas, db.Name)
				}
			}
			out["ReadReplicaDBInstanceIdentifiers"] = replicas
		}
	case "snapshot", "cluster-snapshot":
		out["Status"], out["Port"], out["SnapshotCreateTime"], out["PercentProgress"] = r.Status, r.Port, r.Created, 100
	case "subgrp":
		out["SubnetGroupStatus"] = "Complete"
		out["VpcId"] = "vpc-local"
		out["SupportedNetworkTypes"] = []string{"IPV4"}
		var subnets []fields
		for i, id := range listStrings(r.Data["SubnetIds"]) {
			subnets = append(subnets, fields{"SubnetIdentifier": id, "SubnetStatus": "Active", "SubnetAvailabilityZone": fields{"Name": r.Region + string(rune('a'+i%3))}})
		}
		out["Subnets"] = subnets
	case "og":
		out["AllowsVpcAndNonVpcInstanceMemberships"] = true
	}
	return out, nil
}

func fallback(value, def string) string {
	if value == "" {
		return def
	}
	return value
}

func (q session) describe(kind string, in fields) (fields, error) {
	var rows []*resource
	name := in.str(identifiers[kind])
	if name != "" {
		row, err := q.get(kind, name)
		if err != nil {
			return nil, err
		}
		rows = []*resource{row}
	} else {
		var err error
		rows, err = q.resources(kind)
		if err != nil {
			return nil, err
		}
	}
	marker, limit, err := page(in)
	if err != nil {
		return nil, err
	}
	out := []fields{}
	next := ""
	for _, r := range rows {
		if r.Name <= marker {
			continue
		}
		value, err := q.render(r)
		if err != nil {
			return nil, err
		}
		match, err := matches(kind, r, value, in)
		if err != nil {
			return nil, err
		}
		if !match {
			continue
		}
		if len(out) == limit {
			next = pageMarker(out[len(out)-1].str(identifiers[kind]))
			break
		}
		out = append(out, value)
	}
	result := fields{resourceAPI[kind].list: out}
	if next != "" {
		result["Marker"] = next
	}
	return result, nil
}

func matches(kind string, r *resource, out, in fields) (bool, error) {
	for _, k := range []string{"DBInstanceIdentifier", "DBClusterIdentifier", "SnapshotType", "EngineName", "MajorEngineVersion", "DbiResourceId", "DbClusterResourceId"} {
		if k != identifiers[kind] && in.str(k) != "" && in.str(k) != out.str(k) {
			return false, nil
		}
	}
	for _, filter := range listMaps(in["Filters"]) {
		name := filter.str("Name")
		var actual string
		switch name {
		case "engine":
			actual = r.Data.str("Engine")
		case "db-instance-id":
			actual = r.Data.str("DBInstanceIdentifier")
		case "db-cluster-id":
			actual = r.Data.str("DBClusterIdentifier")
		case "dbi-resource-id":
			actual = out.str("DbiResourceId")
		case "db-cluster-resource-id":
			actual = out.str("DbClusterResourceId")
		case "db-snapshot-id":
			actual = r.Data.str("DBSnapshotIdentifier")
		case "db-cluster-snapshot-id":
			actual = r.Data.str("DBClusterSnapshotIdentifier")
		case "snapshot-type":
			actual = r.Data.str("SnapshotType")
		case "domain":
			return false, nil
		default:
			return false, invalid("Unrecognized filter name: %s.", name)
		}
		if !slices.ContainsFunc(listStrings(filter["Values"]), func(v string) bool {
			if strings.HasSuffix(name, "-id") {
				return actual != "" && identifier(v) == strings.ToLower(actual)
			}
			return v == actual
		}) {
			return false, nil
		}
	}
	return true, nil
}

func pageMarker(name string) string { return base64.RawURLEncoding.EncodeToString([]byte(name)) }

func page(in fields) (string, int, error) {
	limit := in.number("MaxRecords")
	if limit == 0 {
		limit = 100
	}
	if limit < 20 || limit > 100 {
		return "", 0, invalid("MaxRecords must be between 20 and 100.")
	}
	marker, err := base64.RawURLEncoding.DecodeString(in.str("Marker"))
	if err != nil {
		return "", 0, invalid("Invalid marker.")
	}
	return string(marker), limit, nil
}

func engineVersions(in fields) (fields, error) {
	var out []fields
	var keys []string
	for key := range engines {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	for _, engine := range keys {
		if filter := in.str("Engine"); filter != "" && engine != filter {
			continue
		}
		for i, v := range engines[engine] {
			if in.flag("DefaultOnly") && i != 0 {
				continue
			}
			if filter := in.str("EngineVersion"); filter != "" && v.version != filter && !strings.HasPrefix(v.version, filter+".") {
				continue
			}
			f := family(engine, v.version)
			if filter := in.str("DBParameterGroupFamily"); filter != "" && f != filter {
				continue
			}
			out = append(out, fields{"Engine": engine, "EngineVersion": v.version, "DBParameterGroupFamily": f, "DBEngineDescription": engine, "DBEngineVersionDescription": v.version, "Status": "available"})
		}
	}
	return fields{"DBEngineVersions": out}, nil
}

func (q session) tags(op string, in fields) (fields, error) {
	arn := in.str("ResourceName")
	parts := strings.Split(arn, ":")
	if len(parts) != 7 || parts[0] != "arn" || parts[1] != "aws" || parts[2] != "rds" || parts[3] != q.region || parts[4] != q.account || identifiers[parts[5]] == "" {
		return nil, invalid("Invalid RDS resource ARN: %s.", arn)
	}
	r, err := q.get(parts[5], parts[6])
	if err != nil {
		return nil, err
	}
	tags := listMaps(r.Data["Tags"])
	if op == "ListTagsForResource" {
		return fields{"TagList": tags}, nil
	}
	for _, tag := range listMaps(in["Tags"]) {
		tags = slices.DeleteFunc(tags, func(old fields) bool { return old.str("Key") == tag.str("Key") })
		tags = append(tags, tag)
	}
	for _, key := range listStrings(in["TagKeys"]) {
		tags = slices.DeleteFunc(tags, func(old fields) bool { return old.str("Key") == key })
	}
	r.Data["Tags"] = tags
	return nil, q.save(r)
}
