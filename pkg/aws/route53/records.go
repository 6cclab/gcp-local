package route53

import (
	"cmp"
	"encoding/base64"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
	"github.com/6cclab/stackyard/pkg/local/dnsserver"

	"github.com/miekg/dns"
)

func invalidBatch(format string, args ...any) *protocol.Error {
	message := fmt.Sprintf(format, args...)
	err := protocol.Errorf(400, "InvalidChangeBatch", "[%s]", message)
	err.Details = map[string]any{"Messages": []string{message}}
	return err
}

func recordKey(r ResourceRecordSet) string {
	return reverseName(r.Name) + "\x00" + r.Type + "\x00" + r.SetIdentifier
}

func dnsRecord(r ResourceRecordSet) dnsserver.RecordSet {
	out := dnsserver.RecordSet{Name: r.Name, Type: r.Type}
	if r.TTL != nil {
		out.TTL = int(*r.TTL)
	}
	for _, data := range r.ResourceRecords {
		value := data.Value
		if r.Type == "CNAME" {
			value = fqdn(strings.TrimSpace(value))
		}
		out.Rrdatas = append(out.Rrdatas, value)
	}
	return out
}

func validateRecord(zone string, r ResourceRecordSet) error {
	if _, ok := dns.IsDomainName(r.Name); !ok || r.Name == "" || strings.ContainsAny(r.Name, " \t\r\n") || !dnsserver.InZone(r.Name, zone) {
		return invalidBatch("RRSet with DNS name %s is not permitted in zone %s", r.Name, zone)
	}
	if dns.StringToType[r.Type] == 0 || r.Type == "ANY" {
		return invalidBatch("RRSet with DNS name %s has an invalid type %s.", r.Name, r.Type)
	}
	if r.Type == "CNAME" && r.Name == zone {
		return invalidBatch("RRSet of type CNAME with DNS name %s is not permitted at apex in zone %s.", r.Name, zone)
	}
	policies := 0
	for _, configured := range []bool{r.Weight != nil, r.Region != "", r.GeoLocation != nil, r.Failover != "", r.MultiValueAnswer, r.GeoProximityLocation != nil, r.CidrRoutingConfig != nil} {
		if configured {
			policies++
		}
	}
	if policies > 1 || (r.SetIdentifier != "") != (policies == 1) {
		return invalidBatch("RRSet with DNS name %s has an invalid routing policy or set identifier.", r.Name)
	}
	if r.Weight != nil && (*r.Weight < 0 || *r.Weight > 255) {
		return invalidBatch("Weight must be between 0 and 255.")
	}
	if r.Failover != "" && r.Failover != "PRIMARY" && r.Failover != "SECONDARY" {
		return invalidBatch("Failover must be PRIMARY or SECONDARY.")
	}
	if r.AliasTarget != nil {
		if r.TTL != nil || len(r.ResourceRecords) != 0 || r.AliasTarget.DNSName == "" || r.AliasTarget.HostedZoneId == "" {
			return invalidBatch("Alias RRSet with DNS name %s must contain an alias target and must not contain TTL or resource records.", r.Name)
		}
		return nil
	}
	if r.TTL == nil || *r.TTL < 0 || *r.TTL > 2147483647 || len(r.ResourceRecords) == 0 {
		return invalidBatch("RRSet with DNS name %s must contain a valid TTL and at least one resource record.", r.Name)
	}
	if _, err := dnsserver.ParseRecords(dnsRecord(r), false); err != nil {
		return invalidBatch("%v", err)
	}
	return nil
}

func sameRecord(a, b ResourceRecordSet) bool {
	sorted := func(r ResourceRecordSet) ResourceRecordSet {
		r.ResourceRecords = slices.Clone(r.ResourceRecords)
		slices.SortFunc(r.ResourceRecords, func(a, b ResourceRecord) int { return cmp.Compare(a.Value, b.Value) })
		return r
	}
	return reflect.DeepEqual(sorted(a), sorted(b))
}

func (s *Service) changeResourceRecordSets(st *accountState, in *ChangeResourceRecordSetsRequest) (*ChangeResourceRecordSetsResponse, error) {
	z, err := findZone(st, in.HostedZoneId)
	if err != nil {
		return nil, err
	}
	if len(in.ChangeBatch.Changes) == 0 {
		return nil, invalidBatch("The change batch must contain at least one change.")
	}
	for _, change := range in.ChangeBatch.Changes {
		r := change.ResourceRecordSet
		r.Name = fqdn(r.Name)
		r.RecordId = ""
		if r.AliasTarget != nil {
			r.AliasTarget.DNSName = fqdn(r.AliasTarget.DNSName)
			r.AliasTarget.HostedZoneId = shortID(r.AliasTarget.HostedZoneId)
		}
		if len(r.ResourceRecords) == 0 {
			r.ResourceRecords = nil
		}
		key := recordKey(r)
		i := slices.IndexFunc(z.Records, func(item ResourceRecordSet) bool { return recordKey(item) == key })
		description := fmt.Sprintf("[name='%s', type='%s']", r.Name, r.Type)
		switch change.Action {
		case "CREATE", "UPSERT":
			if i >= 0 && change.Action == "CREATE" {
				return nil, invalidBatch("Tried to create resource record set %s but it already exists", description)
			}
			if err := validateRecord(z.Zone.Name, r); err != nil {
				return nil, err
			}
			if i >= 0 {
				z.Records[i] = r
			} else {
				z.Records = append(z.Records, r)
			}
		case "DELETE":
			if i < 0 {
				return nil, invalidBatch("Tried to delete resource record set %s but it was not found", description)
			}
			if !sameRecord(z.Records[i], r) {
				return nil, invalidBatch("Tried to delete resource record set %s but the values provided do not match the current values", description)
			}
			if r.Name == z.Zone.Name && (r.Type == "SOA" || r.Type == "NS") {
				return nil, invalidBatch("Tried to delete resource record set %s but it is required for the hosted zone", description)
			}
			z.Records = slices.Delete(z.Records, i, i+1)
		default:
			return nil, protocol.Errorf(400, "InvalidInput", "Invalid change action: %s", change.Action)
		}
	}
	if err := validateRecordGroups(z.Records); err != nil {
		return nil, err
	}
	return &ChangeResourceRecordSetsResponse{ChangeInfo: s.newChange(st, in.ChangeBatch.Comment)}, nil
}

func policy(r ResourceRecordSet) string {
	switch {
	case r.Weight != nil:
		return "weighted"
	case r.Failover != "":
		return "failover"
	case r.Region != "":
		return "latency"
	case r.GeoLocation != nil:
		return "geolocation"
	case r.MultiValueAnswer:
		return "multivalue"
	case r.GeoProximityLocation != nil:
		return "geoproximity"
	case r.CidrRoutingConfig != nil:
		return "cidr"
	default:
		return "simple"
	}
}

func validateRecordGroups(records []ResourceRecordSet) error {
	policies := map[dnsserver.Key]string{}
	types := map[string]string{}
	for _, r := range records {
		if t := types[r.Name]; t != "" && t != r.Type && (t == "CNAME" || r.Type == "CNAME") {
			return invalidBatch("RRSet of type CNAME with DNS name %s is not permitted as it conflicts with other records with the same DNS name.", r.Name)
		}
		types[r.Name] = r.Type
		k := dnsserver.Key{Name: r.Name, Type: r.Type}
		p := policy(r)
		if previous, ok := policies[k]; ok && previous != p {
			return invalidBatch("RRSet with DNS name %s and type %s has conflicting routing policies.", r.Name, r.Type)
		}
		policies[k] = p
	}
	return nil
}

func (s *Service) listResourceRecordSets(st *accountState, in *ListResourceRecordSetsRequest) (*ListResourceRecordSetsResponse, error) {
	z, err := findZone(st, cmp.Or(in.HostedZoneId, in.Id))
	if err != nil {
		return nil, err
	}
	if in.StartRecordName == "" && (in.StartRecordType != "" || in.StartRecordIdentifier != "") {
		return nil, protocol.Errorf(400, "InvalidInput", "Specify a record name when specifying a record type or identifier.")
	}
	items := z.Records
	slices.SortFunc(items, func(a, b ResourceRecordSet) int { return cmp.Compare(recordKey(a), recordKey(b)) })
	marker := ""
	if in.NextToken != "" {
		decoded, err := base64.RawURLEncoding.DecodeString(in.NextToken)
		if err != nil {
			return nil, protocol.Errorf(400, "InvalidInput", "Invalid record set page token.")
		}
		marker = string(decoded)
	} else if in.StartRecordName != "" {
		marker = recordKey(ResourceRecordSet{Name: fqdn(in.StartRecordName), Type: in.StartRecordType, SetIdentifier: in.StartRecordIdentifier})
	}
	n := limit(in.MaxItems, 300)
	items, next := page(items, marker, n, recordKey)
	out := &ListResourceRecordSetsResponse{ResourceRecordSets: items, MaxItems: n, IsTruncated: next != ""}
	if next != "" {
		record := items[:len(items)+1][len(items)]
		out.NextRecordName, out.NextRecordType, out.NextRecordIdentifier = record.Name, record.Type, record.SetIdentifier
	}
	if in.Id != "" {
		if next != "" {
			out.NextToken = base64.RawURLEncoding.EncodeToString([]byte(next))
		}
		for i := range items {
			r := &items[i]
			r.RecordId = r.Name + " " + r.Type
			if r.SetIdentifier != "" {
				r.RecordId += " " + r.SetIdentifier
			}
		}
	}

	return out, nil
}
