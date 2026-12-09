package elasticache

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

func mergeTags(tags map[string]string, raw any) error {
	var input []Tag
	if err := convert(raw, &input); err != nil {
		return err
	}
	for _, tag := range input {
		if tag.Key == "" || strings.HasPrefix(tag.Key, "aws:") || len(tag.Key) > 128 || len(tag.Value) > 256 {
			return invalid("Invalid tag key or value: %s", tag.Key)
		}
		tags[tag.Key] = tag.Value
	}
	if len(tags) > 50 {
		return protocol.Errorf(http.StatusBadRequest, "TagQuotaPerResourceExceeded", "The number of tags exceeds the resource quota.")
	}
	return nil
}

func (s *Service) tags(sc scope, action string, in fields) (fields, error) {
	arn, err := awslocal.ParseARN(in.str("ResourceName"))
	if err != nil || arn.Service != "elasticache" || arn.Account != sc.account || arn.Region != sc.region {
		return nil, invalid("Invalid resource ARN: %s", in.str("ResourceName"))
	}
	kind, id, _ := strings.Cut(arn.Resource, ":")
	if _, ok := kinds[kind]; !ok {
		return nil, invalid("Invalid resource ARN: %s", in.str("ResourceName"))
	}
	r, err := sc.require(kind, id)
	if err != nil && kind == "cluster" && action == "ListTagsForResource" {
		groups, listErr := list(sc.db, sc.region, "replicationgroup")
		if listErr != nil {
			return nil, listErr
		}
		for _, g := range groups {
			for _, child := range memberClusters(g) {
				if child.ID == id {
					r, err = child, nil
				}
			}
		}
	}
	if err != nil {
		return nil, err
	}
	switch action {
	case "AddTagsToResource":
		if r.Tags == nil {
			r.Tags = map[string]string{}
		}
		if err := mergeTags(r.Tags, in["Tags"]); err != nil {
			return nil, err
		}
	case "RemoveTagsFromResource":
		for _, key := range in.list("TagKeys") {
			delete(r.Tags, key)
		}
	}
	if action != "ListTagsForResource" {
		if err := sc.save(r); err != nil {
			return nil, err
		}
	}
	var tags []Tag
	for _, key := range sortedKeys(r.Tags) {
		tags = append(tags, Tag{Key: key, Value: r.Tags[key]})
	}
	return fields{"TagList": tags}, nil
}

func engineVersions(in fields) fields {
	var versions []fields
	for _, engine := range sortedKeys(engineDefaults) {
		if want := in.str("Engine"); want != "" && want != engine {
			continue
		}
		version := in.str("EngineVersion")
		if version == "" {
			version = engineDefaults[engine]
		}
		entry := fields{"Engine": engine, "EngineVersion": version, "CacheParameterGroupFamily": family(engine, version), "CacheEngineDescription": engine, "CacheEngineVersionDescription": engine + " " + version}
		if matches(entry, in, "CacheParameterGroupFamily") {
			versions = append(versions, entry)
		}
	}
	return fields{"CacheEngineVersions": versions}
}

func (s *Service) describeParameters(sc scope, action string, in fields) (fields, error) {
	if action == "DescribeEngineDefaultParameters" {
		return fields{"EngineDefaults": fields{"CacheParameterGroupFamily": in.str("CacheParameterGroupFamily")}}, nil
	}
	name := in.str("CacheParameterGroupName")
	if strings.HasPrefix(name, "default.") {
		return fields{}, nil
	}
	r, err := sc.require("parametergroup", name)
	if err != nil {
		return nil, err
	}
	var parameters []fields
	source := in.str("Source")
	result := fields{}
	for _, key := range sortedKeys(r.Parameters) {
		if key <= in.str("Marker") || (source != "" && source != "user") {
			continue
		}
		if limit := in.num("MaxRecords"); limit > 0 && len(parameters) == limit {
			result["Marker"] = parameters[len(parameters)-1]["ParameterName"]
			break
		}
		parameters = append(parameters, fields{"ParameterName": key, "ParameterValue": r.Parameters[key], "IsModifiable": true, "Source": "user", "ChangeType": "immediate"})
	}
	result["Parameters"] = parameters
	return result, nil
}

var configParameters = map[string]string{
	"activedefrag": "no", "hash-max-listpack-entries": "512", "hash-max-listpack-value": "64",
	"lfu-decay-time": "1", "lfu-log-factor": "10", "maxmemory-policy": "noeviction", "maxmemory-samples": "5",
	"notify-keyspace-events": "", "slowlog-log-slower-than": "10000", "slowlog-max-len": "128",
	"tcp-keepalive": "300", "timeout": "0", "zset-max-listpack-entries": "128", "zset-max-listpack-value": "64",
}

// applyParameter limits CONFIG SET to cache tuning settings. The server owns
// credentials, replication, persistence and networking configuration.
func (s *Service) applyParameter(ctx context.Context, r *resource, n node, key, value string) {
	if _, ok := configParameters[key]; !ok {
		return
	}
	s.command(ctx, n, r.password(), "CONFIG", "SET", key, value)
}

func (s *Service) changeParameters(ctx context.Context, sc scope, action string, in fields) (fields, error) {
	r, err := sc.require("parametergroup", in.str("CacheParameterGroupName"))
	if err != nil {
		return nil, err
	}
	var changes []ParameterNameValue
	if err := convert(in["ParameterNameValues"], &changes); err != nil {
		return nil, err
	}
	if in.flag("ResetAllParameters") {
		for _, key := range sortedKeys(r.Parameters) {
			changes = append(changes, ParameterNameValue{ParameterName: key})
		}
	}
	if r.Parameters == nil {
		r.Parameters = map[string]string{}
	}
	caches, err := list(sc.db, sc.region, "")
	if err != nil {
		return nil, err
	}
	for _, change := range changes {
		key, value := change.ParameterName, change.ParameterValue
		if action == "ResetCacheParameterGroup" {
			delete(r.Parameters, key)
			value = configParameters[key]
		} else {
			r.Parameters[key] = value
		}
		for _, cache := range caches {
			if !isCache(cache.Kind) || cache.Spec.str("Engine") == "memcached" || cache.Spec.str("CacheParameterGroupName") != r.ID {
				continue
			}
			for _, n := range cache.Nodes {
				s.applyParameter(ctx, cache, n, key, value)
			}
		}
	}
	if err := sc.save(r); err != nil {
		return nil, err
	}
	return fields{"CacheParameterGroupName": r.ID}, nil
}

func (s *Service) securityIngress(sc scope, action string, in fields) (fields, error) {
	r, err := sc.require("securitygroup", in.str("CacheSecurityGroupName"))
	if err != nil {
		return nil, err
	}
	var groups []EC2SecurityGroup
	if err := convert(r.Spec["EC2SecurityGroups"], &groups); err != nil {
		return nil, err
	}
	name, owner := in.str("EC2SecurityGroupName"), in.str("EC2SecurityGroupOwnerId")
	groups = slices.DeleteFunc(groups, func(g EC2SecurityGroup) bool {
		return g.EC2SecurityGroupName == name && g.EC2SecurityGroupOwnerId == owner
	})
	if action == "AuthorizeCacheSecurityGroupIngress" {
		groups = append(groups, EC2SecurityGroup{EC2SecurityGroupName: name, EC2SecurityGroupOwnerId: owner, Status: "authorized"})
	}
	r.Spec["EC2SecurityGroups"], r.Spec["OwnerId"] = groups, sc.account
	if err := sc.save(r); err != nil {
		return nil, err
	}
	return s.wrapped(sc, r, in), nil
}

func checkUnused(sc scope, r *resource) error {
	resources, err := list(sc.db, sc.region, "")
	if err != nil {
		return err
	}
	for _, other := range resources {
		used := false
		switch r.Kind {
		case "user":
			used = other.Kind == "usergroup" && slices.Contains(other.Spec.list("UserIds"), r.ID)
		case "usergroup":
			used = isCache(other.Kind) && slices.Contains(aclGroups(other), r.ID)
		case "parametergroup", "subnetgroup":
			used = isCache(other.Kind) && other.Spec.str(kinds[r.Kind].id) == r.ID
		}
		if used {
			return protocol.Errorf(http.StatusBadRequest, "Invalid"+kinds[r.Kind].singular+"State", "%s %s is in use by %s.", kinds[r.Kind].singular, r.ID, other.ID)
		}
	}
	return nil
}

func (s *Service) applySettings(ctx context.Context, sc scope, r *resource, n node) error {
	name := r.Spec.str("CacheParameterGroupName")
	if name != "" && !strings.HasPrefix(name, "default.") {
		group, err := sc.require("parametergroup", name)
		if err != nil {
			return err
		}
		for _, key := range sortedKeys(group.Parameters) {
			s.applyParameter(ctx, r, n, key, group.Parameters[key])
		}
	}
	return s.applyACL(ctx, sc, r, n, nil)
}

func (s *Service) refreshACL(ctx context.Context, sc scope, changed *resource) error {
	caches, err := list(sc.db, sc.region, "")
	if err != nil {
		return err
	}
	for _, cache := range caches {
		if !isCache(cache.Kind) || len(aclGroups(cache)) == 0 {
			continue
		}
		for _, n := range cache.Nodes {
			if err := s.applyACL(ctx, sc, cache, n, changed); err != nil {
				return fmt.Errorf("update ACL on %s: %w", cache.ID, err)
			}
		}
	}
	return nil
}
