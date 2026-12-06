package ec2

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

func (s *Service) registerInventory() {
	s.registerImages()
	s.registerKeys()
	s.registerEBS()
	s.registerLaunchTemplates()
	s.registerTags()
	s.registerNetworkOptions()
	register(s, "DescribeRegions", func(r request, in *DescribeRegionsRequest) (*DescribeRegionsResult, error) {
		out := &DescribeRegionsResult{}
		regions := []string{"us-east-1", "us-east-2", "us-west-1", "us-west-2", "eu-west-1", "eu-west-2", "eu-central-1", "ap-southeast-1", "ap-southeast-2", "ap-northeast-1", "ca-central-1", "sa-east-1"}
		if !slices.Contains(regions, r.region) {
			regions = append(regions, r.region)
			slices.Sort(regions)
		}
		for _, name := range regions {
			endpoint := "ec2." + name + ".amazonaws.com"
			if (len(in.RegionNames) == 0 || slices.Contains(in.RegionNames, name)) && matches(in.Filters, nil, fields{"region-name": {name}, "endpoint": {endpoint}, "opt-in-status": {"opt-in-not-required"}}) {
				out.Regions = append(out.Regions, Region{RegionName: name, Endpoint: endpoint, OptInStatus: "opt-in-not-required"})
			}
		}
		return out, nil
	})
	register(s, "DescribeAvailabilityZones", func(r request, in *DescribeAvailabilityZonesRequest) (*DescribeAvailabilityZonesResult, error) {
		out := &DescribeAvailabilityZonesResult{}
		for _, z := range zones(r.region) {
			id := zoneID(r.region, z)
			if (len(in.ZoneNames) == 0 || slices.Contains(in.ZoneNames, z)) && (len(in.ZoneIds) == 0 || slices.Contains(in.ZoneIds, id)) &&
				matches(in.Filters, nil, fields{"region-name": {r.region}, "zone-name": {z}, "zone-id": {id}, "state": {"available"}, "zone-type": {"availability-zone"}, "opt-in-status": {"opt-in-not-required"}, "group-name": {r.region}, "network-border-group": {r.region}}) {
				out.AvailabilityZones = append(out.AvailabilityZones, AvailabilityZone{ZoneName: z, ZoneId: id, RegionName: r.region, State: "available", ZoneType: "availability-zone", OptInStatus: "opt-in-not-required", GroupName: r.region, NetworkBorderGroup: r.region})
			}
		}
		return out, nil
	})
	register(s, "DescribeAccountAttributes", func(r request, in *DescribeAccountAttributesRequest) (*DescribeAccountAttributesResult, error) {
		defaultID := "none"
		if v, err := findDefaultVPC(r); err == nil {
			defaultID = v.VpcId
		} else if !isCode(err, "VPCIdNotSpecified") {
			return nil, err
		}
		out := &DescribeAccountAttributesResult{}
		for _, a := range []struct{ name, value string }{{"supported-platforms", "VPC"}, {"default-vpc", defaultID}, {"vpc-max-security-groups-per-interface", "5"}, {"max-elastic-ips", "5"}, {"vpc-max-elastic-ips", "5"}} {
			if len(in.AttributeNames) == 0 || slices.Contains(in.AttributeNames, a.name) {
				out.AccountAttributes = append(out.AccountAttributes, AccountAttribute{AttributeName: a.name, AttributeValues: []AccountAttributeValue{{AttributeValue: a.value}}})
			}
		}
		return out, nil
	})
	register(s, "DescribeInstanceTypes", func(r request, in *DescribeInstanceTypesRequest) (*DescribeInstanceTypesResult, error) {
		out := &DescribeInstanceTypesResult{}
		for _, t := range instanceTypes() {
			if (len(in.InstanceTypes) == 0 || slices.Contains(in.InstanceTypes, t.InstanceType)) && matches(in.Filters, nil, fields{"instance-type": {t.InstanceType},
				"processor-info.supported-architecture": t.ProcessorInfo.SupportedArchitectures, "current-generation": {fmt.Sprint(val(t.CurrentGeneration))}, "free-tier-eligible": {fmt.Sprint(val(t.FreeTierEligible))}}) {
				out.InstanceTypes = append(out.InstanceTypes, t)
			}
		}
		return out, nil
	})
	register(s, "DescribeInstanceTypeOfferings", func(r request, in *DescribeInstanceTypeOfferingsRequest) (*DescribeInstanceTypeOfferingsResult, error) {
		out := &DescribeInstanceTypeOfferingsResult{}
		locationType := fallback(in.LocationType, "region")
		locations := []string{r.region}
		if locationType == "availability-zone" || locationType == "availability-zone-id" {
			locations = zones(r.region)
			if locationType == "availability-zone-id" {
				for i, z := range locations {
					locations[i] = zoneID(r.region, z)
				}
			}
		}
		for _, t := range instanceTypes() {
			for _, l := range locations {
				if matches(in.Filters, nil, fields{"instance-type": {t.InstanceType}, "location": {l}}) {
					out.InstanceTypeOfferings = append(out.InstanceTypeOfferings, InstanceTypeOffering{InstanceType: t.InstanceType, LocationType: locationType, Location: l})
				}
			}
		}
		return out, nil
	})
}

func instanceTypes() []InstanceTypeInfo {
	var out []InstanceTypeInfo
	for _, family := range []string{"t2", "t3", "t3a", "t4g", "m5", "m6i", "m7g", "c5", "c6i", "c7g", "r5"} {
		arch := "x86_64"
		if strings.HasSuffix(family, "g") {
			arch = "arm64"
		}
		sizes := []struct {
			name     string
			cpu, mem int
		}{{"large", 2, 8192}, {"xlarge", 4, 16384}}
		if family[0] == 't' {
			sizes = append([]struct {
				name     string
				cpu, mem int
			}{{"nano", 2, 512}, {"micro", 2, 1024}, {"small", 2, 2048}, {"medium", 2, 4096}}, sizes...)
		}
		for _, size := range sizes {
			cpu := size.cpu
			if family == "t2" && size.mem <= 2048 {
				cpu = 1
			}
			out = append(out, InstanceTypeInfo{InstanceType: family + "." + size.name, CurrentGeneration: ptr(family != "t2"), FreeTierEligible: ptr(size.name == "micro"),
				SupportedInRegion: ptr(true), SupportedUsageClasses: []string{"on-demand"}, SupportedRootDeviceTypes: []string{"ebs"}, SupportedVirtualizationTypes: []string{"hvm"},
				ProcessorInfo: &ProcessorInfo{SupportedArchitectures: []string{arch}}, VCpuInfo: &VCpuInfo{DefaultVCpus: ptr(cpu)}, MemoryInfo: &MemoryInfo{SizeInMiB: ptr(int64(size.mem))},
				InstanceStorageSupported: ptr(false), BurstablePerformanceSupported: ptr(family[0] == 't')})
		}
	}
	return out
}

func tagsForResource(body map[string]json.RawMessage) (string, []Tag, error) {
	name := "Tags"
	if _, ok := body["NetworkInterfaceId"]; ok && body["PrivateIpAddresses"] != nil {
		name = "TagSet"
	}
	var tags []Tag
	if body[name] != nil {
		if err := json.Unmarshal(body[name], &tags); err != nil {
			return name, nil, err
		}
	}
	return name, tags, nil
}

func updateTags(r request, ids []string, tags []Tag, remove bool) error {
	for _, id := range ids {
		var kind string
		var raw []byte
		if err := r.QueryRow(`SELECT kind,body FROM ec2_resources WHERE region=? AND id=? AND kind!='volume-modification'`, r.region, id).Scan(&kind, &raw); err != nil {
			return fault("InvalidID", "The resource ID '%s' does not exist", id)
		}
		var body map[string]json.RawMessage
		if err := json.Unmarshal(raw, &body); err != nil {
			return err
		}
		name, current, err := tagsForResource(body)
		if err != nil {
			return err
		}
		if remove && len(tags) == 0 {
			current = slices.DeleteFunc(current, func(tag Tag) bool { return strings.HasPrefix(tag.Key, "aws:") })
		}
		for _, t := range tags {
			if t.Key == "" || len(t.Key) > 127 || len(t.Value) > 256 || strings.HasPrefix(t.Key, "aws:") {
				return invalid("Invalid tag key or value: %s", t.Key)
			}
			i := slices.IndexFunc(current, func(x Tag) bool { return x.Key == t.Key })
			if remove {
				if i >= 0 && (t.Value == "" || t.Value == current[i].Value) {
					current = slices.Delete(current, i, i+1)
				}
			} else if i < 0 {
				current = append(current, t)
			} else {
				current[i] = t
			}
		}
		if len(current) > 50 {
			return fault("TagLimitExceeded", "The maximum number of tags is 50.")
		}
		body[name], err = json.Marshal(current)
		if err != nil {
			return err
		}
		if err := put(r, resource{kind: kind}, id, body); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) registerTags() {
	register(s, "CreateTags", func(r request, in *CreateTagsRequest) (*success, error) {
		return done(updateTags(r, in.Resources, in.Tags, false))
	})
	register(s, "DeleteTags", func(r request, in *DeleteTagsRequest) (*success, error) {
		return done(updateTags(r, in.Resources, in.Tags, true))
	})
	register(s, "DescribeTags", func(r request, in *DescribeTagsRequest) (*DescribeTagsResult, error) {
		rows, err := r.Query(`SELECT kind,id,body FROM ec2_resources WHERE region=? AND (json_type(body,'$.Tags')='array' OR json_type(body,'$.TagSet')='array') ORDER BY kind,id`, r.region)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		out := &DescribeTagsResult{Tags: []TagDescription{}}
		for rows.Next() {
			var kind, id string
			var raw []byte
			if err := rows.Scan(&kind, &id, &raw); err != nil {
				return nil, err
			}
			var body map[string]json.RawMessage
			if err := json.Unmarshal(raw, &body); err != nil {
				return nil, err
			}
			_, tags, err := tagsForResource(body)
			if err != nil {
				return nil, err
			}
			for _, tag := range tags {
				if matches(in.Filters, nil, fields{"resource-type": {kind}, "resource-id": {id}, "key": {tag.Key}, "value": {tag.Value}}) {
					out.Tags = append(out.Tags, TagDescription{ResourceType: kind, ResourceId: id, Key: tag.Key, Value: tag.Value})
				}
			}
		}
		return out, rows.Err()
	})
}
