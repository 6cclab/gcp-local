package providers

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/cloudformation/template"
)

// Route 53 record sets in a hosted zone, which SAM's Domain property makes.
// The file's name sorts after registry.go so that the entries are added after
// the registry is built.
func init() {
	registry["AWS::Route53::RecordSet"] = route53Records(false)
	registry["AWS::Route53::RecordSetGroup"] = route53Records(true)
}

// recordSet turns a CloudFormation record set into Route 53's.
func recordSet(p Object) Object {
	out := pick(p, "Name Type SetIdentifier Weight Region Failover HealthCheckId MultiValueAnswer GeoLocation TTL")
	if ttl, ok := out["TTL"]; ok {
		if n, err := strconv.Atoi(template.String(ttl)); err == nil {
			out["TTL"] = n
		}
	}
	if values, ok := p["ResourceRecords"].([]any); ok {
		records := make([]any, len(values))
		for i, v := range values {
			records[i] = Object{"Value": v}
		}
		out["ResourceRecords"] = records
	}
	if alias, ok := p["AliasTarget"].(Object); ok {
		target := pick(alias, "DNSName HostedZoneId EvaluateTargetHealth")
		if _, ok := target["EvaluateTargetHealth"]; !ok {
			target["EvaluateTargetHealth"] = false
		}
		out["AliasTarget"] = target
	}
	return out
}

func recordKey(rs Object) string {
	return strings.ToLower(str(rs, "Name")) + "|" + str(rs, "Type") + "|" + str(rs, "SetIdentifier")
}

// zoneID finds the hosted zone a record set or group names.
func zoneID(ctx context.Context, c Client, p Object) (string, error) {
	if id := str(p, "HostedZoneId"); id != "" {
		return strings.TrimPrefix(id, "/hostedzone/"), nil
	}
	name := str(p, "HostedZoneName")
	if name == "" {
		return "", fmt.Errorf("a record set needs HostedZoneId or HostedZoneName")
	}
	name = strings.TrimSuffix(name, ".") + "."
	out, err := c.Call(ctx, "route53", "ListHostedZonesByName", Object{"DNSName": name})
	if err != nil {
		return "", err
	}
	zones, _ := out["HostedZones"].([]any)
	for _, item := range zones {
		if zone, ok := item.(Object); ok && strings.EqualFold(str(zone, "Name"), name) {
			return strings.TrimPrefix(str(zone, "Id"), "/hostedzone/"), nil
		}
	}
	return "", fmt.Errorf("no hosted zone named %s", name)
}

func route53Records(group bool) Provider {
	sets := func(p Object) []Object {
		if !group {
			return []Object{p}
		}
		var out []Object
		items, _ := p["RecordSets"].([]any)
		for _, item := range items {
			if rs, ok := item.(Object); ok {
				out = append(out, rs)
			}
		}
		return out
	}
	change := func(ctx context.Context, c Client, zone, action string, items []Object) error {
		if len(items) == 0 {
			return nil
		}
		changes := make([]any, len(items))
		for i, rs := range items {
			changes[i] = Object{"Action": action, "ResourceRecordSet": recordSet(rs)}
		}
		_, err := c.Call(ctx, "route53", "ChangeResourceRecordSets", Object{"HostedZoneId": zone, "ChangeBatch": Object{"Changes": changes}})
		return err
	}
	return Provider{
		ReplaceOn: []string{"HostedZoneId", "HostedZoneName"},
		Create: func(ctx context.Context, c Client, name string, p Object) (State, error) {
			zone, err := zoneID(ctx, c, p)
			if err != nil {
				return State{}, err
			}
			if err := change(ctx, c, zone, "UPSERT", sets(p)); err != nil {
				return State{}, err
			}
			ref := name
			if !group {
				ref = str(p, "Name")
			}
			return state(name, ref, nil), nil
		},
		Update: func(ctx context.Context, c Client, s State, old, next Object) (State, error) {
			zone, err := zoneID(ctx, c, next)
			if err != nil {
				return s, err
			}
			kept := map[string]bool{}
			for _, rs := range sets(next) {
				kept[recordKey(rs)] = true
			}
			var removed []Object
			for _, rs := range sets(old) {
				if !kept[recordKey(rs)] {
					removed = append(removed, rs)
				}
			}
			if err := change(ctx, c, zone, "UPSERT", sets(next)); err != nil {
				return s, err
			}
			return s, change(ctx, c, zone, "DELETE", removed)
		},
		Delete: func(ctx context.Context, c Client, _ State, p Object) error {
			zone, err := zoneID(ctx, c, p)
			if err != nil {
				return err
			}
			return change(ctx, c, zone, "DELETE", sets(p))
		},
	}
}
