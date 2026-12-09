package eks

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

type resource struct {
	kind, key, plural, arn string
}

var (
	cluster     = resource{"cluster", "name", "clusters", "cluster"}
	nodegroup   = resource{"nodegroup", "nodegroupName", "nodegroups", "nodegroup"}
	fargate     = resource{"fargateProfile", "fargateProfileName", "fargateProfileNames", "fargateprofile"}
	addon       = resource{"addon", "addonName", "addons", "addon"}
	access      = resource{"accessEntry", "principalArn", "accessEntries", "access-entry"}
	association = resource{"association", "associationId", "associations", "podidentityassociation"}
)

var operations = map[string]resource{
	"Cluster": cluster, "Nodegroup": nodegroup, "FargateProfile": fargate, "Addon": addon,
	"AccessEntry": access, "PodIdentityAssociation": association,
}
var lists = map[string]resource{
	"ListClusters": cluster, "ListNodegroups": nodegroup, "ListFargateProfiles": fargate,
	"ListAddons": addon, "ListAccessEntries": access, "ListPodIdentityAssociations": association,
}

func (s *Service) call(ctx context.Context, op string, in Document) (Document, error) {
	caller := protocol.CallerFrom(ctx)
	if op == "ListAccessPolicies" {
		return page(in, "accessPolicies", accessPolicies()), nil
	}
	if op == "DescribeAddonVersions" {
		return page(in, "addons", addonVersions(in)), nil
	}
	if op == "DescribeClusterVersions" {
		return Document{"clusterVersions": []Document{{"clusterVersion": Version, "clusterType": "eks", "defaultVersion": true, "versionStatus": "STANDARD_SUPPORT", "status": "standard-support", "defaultPlatformVersion": "eks.1"}}}, nil
	}
	if op == "TagResource" || op == "UntagResource" || op == "ListTagsForResource" {
		return s.tags(ctx, caller, op, in)
	}
	name := in.str("clusterName")
	if name == "" {
		name = in.str("name")
	} else if op == "DescribeCluster" || op == "DeleteCluster" || op == "UpdateClusterConfig" || op == "UpdateClusterVersion" {
		in = maps.Clone(in)
		in["name"] = name
	}
	sc, err := s.scope(caller.Account, caller.Region, name)
	if err != nil {
		return nil, err
	}
	if op == "ListClusters" {
		clusters, err := s.allClusters(ctx, caller.Account)
		if err != nil {
			return nil, err
		}
		names := []string{}
		for _, c := range clusters {
			if c.str("_region") == caller.Region {
				names = append(names, c.str("name"))
			}
		}
		slices.Sort(names)
		return page(in, "clusters", names), nil
	}
	if op == "CreateCluster" {
		return s.create(ctx, sc, caller, cluster, in)
	}
	if _, err := sc.get(ctx, "cluster", name); err != nil {
		return nil, err
	}
	if spec, ok := lists[op]; ok {
		docs, err := sc.list(ctx, spec.kind)
		if err != nil {
			return nil, err
		}
		if spec == association {
			out := []Document{}
			for _, d := range docs {
				if in.str("namespace") != "" && in.str("namespace") != d.str("namespace") || in.str("serviceAccount") != "" && in.str("serviceAccount") != d.str("serviceAccount") {
					continue
				}
				out = append(out, selectKeys(d, "associationArn", "associationId", "clusterName", "namespace", "serviceAccount", "ownerArn"))
			}
			return page(in, spec.plural, out), nil
		}
		names := []string{}
		for _, d := range docs {
			names = append(names, d.str(spec.key))
		}
		return page(in, spec.plural, names), nil
	}
	switch op {
	case "AssociateAccessPolicy", "DisassociateAccessPolicy", "ListAssociatedAccessPolicies":
		return s.accessPolicy(ctx, sc, op, in)
	case "DescribeUpdate":
		update, err := sc.get(ctx, "update", in.str("updateId"))
		return Document{"update": public(update)}, err
	case "ListUpdates":
		docs, err := sc.list(ctx, "update")
		if err != nil {
			return nil, err
		}
		ids := []string{}
		for _, d := range docs {
			if d.str("_nodegroup") == in.str("nodegroupName") && d.str("_addon") == in.str("addonName") {
				ids = append(ids, d.str("id"))
			}
		}
		return page(in, "updateIds", ids), nil
	case "UpdateClusterConfig", "UpdateClusterVersion", "UpdateNodegroupConfig", "UpdateNodegroupVersion", "UpdateAddon", "UpdateAccessEntry", "UpdatePodIdentityAssociation", "AssociateEncryptionConfig":
		return s.update(ctx, sc, op, in)
	}
	for _, verb := range []string{"Create", "Describe", "Delete"} {
		suffix, ok := strings.CutPrefix(op, verb)
		spec, known := operations[suffix]
		if !ok || !known {
			continue
		}
		if verb == "Create" {
			return s.create(ctx, sc, caller, spec, in)
		}
		d, err := sc.get(ctx, spec.kind, in.str(spec.key))
		if err != nil {
			return nil, err
		}
		if verb == "Delete" {
			return s.delete(ctx, sc, spec, d)
		}
		return Document{spec.kind: public(d)}, nil
	}
	return nil, protocol.Errorf(501, "ServerException", "Operation %s is not implemented.", op)
}

func selectKeys(in Document, keys ...string) Document {
	out := Document{}
	for _, key := range keys {
		if v, ok := in[key]; ok {
			out[key] = v
		}
	}
	return out
}

func page[T any](in Document, key string, values []T) Document {
	start, _ := strconv.Atoi(in.str("nextToken"))
	start = min(max(start, 0), len(values))
	limit := in.integer("maxResults")
	if limit < 1 {
		limit = 100
	}
	end := start + min(limit, len(values)-start)
	out := Document{key: values[start:end]}
	if end < len(values) {
		out["nextToken"] = strconv.Itoa(end)
	}
	return out
}

func arn(c protocol.Caller, kind, name string) string {
	return fmt.Sprintf("arn:aws:eks:%s:%s:%s/%s", c.Region, c.Account, kind, name)
}

func (s *Service) create(ctx context.Context, sc scope, caller protocol.Caller, spec resource, in Document) (Document, error) {
	name := in.str(spec.key)
	if spec == association {
		matches, err := sc.list(ctx, spec.kind)
		if err != nil {
			return nil, err
		}
		for _, d := range matches {
			if d.str("namespace") == in.str("namespace") && d.str("serviceAccount") == in.str("serviceAccount") {
				if token := in.str("clientRequestToken"); token != "" && token == d.str("_requestToken") {
					return Document{spec.kind: public(d)}, nil
				}
				return nil, conflict("An association already exists for this service account.")
			}
		}
		if in.str("namespace") == "" || in.str("serviceAccount") == "" || in.str("roleArn") == "" {
			return nil, invalid("namespace, serviceAccount and roleArn are required.")
		}
		id, err := s.id()
		if err != nil {
			return nil, err
		}
		name = "a-" + strings.ReplaceAll(id, "-", "")[:17]
	} else if spec == access {
		if !strings.HasPrefix(name, "arn:") {
			return nil, invalid("The principalArn is invalid.")
		}
	} else if !resourceName.MatchString(name) {
		return nil, invalid("The %s is invalid.", spec.key)
	}
	if existing, err := sc.get(ctx, spec.kind, name); err == nil {
		if token := in.str("clientRequestToken"); token != "" && token == existing.str("_requestToken") {
			return Document{spec.kind: public(existing)}, nil
		}
		return nil, conflict("%s already exists: %s", spec.kind, name)
	} else if protocol.AsError(err).Status != 404 {
		return nil, err
	}

	id, err := s.id()
	if err != nil {
		return nil, err
	}
	d := Document{}
	for k, v := range in {
		if k != "clientRequestToken" && !strings.HasPrefix(k, "_") {
			d[k] = v
		}
	}
	d["_id"], d["_requestToken"] = id, in.str("clientRequestToken")
	d[spec.key], d["createdAt"] = name, s.stamp()
	if d.obj("tags") == nil {
		d["tags"] = Document{}
	}
	path := sc.cluster + "/" + name + "/" + id
	if spec != cluster {
		d["clusterName"] = sc.cluster
	}

	switch spec {
	case cluster:
		secret, err := s.id()
		if err != nil {
			return nil, err
		}
		d["_webhookSecret"] = secret
		d["_creator"], d["_region"] = caller.Arn, caller.Region
		d["arn"], d["status"], d["platformVersion"] = arn(caller, "cluster", name), "CREATING", "eks.1"
		if d.str("version") == "" {
			d["version"] = Version
		}
		settings := d.obj("accessConfig")
		if settings == nil {
			settings = Document{}
		}
		if settings.str("authenticationMode") == "" {
			settings["authenticationMode"] = "CONFIG_MAP"
		}
		if _, ok := settings["bootstrapClusterCreatorAdminPermissions"]; !ok {
			settings["bootstrapClusterCreatorAdminPermissions"] = true
		}
		d["accessConfig"] = settings
		vpc := d.obj("resourcesVpcConfig")
		if vpc == nil {
			vpc = Document{}
		}
		for k, v := range (Document{"endpointPublicAccess": true, "endpointPrivateAccess": false, "publicAccessCidrs": []string{"0.0.0.0/0"}, "vpcId": "vpc-00000000000000000", "clusterSecurityGroupId": "sg-00000000000000000"}) {
			if _, ok := vpc[k]; !ok {
				vpc[k] = v
			}
		}
		d["resourcesVpcConfig"] = vpc
		network := d.obj("kubernetesNetworkConfig")
		if network == nil {
			network = Document{}
		}
		if network.str("ipFamily") == "" {
			network["ipFamily"] = "ipv4"
		}
		if network.str("serviceIpv4Cidr") == "" {
			network["serviceIpv4Cidr"] = "10.43.0.0/16"
		}
		d["kubernetesNetworkConfig"] = network
		if err := s.setIssuer(d); err != nil {
			return nil, err
		}
	case nodegroup:
		parent, err := sc.get(ctx, cluster.kind, sc.cluster)
		if err != nil {
			return nil, err
		}
		if parent.str("status") != "ACTIVE" {
			return nil, conflict("Cluster %s is not active.", sc.cluster)
		}
		scaling := d.obj("scalingConfig")
		if scaling == nil {
			scaling = Document{"minSize": float64(1), "desiredSize": float64(1), "maxSize": float64(2)}
		}
		if err := validateScaling(scaling); err != nil {
			return nil, err
		}
		d["scalingConfig"] = scaling
		d["nodegroupArn"], d["status"] = arn(caller, spec.arn, path), "CREATING"
		if d.str("version") == "" {
			d["version"] = parent.str("version")
		}
		defaults := Document{"amiType": "AL2023_x86_64_STANDARD", "capacityType": "ON_DEMAND", "diskSize": 20,
			"instanceTypes": []string{"t3.medium"}, "releaseVersion": d.str("version") + ".0-20261205", "updateConfig": Document{"maxUnavailable": 1},
			"resources": Document{"autoScalingGroups": []Document{{"name": "eks-" + name + "-" + id}}}}
		for k, v := range defaults {
			if _, ok := d[k]; !ok {
				d[k] = v
			}
		}
		d["health"] = Document{"issues": []Document{}}
	case addon:
		d["addonArn"], d["status"] = arn(caller, spec.arn, path), "ACTIVE"
		d["health"] = Document{"issues": []Document{}}
		if addonVersion(name) == "" {
			return nil, invalid("Addon %s is not supported.", name)
		}
		if d.str("addonVersion") == "" {
			d["addonVersion"] = addonVersion(name)
		}
	case fargate:
		d["fargateProfileArn"], d["status"] = arn(caller, spec.arn, path), "ACTIVE"
	case access:
		parent, err := sc.get(ctx, cluster.kind, sc.cluster)
		if err != nil {
			return nil, err
		}
		if parent.obj("accessConfig").str("authenticationMode") == "CONFIG_MAP" {
			return nil, invalid("The cluster's authentication mode must be set to API or API_AND_CONFIG_MAP.")
		}
		principal := strings.SplitN(name, ":", 6)
		if len(principal) != 6 || principal[2] != "iam" || principal[4] == "" {
			return nil, invalid("The principalArn is invalid.")
		}
		identityType, identityName, _ := strings.Cut(principal[5], "/")
		if identityType == "root" {
			identityName = "root"
		}
		if identityName == "" {
			return nil, invalid("The principalArn is invalid.")
		}
		d["accessEntryArn"] = arn(caller, spec.arn, sc.cluster+"/"+identityType+"/"+principal[4]+"/"+identityName+"/"+id)
		if d.str("type") == "" {
			d["type"] = "STANDARD"
		}
		if d.str("username") == "" {
			d["username"] = name
		}
		if err := validateGroups(d); err != nil {
			return nil, err
		}
		if d["kubernetesGroups"] == nil {
			d["kubernetesGroups"] = []string{}
		}
	case association:
		d["associationArn"] = arn(caller, spec.arn, sc.cluster+"/"+name)
	}
	if spec != cluster && spec != fargate {
		d["modifiedAt"] = s.stamp()
	}
	return Document{spec.kind: public(d)}, sc.save(ctx, spec.kind, name, d)
}

func (s *Service) setIssuer(d Document) error {
	if err := s.startBridge(); err != nil {
		return protocol.Errorf(503, "ServiceUnavailableException", "Could not start the EKS issuer: %v", err)
	}
	d["identity"] = Document{"oidc": Document{"issuer": s.bridge.issuerURL + issuerPrefix + d.str("_id")}}
	return nil
}

func (s *Service) delete(ctx context.Context, sc scope, spec resource, d Document) (Document, error) {
	if spec == cluster {
		for _, kind := range []string{nodegroup.kind, fargate.kind} {
			children, err := sc.list(ctx, kind)
			if err != nil {
				return nil, err
			}
			if len(children) > 0 {
				return nil, conflict("Cluster has %s resources attached.", kind)
			}
		}
	}
	if spec == cluster || spec == nodegroup {
		d["status"] = "DELETING"
		return Document{spec.kind: public(d)}, sc.save(ctx, spec.kind, d.str(spec.key), d)
	}
	if spec == access {
		if err := sc.remove(ctx, "access-policy", d.str(spec.key)); err != nil {
			return nil, err
		}
	}
	if _, ok := d["status"]; ok {
		d["status"] = "DELETING"
	}
	return Document{spec.kind: public(d)}, sc.remove(ctx, spec.kind, d.str(spec.key))
}

func validateGroups(d Document) error {
	for _, group := range d.array("kubernetesGroups") {
		name, ok := group.(string)
		if !ok || strings.HasPrefix(name, "aws-local-eks-") || strings.HasPrefix(name, "system:") {
			return invalid("Invalid Kubernetes group: %v.", group)
		}
	}
	return nil
}

func validateScaling(d Document) error {
	minSize, desired, maxSize := d.integer("minSize"), d.integer("desiredSize"), d.integer("maxSize")
	if minSize < 0 || minSize > desired || desired > maxSize || maxSize < 1 || maxSize > 100 {
		return invalid("scalingConfig must satisfy 0 <= minSize <= desiredSize <= maxSize with maxSize between 1 and 100.")
	}
	return nil
}

func (s *Service) update(ctx context.Context, sc scope, op string, in Document) (Document, error) {
	spec, kind := cluster, "ConfigUpdate"
	switch op {
	case "UpdateClusterVersion":
		kind = "VersionUpdate"
	case "AssociateEncryptionConfig":
		kind = "AssociateEncryptionConfig"
	case "UpdateNodegroupConfig":
		spec = nodegroup
	case "UpdateNodegroupVersion":
		spec, kind = nodegroup, "VersionUpdate"
	case "UpdateAddon":
		spec, kind = addon, "AddonUpdate"
	case "UpdateAccessEntry":
		spec = access
	case "UpdatePodIdentityAssociation":
		spec = association
	}
	name := in.str(spec.key)
	d, err := sc.get(ctx, spec.kind, name)
	if err != nil {
		return nil, err
	}
	if d.str("status") == "DELETING" {
		return nil, conflict("%s is deleting.", name)
	}
	changes := maps.Clone(in)
	for _, key := range []string{spec.key, "clusterName", "clientRequestToken", "force", "resolveConflicts"} {
		delete(changes, key)
	}
	for k, v := range changes {
		if strings.HasPrefix(k, "_") || op == "UpdateNodegroupConfig" && (k == "labels" || k == "taints") {
			continue
		}
		if old, updated := d.obj(k), in.obj(k); old != nil && updated != nil {
			maps.Copy(old, updated)
			d[k] = old
		} else {
			d[k] = v
		}
	}
	if spec == nodegroup {
		if op == "UpdateNodegroupConfig" {
			applyNodeOptions(d, in)
		}
		if err := validateScaling(d.obj("scalingConfig")); err != nil {
			return nil, err
		}
	}
	if spec == access || spec == association {
		if spec == access {
			if err := validateGroups(d); err != nil {
				return nil, err
			}
		}
		d["modifiedAt"] = s.stamp()
		return Document{spec.kind: public(d)}, sc.save(ctx, spec.kind, name, d)
	}
	id, err := s.id()
	if err != nil {
		return nil, err
	}
	status := "Successful"
	if op == "UpdateNodegroupConfig" {
		d["status"] = "UPDATING"
		status = "InProgress"
	}
	update := Document{"id": id, "status": status, "type": kind, "createdAt": s.stamp(), "errors": []Document{}, "params": []Document{},
		"_nodegroup": in.str("nodegroupName"), "_addon": in.str("addonName")}
	if spec != cluster {
		d["modifiedAt"] = s.stamp()
	}
	if err := sc.save(ctx, spec.kind, name, d); err != nil {
		return nil, err
	}
	return Document{"update": public(update)}, sc.save(ctx, "update", id, update)
}

func applyNodeOptions(d, in Document) {
	if changes := in.obj("labels"); changes != nil {
		labels := d.obj("labels")
		if labels == nil {
			labels = Document{}
		}
		maps.Copy(labels, changes.obj("addOrUpdateLabels"))
		for _, key := range changes.array("removeLabels") {
			if key, ok := key.(string); ok {
				delete(labels, key)
			}
		}
		d["labels"] = labels
	}
	if changes := in.obj("taints"); changes != nil {
		taints := map[[2]string]any{}
		for _, v := range d.array("taints") {
			if item, ok := v.(map[string]any); ok {
				t := Document(item)
				taints[[2]string{t.str("key"), t.str("effect")}] = v
			}
		}
		for _, v := range changes.array("removeTaints") {
			if item, ok := v.(map[string]any); ok {
				t := Document(item)
				delete(taints, [2]string{t.str("key"), t.str("effect")})
			}
		}
		for _, v := range changes.array("addOrUpdateTaints") {
			if item, ok := v.(map[string]any); ok {
				t := Document(item)
				taints[[2]string{t.str("key"), t.str("effect")}] = v
			}
		}
		keys := slices.Collect(maps.Keys(taints))
		slices.SortFunc(keys, func(a, b [2]string) int {
			if diff := strings.Compare(a[0], b[0]); diff != 0 {
				return diff
			}
			return strings.Compare(a[1], b[1])
		})
		values := make([]any, 0, len(keys))
		for _, key := range keys {
			values = append(values, taints[key])
		}
		d["taints"] = values
	}
}

func (s *Service) tags(ctx context.Context, c protocol.Caller, op string, in Document) (Document, error) {
	value := in.str("resourceArn")
	parts := strings.SplitN(value, ":", 6)
	if len(parts) != 6 || parts[0] != "arn" || parts[2] != "eks" || parts[3] != c.Region || parts[4] != c.Account {
		return nil, invalid("The resourceArn is invalid.")
	}
	path := strings.Split(parts[5], "/")
	if len(path) < 2 {
		return nil, invalid("The resourceArn is invalid.")
	}
	sc, err := s.scope(c.Account, c.Region, path[1])
	if err != nil {
		return nil, err
	}
	for _, spec := range operations {
		if spec.arn != path[0] {
			continue
		}
		docs, err := sc.list(ctx, spec.kind)
		if err != nil {
			return nil, err
		}
		for _, d := range docs {
			if !slices.Contains([]string{d.str("arn"), d.str(spec.kind + "Arn")}, value) {
				continue
			}
			tags := d.obj("tags")
			if tags == nil {
				tags = Document{}
			}
			switch op {
			case "ListTagsForResource":
				return Document{"tags": tags}, nil
			case "TagResource":
				maps.Copy(tags, in.obj("tags"))
			case "UntagResource":
				keys, _ := in["tagKeys"].([]string)
				for _, key := range keys {
					delete(tags, key)
				}
				for _, key := range in.array("tagKeys") {
					if key, ok := key.(string); ok {
						delete(tags, key)
					}
				}
			}
			d["tags"] = tags
			return nil, sc.save(ctx, spec.kind, d.str(spec.key), d)
		}
	}
	return nil, protocol.Errorf(404, "ResourceNotFoundException", "No resource found for ARN %s.", value)
}

var supportedAddons = map[string]string{"vpc-cni": "v1.20.0-eksbuild.1", "coredns": "v1.12.4-eksbuild.1", "kube-proxy": "v1.34.3-eksbuild.1", "aws-ebs-csi-driver": "v1.54.0-eksbuild.1"}

func addonVersion(name string) string { return supportedAddons[name] }
func addonVersions(in Document) []Document {
	items := []Document{}
	for _, name := range slices.Sorted(maps.Keys(supportedAddons)) {
		if in.str("addonName") != "" && in.str("addonName") != name {
			continue
		}
		version := in.str("kubernetesVersion")
		if version == "" {
			version = Version
		}
		items = append(items, Document{"addonName": name, "owner": "aws", "publisher": "eks", "addonVersions": []Document{
			{"addonVersion": addonVersion(name), "architecture": []string{"amd64", "arm64"}, "computeTypes": []string{"ec2"}, "compatibilities": []Document{
				{"clusterVersion": version, "defaultVersion": true, "platformVersions": []string{"*"}},
			}},
		}})
	}
	return items
}
