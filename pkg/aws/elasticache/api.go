package elasticache

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

func (s *Service) call(ctx context.Context, sc scope, action string, in fields) (fields, error) {
	switch action {
	case "ListTagsForResource", "AddTagsToResource", "RemoveTagsFromResource":
		return s.tags(sc, action, in)
	case "CreateSnapshot", "CopySnapshot":
		return s.createSnapshot(sc, action, in)
	case "DescribeCacheEngineVersions":
		return engineVersions(in), nil
	case "DescribeCacheParameters", "DescribeEngineDefaultParameters":
		return s.describeParameters(sc, action, in)
	case "ModifyCacheParameterGroup", "ResetCacheParameterGroup":
		return s.changeParameters(ctx, sc, action, in)
	case "AuthorizeCacheSecurityGroupIngress", "RevokeCacheSecurityGroupIngress":
		return s.securityIngress(sc, action, in)
	case "IncreaseReplicaCount", "DecreaseReplicaCount", "TestFailover", "RebootCacheCluster":
		return s.changeTopology(sc, action, in)
	}
	for kind, info := range kinds {
		id := strings.ToLower(in.str(info.id))
		switch action {
		case "Describe" + info.plural:
			return s.describe(sc, kind, id, in)
		case "Create" + info.singular:
			r, err := s.create(sc, kind, id, in)
			if err != nil {
				return nil, err
			}
			if err := s.prepareCreate(sc, r); err != nil {
				return nil, err
			}
			if err := sc.save(r); err != nil {
				return nil, err
			}
			return s.wrapped(sc, r, in), nil
		case "Modify" + info.singular:
			r, err := sc.require(kind, id)
			if err != nil {
				return nil, err
			}
			if err := s.modify(ctx, sc, r, in); err != nil {
				return nil, err
			}
			if err := sc.save(r); err != nil {
				return nil, err
			}
			if kind == "user" || kind == "usergroup" {
				return s.view(sc, r, in), nil
			}
			return s.wrapped(sc, r, in), nil
		case "Delete" + info.singular:
			r, err := sc.require(kind, id)
			if err != nil {
				return nil, err
			}
			if err := s.prepareDelete(sc, r, in); err != nil {
				return nil, err
			}
			if r.Job != "" {
				err = sc.save(r)
			} else {
				err = sc.remove(r)
			}
			if err != nil {
				return nil, err
			}
			if kind == "user" || kind == "usergroup" {
				return s.view(sc, r, in), nil
			}
			return s.wrapped(sc, r, in), nil
		}
	}
	return nil, protocol.Errorf(http.StatusBadRequest, "InvalidAction", "Unknown action %s", action)
}

func (s *Service) prepareCreate(sc scope, r *resource) error {
	f := r.Spec
	if isCache(r.Kind) {
		if r.Kind == "replicationgroup" {
			f["Description"] = f.str("ReplicationGroupDescription")
			if f.str("Description") == "" {
				return invalid("ReplicationGroupDescription is required.")
			}
		}
		if err := s.prepareCache(sc, r); err != nil {
			return err
		}
		s.schedule(r, "creating", "create")
	}
	switch r.Kind {
	case "parametergroup":
		if f.str("CacheParameterGroupFamily") == "" {
			return invalid("CacheParameterGroupFamily is required.")
		}
	case "subnetgroup":
		if len(f.list("SubnetIds")) == 0 {
			return invalid("At least one subnet is required.")
		}
	case "user", "usergroup":
		if err := validateACL(sc, r); err != nil {
			return err
		}
		s.schedule(r, "creating", "create")
	}
	return nil
}

func (s *Service) prepareDelete(sc scope, r *resource, in fields) error {
	if r.Job != "" || r.Status == "snapshotting" {
		return invalidState(r)
	}
	if r.Kind == "user" || r.Kind == "usergroup" || r.Kind == "parametergroup" || r.Kind == "subnetgroup" {
		if err := checkUnused(sc, r); err != nil {
			return err
		}
	}
	if name := in.str("FinalSnapshotIdentifier"); name != "" && isCache(r.Kind) {
		if _, err := s.createSnapshot(sc, "CreateSnapshot", fields{"SnapshotName": name, kinds[r.Kind].id: r.ID}); err != nil {
			return err
		}
		r.Spec["PendingSnapshot"] = strings.ToLower(name)
	}
	if isCache(r.Kind) || r.Kind == "snapshot" || r.Kind == "user" || r.Kind == "usergroup" {
		s.schedule(r, "deleting", "delete")
	}
	return nil
}

func (s *Service) modify(ctx context.Context, sc scope, r *resource, in fields) error {
	if r.Job != "" || r.Status == "snapshotting" {
		return invalidState(r)
	}
	old := maps.Clone(r.Spec)
	wasClustered := clustered(r)
	oldPassword := r.password()
	for k, v := range in {
		if k != kinds[r.Kind].id && k != "ApplyImmediately" {
			r.Spec[k] = v
		}
	}
	switch r.Kind {
	case "cluster", "replicationgroup", "serverlesscache":
		if desc := in.str("ReplicationGroupDescription"); desc != "" {
			r.Spec["Description"] = desc
		}
		if in.flag("RemoveUserGroup") {
			delete(r.Spec, "UserGroupId")
		}
		if _, add := in["UserGroupIdsToAdd"]; add || len(in.list("UserGroupIdsToRemove")) != 0 {
			r.Spec["UserGroupIds"] = changeList(old.list("UserGroupIds"), in.list("UserGroupIdsToAdd"), in.list("UserGroupIdsToRemove"))
		}
		if in.str("AuthTokenUpdateStrategy") == "DELETE" {
			delete(r.Spec, "AuthToken")
		}
		if err := s.prepareCache(sc, r); err != nil {
			return err
		}
		if clustered(r) != wasClustered {
			return invalid("Changing the cluster mode of an existing replication group is unsupported.")
		}
		if oldPassword != r.password() {
			for _, n := range r.Nodes {
				if _, err := s.command(ctx, n, oldPassword, "CONFIG", "SET", "requirepass", r.password()); err != nil {
					return err
				}
			}
		}
		s.schedule(r, "modifying", "modify")
	case "usergroup":
		r.Spec["UserIds"] = changeList(old.list("UserIds"), in.list("UserIdsToAdd"), in.list("UserIdsToRemove"))
		fallthrough
	case "user":
		if addition := in.str("AppendAccessString"); addition != "" {
			r.Spec["AccessString"] = old.str("AccessString") + " " + addition
		}
		if err := validateACL(sc, r); err != nil {
			return err
		}
		if err := s.refreshACL(ctx, sc, r); err != nil {
			return err
		}
		s.schedule(r, "modifying", "modify")
	case "subnetgroup":
		if len(r.Spec.list("SubnetIds")) == 0 {
			return invalid("At least one subnet is required.")
		}
	}
	return nil
}

func changeList(old, add, remove []string) []string {
	out := slices.DeleteFunc(slices.Clone(old), func(v string) bool { return slices.Contains(remove, v) })
	for _, v := range add {
		if !slices.Contains(out, v) {
			out = append(out, v)
		}
	}
	slices.Sort(out)
	return out
}

func (s *Service) describe(sc scope, kind, id string, in fields) (fields, error) {
	items, err := list(sc.db, sc.region, kind)
	if err != nil {
		return nil, err
	}
	if kind == "cluster" && !in.flag("ShowCacheClustersNotInReplicationGroups") {
		groups, err := list(sc.db, sc.region, "replicationgroup")
		if err != nil {
			return nil, err
		}
		for _, group := range groups {
			items = append(items, memberClusters(group)...)
		}
		slices.SortFunc(items, func(a, b *resource) int { return strings.Compare(a.ID, b.ID) })
	}
	info := kinds[kind]
	var matched []*resource
	for _, r := range items {
		if id != "" && id != r.ID {
			continue
		}
		if kind == "snapshot" && !matches(r.Spec, in, "CacheClusterId", "ReplicationGroupId", "SnapshotSource") {
			continue
		}
		if kind == "user" && !matches(r.Spec, in, "Engine", "UserName") {
			continue
		}
		matched = append(matched, r)
	}
	if id != "" && len(matched) == 0 {
		if kind == "parametergroup" && strings.HasPrefix(id, "default.") {
			matched = append(matched, &resource{Kind: kind, ID: id, Spec: fields{"CacheParameterGroupFamily": strings.TrimPrefix(id, "default."), "Description": "Default parameter group"}})
		} else {
			return nil, notFound(kind, id)
		}
	}
	marker, limit := "Marker", in.num("MaxRecords")
	if kind == "serverlesscache" {
		marker, limit = "NextToken", in.num("MaxResults")
	}
	var views []fields
	result := fields{}
	for _, r := range matched {
		if r.ID <= in.str(marker) {
			continue
		}
		if limit > 0 && len(views) == limit {
			result[marker] = views[len(views)-1][info.id]
			break
		}
		views = append(views, s.view(sc, r, in))
	}
	result[info.plural] = views
	return result, nil
}

func matches(spec, in fields, keys ...string) bool {
	for _, key := range keys {
		if value := in.str(key); value != "" && !strings.EqualFold(spec.str(key), value) {
			return false
		}
	}
	return true
}

func (s *Service) wrapped(sc scope, r *resource, in fields) fields {
	out := s.view(sc, r, in)
	if r.Kind == "user" || r.Kind == "usergroup" {
		return out
	}
	return fields{kinds[r.Kind].singular: out}
}

func (s *Service) view(sc scope, r *resource, in fields) fields {
	f := maps.Clone(r.Spec)
	info := kinds[r.Kind]
	f[info.id], f["ARN"] = r.ID, sc.arn(r.Kind, r.ID)
	if info.status != "" {
		f[info.status] = r.Status
	}
	switch r.Kind {
	case "cluster":
		clusterView(f, r, in)
	case "replicationgroup":
		replicationView(f, r)
	case "serverlesscache":
		f["CreateTime"] = protocol.At(r.Created)
		f["FullEngineVersion"] = f["EngineVersion"]
		if len(r.Nodes) != 0 {
			f["Endpoint"], f["ReaderEndpoint"] = endpoint(r.Nodes[0]), endpoint(r.Nodes[0])
		}
	case "subnetgroup":
		f["SubnetGroupStatus"] = "Complete"
		var subnets []fields
		for _, id := range f.list("SubnetIds") {
			subnets = append(subnets, fields{"SubnetIdentifier": id, "SubnetAvailabilityZone": fields{"Name": sc.region + "a"}})
		}
		f["Subnets"] = subnets
	case "user":
		userView(sc, r, f)
	case "usergroup":
		userGroupView(sc, r, f)
	}
	return f
}

func clusterView(f fields, r *resource, in fields) {
	f["CacheClusterCreateTime"] = protocol.At(r.Created)
	f["AuthTokenEnabled"] = f.str("AuthToken") != ""
	f["CacheParameterGroup"] = fields{"CacheParameterGroupName": f.str("CacheParameterGroupName"), "ParameterApplyStatus": "in-sync"}
	var groups, cacheGroups []fields
	for _, id := range f.list("SecurityGroupIds") {
		groups = append(groups, fields{"SecurityGroupId": id, "Status": "active"})
	}
	for _, id := range f.list("CacheSecurityGroupNames") {
		cacheGroups = append(cacheGroups, fields{"CacheSecurityGroupName": id, "Status": "active"})
	}
	f["SecurityGroups"], f["CacheSecurityGroups"] = groups, cacheGroups
	if arn := f.str("NotificationTopicArn"); arn != "" {
		f["NotificationConfiguration"] = fields{"TopicArn": arn, "TopicStatus": "active"}
	}
	if f.str("Engine") == "memcached" && len(r.Nodes) > 0 {
		f["ConfigurationEndpoint"] = endpoint(r.Nodes[0])
	}
	if in.flag("ShowCacheNodeInfo") {
		var nodes []fields
		for _, n := range r.Nodes {
			nodes = append(nodes, fields{"CacheNodeId": n.ID, "CacheNodeStatus": r.Status, "Endpoint": endpoint(n), "CacheNodeCreateTime": protocol.At(r.Created), "CustomerAvailabilityZone": f.str("PreferredAvailabilityZone"), "ParameterGroupStatus": "in-sync"})
		}
		f["CacheNodes"] = nodes
	}
}

func replicationView(f fields, r *resource) {
	f["ReplicationGroupCreateTime"] = protocol.At(r.Created)
	f["AuthTokenEnabled"] = f.str("AuthToken") != ""
	f["AutomaticFailover"], f["MultiAZ"] = enabled(f.flag("AutomaticFailoverEnabled")), enabled(f.flag("MultiAZEnabled"))
	f["ClusterEnabled"] = clustered(r)
	f["ClusterMode"] = enabled(clustered(r))
	groups := make([]fields, shardCount(r))
	var ids []string
	for i := range groups {
		groups[i] = fields{"NodeGroupId": fmt.Sprintf("%04d", i+1), "Status": r.Status}
		if clustered(r) {
			start, end := slotRange(i, len(groups))
			groups[i]["Slots"] = fmt.Sprintf("%d-%d", start, end)
		}
	}
	for _, n := range r.Nodes {
		id := memberID(r, n)
		ids = append(ids, id)
		role := "replica"
		group := groups[n.Shard]
		if n.Primary {
			role = "primary"
			group["PrimaryEndpoint"] = endpoint(n)
			if _, ok := group["ReaderEndpoint"]; !ok {
				group["ReaderEndpoint"] = endpoint(n)
			}
			if n.Shard == 0 && clustered(r) {
				f["ConfigurationEndpoint"] = endpoint(n)
			}
		} else {
			group["ReaderEndpoint"] = endpoint(n)
		}
		members, _ := group["NodeGroupMembers"].([]fields)
		group["NodeGroupMembers"] = append(members, fields{"CacheClusterId": id, "CacheNodeId": "0001", "ReadEndpoint": endpoint(n), "CurrentRole": role, "PreferredAvailabilityZone": r.Spec.str("PreferredAvailabilityZone")})
	}
	if len(ids) == 0 {
		for _, n := range desiredNodes(r) {
			ids = append(ids, memberID(r, n))
		}
	}
	f["MemberClusters"], f["NodeGroups"] = ids, groups
}

func enabled(b bool) string {
	if b {
		return "enabled"
	}
	return "disabled"
}

func endpoint(n node) fields {
	if n.Port == 0 {
		return nil
	}
	return fields{"Address": "localhost", "Port": n.Port}
}

func memberID(r *resource, n node) string { return r.ID + "-" + n.ID }

func memberClusters(r *resource) []*resource {
	var out []*resource
	nodes := r.Nodes
	if len(nodes) == 0 {
		nodes = desiredNodes(r)
	}
	for _, n := range nodes {
		child := *r
		child.Kind, child.ID = "cluster", memberID(r, n)
		child.Spec = maps.Clone(r.Spec)
		child.Spec["NumCacheNodes"], child.Spec["ReplicationGroupId"] = 1, r.ID
		n.ID = "0001"
		child.Nodes = []node{n}
		out = append(out, &child)
	}
	return out
}
