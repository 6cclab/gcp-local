package ecs

import (
	"maps"
	"slices"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

func (s *Service) registerClusters() {
	s.register("CreateCluster", true, s.createCluster)
	s.register("DescribeClusters", false, describeClusters)
	s.register("ListClusters", false, listClusters)
	s.register("DeleteCluster", true, deleteCluster)
	s.register("UpdateCluster", true, updateCluster)
	s.register("UpdateClusterSettings", true, updateCluster)
	s.register("PutClusterCapacityProviders", true, putClusterProviders)
	s.register("CreateCapacityProvider", true, createProvider)
	s.register("UpdateCapacityProvider", true, updateProvider)
	s.register("DeleteCapacityProvider", true, deleteProvider)
	s.register("DescribeCapacityProviders", false, describeProviders)
	s.register("PutAccountSetting", true, putSetting)
	s.register("PutAccountSettingDefault", true, putDefaultSetting)
	s.register("DeleteAccountSetting", true, deleteSetting)
	s.register("ListAccountSettings", false, listSettings)
	s.register("TagResource", true, tagResource)
	s.register("UntagResource", true, untagResource)
	s.register("ListTagsForResource", false, listTags)
}

func clusterKey(ref string) string {
	if ref == "" {
		return "default"
	}
	return resourceName(ref)
}

func clusterFor(state *regionState, ref string) (document, error) {
	cluster := state.Clusters[clusterKey(ref)]
	if !matches(cluster, "clusterArn", ref) || cluster.str("status") != "ACTIVE" {
		return nil, bad("ClusterNotFoundException", "Cluster not found.")
	}
	return cluster, nil
}

func (s *Service) createCluster(c protocol.Caller, state *regionState, in document) (document, error) {
	name := clusterKey(in.str("clusterName"))
	if name != in.str("clusterName") && in.str("clusterName") != "" || !namePattern.MatchString(name) {
		return nil, invalid("Cluster name is invalid.")
	}
	if cluster := state.Clusters[name]; cluster.str("status") == "ACTIVE" {
		return document{"cluster": clusterView(state, cluster)}, nil
	}
	cluster := document{
		"clusterName": name, "clusterArn": arn(c, "cluster/"+name), "status": "ACTIVE",
		"capacityProviders": []string{}, "defaultCapacityProviderStrategy": []document{},
		"settings":                          []document{{"name": "containerInsights", "value": "disabled"}},
		"registeredContainerInstancesCount": 0, "tags": []document{},
	}
	copyFields(cluster, in, "settings", "configuration", "serviceConnectDefaults", "tags")
	if err := setClusterProviders(state, cluster, in); err != nil {
		return nil, err
	}
	state.Clusters[name] = cluster
	return document{"cluster": clusterView(state, cluster)}, nil
}

func clusterView(state *regionState, cluster document) document {
	out := maps.Clone(cluster)
	active, running, pending := 0, 0, 0
	for _, service := range state.Services {
		if service.Data.str("clusterArn") == cluster.str("clusterArn") && service.Data.str("status") == "ACTIVE" {
			active++
		}
	}
	for _, task := range state.Tasks {
		if task.Data.str("clusterArn") != cluster.str("clusterArn") {
			continue
		}
		switch task.Data.str("lastStatus") {
		case "RUNNING":
			running++
		case "PROVISIONING", "PENDING", "ACTIVATING":
			pending++
		}
	}
	out["activeServicesCount"], out["runningTasksCount"], out["pendingTasksCount"] = active, running, pending
	return out
}

func describeClusters(_ protocol.Caller, state *regionState, in document) (document, error) {
	refs := in.strings("clusters")
	if len(refs) == 0 {
		refs = []string{"default"}
	}
	clusters, failures := []document{}, []document{}
	for _, ref := range refs {
		cluster := state.Clusters[clusterKey(ref)]
		if !matches(cluster, "clusterArn", ref) {
			failures = append(failures, missing(ref))
			continue
		}
		clusters = append(clusters, clusterView(state, cluster))
	}
	return document{"clusters": clusters, "failures": failures}, nil
}

func listClusters(_ protocol.Caller, state *regionState, in document) (document, error) {
	var arns []string
	for _, name := range sortedKeys(state.Clusters) {
		if cluster := state.Clusters[name]; cluster.str("status") == "ACTIVE" {
			arns = append(arns, cluster.str("clusterArn"))
		}
	}
	return paged(in, "clusterArns", arns)
}

func deleteCluster(_ protocol.Caller, state *regionState, in document) (document, error) {
	cluster, err := clusterFor(state, in.str("cluster"))
	if err != nil {
		return nil, err
	}
	view := clusterView(state, cluster)
	if view.num("activeServicesCount") > 0 {
		return nil, bad("ClusterContainsServicesException", "The cluster cannot be deleted while services are active.")
	}
	for _, task := range state.Tasks {
		if task.Data.str("clusterArn") == cluster.str("clusterArn") && task.Data.str("lastStatus") != "STOPPED" {
			return nil, bad("ClusterContainsTasksException", "The cluster cannot be deleted while tasks are active.")
		}
	}
	cluster["status"], view["status"] = "INACTIVE", "INACTIVE"
	return document{"cluster": view}, nil
}

func updateCluster(_ protocol.Caller, state *regionState, in document) (document, error) {
	cluster, err := clusterFor(state, in.str("cluster"))
	if err != nil {
		return nil, err
	}
	copyFields(cluster, in, "settings", "configuration", "serviceConnectDefaults")
	return document{"cluster": clusterView(state, cluster)}, nil
}

func putClusterProviders(_ protocol.Caller, state *regionState, in document) (document, error) {
	cluster, err := clusterFor(state, in.str("cluster"))
	if err != nil {
		return nil, err
	}
	if err := setClusterProviders(state, cluster, in); err != nil {
		return nil, err
	}
	return document{"cluster": clusterView(state, cluster)}, nil
}

func builtinProvider(name string) bool { return name == "FARGATE" || name == "FARGATE_SPOT" }

func setClusterProviders(state *regionState, cluster, in document) error {
	names := in.strings("capacityProviders")
	if _, ok := in["capacityProviders"]; !ok {
		names = cluster.strings("capacityProviders")
	}
	for _, name := range names {
		if !builtinProvider(name) && state.Providers[name].str("status") != "ACTIVE" {
			return bad("CapacityProviderNotFoundException", "The specified capacity provider was not found.")
		}
	}
	for _, item := range in.objects("defaultCapacityProviderStrategy") {
		if !slices.Contains(names, item.str("capacityProvider")) {
			return invalid("The capacity provider must be associated with the cluster.")
		}
	}
	copyFields(cluster, in, "capacityProviders", "defaultCapacityProviderStrategy")
	return nil
}

func createProvider(c protocol.Caller, state *regionState, in document) (document, error) {
	name := in.str("name")
	if !namePattern.MatchString(name) || builtinProvider(name) || strings.HasPrefix(strings.ToLower(name), "aws") {
		return nil, invalid("Capacity provider name is invalid.")
	}
	if state.Providers[name].str("status") == "ACTIVE" {
		return nil, clientError("The specified capacity provider already exists.")
	}
	provider := document{"name": name, "capacityProviderArn": arn(c, "capacity-provider/"+name), "status": "ACTIVE", "updateStatus": "CREATE_COMPLETE"}
	copyFields(provider, in, "autoScalingGroupProvider", "managedInstancesProvider", "cluster", "tags")
	state.Providers[name] = provider
	return document{"capacityProvider": provider}, nil
}

func updateProvider(_ protocol.Caller, state *regionState, in document) (document, error) {
	ref := in.str("name")
	provider := state.Providers[resourceName(ref)]
	if !matches(provider, "capacityProviderArn", ref) || provider.str("status") != "ACTIVE" {
		return nil, bad("CapacityProviderNotFoundException", "The specified capacity provider was not found.")
	}
	copyFields(provider, in, "autoScalingGroupProvider", "managedInstancesProvider")
	provider["updateStatus"] = "UPDATE_COMPLETE"
	return document{"capacityProvider": provider}, nil
}

func deleteProvider(_ protocol.Caller, state *regionState, in document) (document, error) {
	ref := in.str("capacityProvider")
	provider := state.Providers[resourceName(ref)]
	if !matches(provider, "capacityProviderArn", ref) || provider.str("status") != "ACTIVE" {
		return nil, bad("CapacityProviderNotFoundException", "The specified capacity provider was not found.")
	}
	for _, cluster := range state.Clusters {
		if cluster.str("status") == "ACTIVE" && slices.Contains(cluster.strings("capacityProviders"), provider.str("name")) {
			return nil, bad("ResourceInUseException", "The capacity provider is associated with a cluster.")
		}
	}
	provider["status"], provider["updateStatus"] = "INACTIVE", "DELETE_COMPLETE"
	return document{"capacityProvider": provider}, nil
}

func describeProviders(c protocol.Caller, state *regionState, in document) (document, error) {
	refs := in.strings("capacityProviders")
	if len(refs) == 0 {
		refs = append([]string{"FARGATE", "FARGATE_SPOT"}, sortedKeys(state.Providers)...)
	}
	providers, failures := []document{}, []document{}
	for _, ref := range refs {
		name := resourceName(ref)
		provider := state.Providers[name]
		if builtinProvider(name) {
			provider = document{"name": name, "capacityProviderArn": arn(c, "capacity-provider/"+name), "status": "ACTIVE"}
		}
		if !matches(provider, "capacityProviderArn", ref) {
			failures = append(failures, missing(ref))
			continue
		}
		providers = append(providers, provider)
	}
	return document{"capacityProviders": providers, "failures": failures}, nil
}

func settingPrincipal(c protocol.Caller, in document) string {
	if principal := in.str("principalArn"); principal != "" {
		return principal
	}
	return c.Arn
}

func putSetting(c protocol.Caller, state *regionState, in document) (document, error) {
	name, value := in.str("name"), in.str("value")
	if name == "" || value == "" {
		return nil, invalid("Account setting name and value are required.")
	}
	principal := settingPrincipal(c, in)
	state.Settings[principal+"\x00"+name] = value
	return document{"setting": document{"name": name, "value": value, "principalArn": principal}}, nil
}

func putDefaultSetting(c protocol.Caller, state *regionState, in document) (document, error) {
	in["principalArn"] = "arn:aws:iam::" + c.Account + ":root"
	return putSetting(c, state, in)
}

func deleteSetting(c protocol.Caller, state *regionState, in document) (document, error) {
	principal, name := settingPrincipal(c, in), in.str("name")
	delete(state.Settings, principal+"\x00"+name)
	return document{"setting": document{"name": name, "principalArn": principal}}, nil
}

func listSettings(c protocol.Caller, state *regionState, in document) (document, error) {
	principal := settingPrincipal(c, in)
	values := map[string]string{}
	if in.flag("effectiveSettings") {
		values = map[string]string{"serviceLongArnFormat": "enabled", "taskLongArnFormat": "enabled", "containerInstanceLongArnFormat": "enabled", "containerInsights": "disabled", "awsvpcTrunking": "disabled"}
		root := "arn:aws:iam::" + c.Account + ":root"
		for key, value := range state.Settings {
			owner, name, _ := strings.Cut(key, "\x00")
			if owner == root {
				values[name] = value
			}
		}
	}
	for key, value := range state.Settings {
		owner, name, _ := strings.Cut(key, "\x00")
		if owner == principal {
			values[name] = value
		}
	}
	settings := []document{}
	for _, name := range sortedKeys(values) {
		if in.str("name") != "" && in.str("name") != name || in.str("value") != "" && in.str("value") != values[name] {
			continue
		}
		settings = append(settings, document{"name": name, "value": values[name], "principalArn": principal})
	}
	return document{"settings": settings}, nil
}

func tagged(state *regionState, ref string) (document, error) {
	name := resourceName(ref)
	for _, candidate := range []struct {
		data  document
		field string
	}{
		{state.Clusters[name], "clusterArn"}, {state.Definitions[name], "taskDefinitionArn"}, {state.Providers[name], "capacityProviderArn"},
	} {
		if candidate.data != nil && candidate.data.str(candidate.field) == ref {
			return candidate.data, nil
		}
	}
	if task := state.Tasks[name]; task != nil && task.Data.str("taskArn") == ref {
		return task.Data, nil
	}
	for _, svc := range state.Services {
		if svc.Data.str("serviceArn") == ref {
			return svc.Data, nil
		}
	}
	return nil, clientError("The specified resource does not exist.")
}

func tagResource(_ protocol.Caller, state *regionState, in document) (document, error) {
	target, err := tagged(state, in.str("resourceArn"))
	if err != nil {
		return nil, err
	}
	tags := map[string]document{}
	for _, tag := range append(target.objects("tags"), in.objects("tags")...) {
		if tag.str("key") == "" {
			return nil, invalid("Tag key is required.")
		}
		tags[tag.str("key")] = tag
	}
	values := []document{}
	for _, key := range sortedKeys(tags) {
		values = append(values, tags[key])
	}
	target["tags"] = values
	return document{}, nil
}

func untagResource(_ protocol.Caller, state *regionState, in document) (document, error) {
	target, err := tagged(state, in.str("resourceArn"))
	if err != nil {
		return nil, err
	}
	keys := in.strings("tagKeys")
	target["tags"] = slices.DeleteFunc(target.objects("tags"), func(tag document) bool { return slices.Contains(keys, tag.str("key")) })
	return document{}, nil
}

func listTags(_ protocol.Caller, state *regionState, in document) (document, error) {
	target, err := tagged(state, in.str("resourceArn"))
	if err != nil {
		return nil, err
	}
	return document{"tags": target.objects("tags")}, nil
}
