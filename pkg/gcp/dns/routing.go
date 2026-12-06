package dns

import (
	"encoding/json"
	"slices"
)

type LoadBalancerTarget struct {
	IPAddress, Port, IPProtocol, NetworkURL, Project, Region, LoadBalancerType string
}

type healthTargets struct {
	InternalLoadBalancers []LoadBalancerTarget
	ExternalEndpoints     []string
}

type routingItem struct {
	Weight               float64
	Location             string
	Rrdatas              []string
	HealthCheckedTargets healthTargets
}

type routingItems struct {
	Items         []routingItem
	EnableFencing bool
}

type routingPolicy struct {
	Wrr, Geo      *routingItems
	PrimaryBackup *struct {
		PrimaryTargets   healthTargets
		BackupGeoTargets routingItems
		TrickleTraffic   float64
	}
}

func weighted(items []routingItem, draw float64) []string {
	var total float64
	for _, item := range items {
		total += item.Weight
	}
	if total == 0 {
		if len(items) == 0 {
			return nil
		}
		return items[int(draw*float64(len(items)))].Rrdatas
	}
	point := draw * total
	for _, item := range items {
		point -= item.Weight
		if point < 0 {
			return item.Rrdatas
		}
	}
	return items[len(items)-1].Rrdatas
}

func healthyTargets(targets healthTargets, healthy func(LoadBalancerTarget) bool) []string {
	var data []string
	for _, target := range targets.InternalLoadBalancers {
		if healthy != nil && healthy(target) {
			data = append(data, target.IPAddress)
		}
	}
	return data
}

func targetAddresses(targets healthTargets) []string {
	data := slices.Clone(targets.ExternalEndpoints)
	for _, target := range targets.InternalLoadBalancers {
		data = append(data, target.IPAddress)
	}
	return data
}

func (p routingPolicy) selectData(location string, draw float64, healthy func(LoadBalancerTarget) bool) []string {
	available := func(item routingItem) []string {
		data := append(slices.Clone(item.Rrdatas), item.HealthCheckedTargets.ExternalEndpoints...)
		return append(data, healthyTargets(item.HealthCheckedTargets, healthy)...)
	}
	all := func(item routingItem) []string {
		return append(slices.Clone(item.Rrdatas), targetAddresses(item.HealthCheckedTargets)...)
	}
	geo := func(group routingItems) []string {
		nearest := slices.IndexFunc(group.Items, func(item routingItem) bool { return item.Location == location })
		if nearest < 0 && len(group.Items) > 0 {
			nearest = 0
		}
		if nearest < 0 {
			return nil
		}
		item := group.Items[nearest]
		if data := available(item); len(data) > 0 {
			return data
		}
		if group.EnableFencing {
			return all(item)
		}
		for i, candidate := range group.Items {
			if i != nearest {
				if data := available(candidate); len(data) > 0 {
					return data
				}
			}
		}
		return nil
	}
	anyGeo := func(group routingItems) []string {
		var data []string
		for _, item := range group.Items {
			data = append(data, all(item)...)
		}
		return data
	}
	switch {
	case p.Wrr != nil:
		var eligible []routingItem
		for _, item := range p.Wrr.Items {
			item.Rrdatas = available(item)
			if len(item.Rrdatas) > 0 {
				eligible = append(eligible, item)
			}
		}
		if len(eligible) == 0 {
			var data []string
			for _, item := range p.Wrr.Items {
				data = append(data, all(item)...)
			}
			return data
		}
		return weighted(eligible, draw)
	case p.Geo != nil:
		if data := geo(*p.Geo); len(data) > 0 {
			return data
		}
		return anyGeo(*p.Geo)
	case p.PrimaryBackup != nil:
		primary := healthyTargets(p.PrimaryBackup.PrimaryTargets, healthy)
		if len(primary) > 0 && draw >= p.PrimaryBackup.TrickleTraffic {
			return primary
		}
		if backup := geo(p.PrimaryBackup.BackupGeoTargets); len(backup) > 0 {
			return backup
		}
		if len(primary) > 0 {
			return primary
		}
		return append(targetAddresses(p.PrimaryBackup.PrimaryTargets), anyGeo(p.PrimaryBackup.BackupGeoTargets)...)
	}
	return nil
}

func validateRouting(field string, r RRSet) error {
	var p routingPolicy
	if err := json.Unmarshal(r.RoutingPolicy, &p); err != nil || len(r.Rrdatas) != 0 {
		return invalidValue(field+".routingPolicy", string(r.RoutingPolicy))
	}
	count := 0
	var groups []*routingItems
	if p.Wrr != nil {
		count++
		groups = append(groups, p.Wrr)
	}
	if p.Geo != nil {
		count++
		groups = append(groups, p.Geo)
	}
	if p.PrimaryBackup != nil {
		count++
		groups = append(groups, &p.PrimaryBackup.BackupGeoTargets)
		if p.PrimaryBackup.TrickleTraffic < 0 || p.PrimaryBackup.TrickleTraffic > 1 || len(p.PrimaryBackup.PrimaryTargets.InternalLoadBalancers) == 0 {
			return invalidValue(field+".routingPolicy.primaryBackup", string(r.RoutingPolicy))
		}
		groups = append(groups, &routingItems{Items: []routingItem{{HealthCheckedTargets: p.PrimaryBackup.PrimaryTargets}}})
	}
	if count != 1 {
		return invalidValue(field+".routingPolicy", string(r.RoutingPolicy))
	}
	for _, group := range groups {
		if len(group.Items) == 0 {
			return invalidValue(field+".routingPolicy.items", string(r.RoutingPolicy))
		}
		if err := limit("itemsPerRoutingPolicy", len(group.Items)); err != nil {
			return err
		}
		locations := map[string]bool{}
		for _, item := range group.Items {
			targets := targetAddresses(item.HealthCheckedTargets)
			data := append(slices.Clone(item.Rrdatas), targets...)
			isGeo := group == p.Geo || (p.PrimaryBackup != nil && group == &p.PrimaryBackup.BackupGeoTargets)
			if isGeo && (item.Location == "" || locations[item.Location]) {
				return invalidValue(field+".routingPolicy.location", item.Location)
			}
			locations[item.Location] = true
			if len(targets) > 0 && r.Type != "A" && r.Type != "AAAA" {
				return invalidValue(field+".routingPolicy.healthCheckedTargets", r.Type)
			}
			if item.Weight < 0 || item.Weight > 1000 || len(data) == 0 || (r.Type == "CNAME" && len(data) != 1) {
				return invalidValue(field+".routingPolicy.items", string(r.RoutingPolicy))
			}
			r.Rrdatas = data
			if _, err := parseRRs(r); err != nil {
				return badRequest("Invalid value for '%s.routingPolicy': %v.", field, err)
			}
		}
	}
	return nil
}
