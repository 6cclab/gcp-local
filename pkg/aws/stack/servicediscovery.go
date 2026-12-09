package stack

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/google/uuid"

	"github.com/6cclab/stackyard/pkg/aws/route53"
	"github.com/6cclab/stackyard/pkg/aws/servicediscovery"
)

func init() {
	register("servicediscovery", 43, func(s *Stack) error {
		svc := servicediscovery.Open(s.StateDir(), s.Clock())
		// The zones and records of DNS namespaces go to Route 53, which opens
		// later: the hook looks it up when a request needs it.
		svc.SetDNS(cloudMapDNS{s})
		s.OnClose(svc.Close)
		s.Add("servicediscovery", svc.Table(), svc.Handler(), servicediscovery.TargetPrefix)
		s.Provide("servicediscovery", svc)
		return nil
	})
}

// cloudMapDNS keeps Cloud Map's hosted zones and records in Route 53, by
// calling its operations in-process as the caller of the Cloud Map request.
type cloudMapDNS struct{ s *Stack }

func (d cloudMapDNS) call(ctx context.Context, operation string, in, out any) error {
	table := d.s.Tables["route53"]
	if table == nil || !d.s.cfg.Enabled("route53") {
		return nil
	}
	body, err := json.Marshal(in)
	if err != nil {
		return err
	}
	res, err := table.CallJSON(ctx, operation, body)
	if err != nil {
		return err
	}
	if out != nil {
		return json.Unmarshal(res, out)
	}
	return nil
}

func (d cloudMapDNS) CreateZone(ctx context.Context, name, vpcID, vpcRegion string) (string, error) {
	in := route53.CreateHostedZoneRequest{Name: name, CallerReference: "cloudmap-" + uuid.NewString(),
		HostedZoneConfig: &route53.HostedZoneConfig{Comment: "Created by AWS Cloud Map"}}
	if vpcID != "" {
		in.VPC = &route53.VPC{VPCId: vpcID, VPCRegion: vpcRegion}
		in.HostedZoneConfig.PrivateZone = true
	}
	var out route53.CreateHostedZoneResponse
	if err := d.call(ctx, "CreateHostedZone", in, &out); err != nil {
		return "", err
	}
	return strings.TrimPrefix(out.HostedZone.Id, "/hostedzone/"), nil
}

func (d cloudMapDNS) DeleteZone(ctx context.Context, zoneID string) error {
	return d.call(ctx, "DeleteHostedZone", route53.DeleteHostedZoneRequest{Id: zoneID}, nil)
}

func (d cloudMapDNS) Change(ctx context.Context, zoneID string, upsert, remove []servicediscovery.Record) error {
	var changes []route53.Change
	for _, r := range remove {
		changes = append(changes, route53.Change{Action: "DELETE", ResourceRecordSet: recordSet(r)})
	}
	for _, r := range upsert {
		changes = append(changes, route53.Change{Action: "UPSERT", ResourceRecordSet: recordSet(r)})
	}
	return d.call(ctx, "ChangeResourceRecordSets", route53.ChangeResourceRecordSetsRequest{HostedZoneId: zoneID, ChangeBatch: route53.ChangeBatch{
		Comment: "Updated by AWS Cloud Map", Changes: changes}}, nil)
}

func recordSet(r servicediscovery.Record) route53.ResourceRecordSet {
	set := route53.ResourceRecordSet{Name: r.Name, Type: r.Type, SetIdentifier: r.SetID, TTL: &r.TTL}
	if r.SetID != "" {
		if r.Weighted {
			weight := int64(1)
			set.Weight = &weight
		} else {
			set.MultiValueAnswer = true
		}
	}
	for _, v := range r.Values {
		set.ResourceRecords = append(set.ResourceRecords, route53.ResourceRecord{Value: v})
	}
	return set
}
