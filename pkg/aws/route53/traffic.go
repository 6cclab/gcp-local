package route53

import (
	"cmp"
	"encoding/json"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/protocol"

	"github.com/google/uuid"
)

func trafficType(document string) (string, error) {
	var p struct{ RecordType string }
	if err := json.Unmarshal([]byte(document), &p); err != nil || p.RecordType == "" {
		return "", protocol.Errorf(400, "InvalidTrafficPolicyDocument", "The traffic policy document must be JSON and specify RecordType.")
	}
	return p.RecordType, nil
}

func (s *Service) createTrafficPolicy(st *accountState, in *CreateTrafficPolicyRequest) (*CreateTrafficPolicyResponse, error) {
	typ, err := trafficType(in.Document)
	if err != nil {
		return nil, err
	}
	for _, versions := range st.Policies {
		if len(versions) > 0 && versions[0].Name == in.Name {
			return nil, protocol.Conflict("TrafficPolicyAlreadyExists", "A traffic policy already exists with name %s.", in.Name)
		}
	}
	p := TrafficPolicy{Id: uuid.NewString(), Version: 1, Name: in.Name, Type: typ, Document: in.Document, Comment: in.Comment}
	st.Policies[p.Id] = []TrafficPolicy{p}
	return &CreateTrafficPolicyResponse{TrafficPolicy: p, Location: trafficLocation(p)}, nil
}

func trafficLocation(p TrafficPolicy) string {
	return PathPrefix + "trafficpolicy/" + p.Id + "/" + strconv.Itoa(p.Version)
}

func noPolicy(id string, version int) error {
	return protocol.NotFound("NoSuchTrafficPolicy", "No traffic policy found with ID %s and version %d.", id, version)
}

func findPolicy(st *accountState, id string, version int) (TrafficPolicy, error) {
	for _, p := range st.Policies[id] {
		if p.Version == version {
			return p, nil
		}
	}
	return TrafficPolicy{}, noPolicy(id, version)
}

func (s *Service) createTrafficPolicyVersion(st *accountState, in *CreateTrafficPolicyVersionRequest) (*CreateTrafficPolicyVersionResponse, error) {
	versions := st.Policies[in.Id]
	if len(versions) == 0 {
		return nil, noPolicy(in.Id, 0)
	}
	typ, err := trafficType(in.Document)
	if err != nil {
		return nil, err
	}
	p := versions[len(versions)-1]
	p.Version++
	p.Document, p.Comment, p.Type = in.Document, in.Comment, typ
	st.Policies[in.Id] = append(versions, p)
	return &CreateTrafficPolicyVersionResponse{TrafficPolicy: p, Location: trafficLocation(p)}, nil
}

func (s *Service) getTrafficPolicy(st *accountState, in *GetTrafficPolicyRequest) (*GetTrafficPolicyResponse, error) {
	p, err := findPolicy(st, in.Id, in.Version)
	return &GetTrafficPolicyResponse{TrafficPolicy: p}, err
}

func (s *Service) updateTrafficPolicyComment(st *accountState, in *UpdateTrafficPolicyCommentRequest) (*UpdateTrafficPolicyCommentResponse, error) {
	for i, p := range st.Policies[in.Id] {
		if p.Version == in.Version {
			p.Comment = in.Comment
			st.Policies[in.Id][i] = p
			return &UpdateTrafficPolicyCommentResponse{TrafficPolicy: p}, nil
		}
	}
	return nil, noPolicy(in.Id, in.Version)
}

func (s *Service) deleteTrafficPolicy(st *accountState, in *DeleteTrafficPolicyRequest) (*DeleteTrafficPolicyResponse, error) {
	for _, instance := range st.Instances {
		if instance.TrafficPolicyId == in.Id && instance.TrafficPolicyVersion == in.Version {
			return nil, protocol.Conflict("TrafficPolicyInUse", "The traffic policy version is used by a traffic policy instance.")
		}
	}
	versions := st.Policies[in.Id]
	for i, p := range versions {
		if p.Version != in.Version {
			continue
		}
		if len(versions) == 1 {
			delete(st.Policies, in.Id)
		} else {
			st.Policies[in.Id] = slices.Delete(versions, i, i+1)
		}
		return &DeleteTrafficPolicyResponse{}, nil
	}
	return nil, noPolicy(in.Id, in.Version)
}

func (s *Service) listTrafficPolicies(st *accountState, in *ListTrafficPoliciesRequest) (*ListTrafficPoliciesResponse, error) {
	var items []TrafficPolicySummary
	for _, id := range slices.Sorted(maps.Keys(st.Policies)) {
		versions := st.Policies[id]
		p := versions[len(versions)-1]
		items = append(items, TrafficPolicySummary{Id: p.Id, Name: p.Name, Type: p.Type, LatestVersion: p.Version, TrafficPolicyCount: len(versions)})
	}
	n := limit(in.MaxItems, 100)
	items, next := page(items, in.TrafficPolicyIdMarker, n, func(p TrafficPolicySummary) string { return p.Id })
	return &ListTrafficPoliciesResponse{TrafficPolicySummaries: items, TrafficPolicyIdMarker: next, IsTruncated: next != "", MaxItems: n}, nil
}

func (s *Service) listTrafficPolicyVersions(st *accountState, in *ListTrafficPolicyVersionsRequest) (*ListTrafficPolicyVersionsResponse, error) {
	items := st.Policies[in.Id]
	if len(items) == 0 {
		return nil, noPolicy(in.Id, 0)
	}
	marker, err := strconv.Atoi(in.TrafficPolicyVersionMarker)
	if in.TrafficPolicyVersionMarker != "" && err != nil {
		return nil, protocol.Errorf(400, "InvalidInput", "Invalid traffic policy version marker.")
	}
	start, _ := slices.BinarySearchFunc(items, marker, func(p TrafficPolicy, v int) int { return cmp.Compare(p.Version, v) })
	items = items[start:]
	n := limit(in.MaxItems, 100)
	out := &ListTrafficPolicyVersionsResponse{TrafficPolicies: items[:min(n, len(items))], MaxItems: n}
	if len(items) > n {
		out.IsTruncated = true
		out.TrafficPolicyVersionMarker = strconv.Itoa(items[n].Version)
	}
	return out, nil
}

func (s *Service) createTrafficPolicyInstance(st *accountState, in *CreateTrafficPolicyInstanceRequest) (*CreateTrafficPolicyInstanceResponse, error) {
	z, err := findZone(st, in.HostedZoneId)
	if err != nil {
		return nil, err
	}
	p, err := findPolicy(st, in.TrafficPolicyId, in.TrafficPolicyVersion)
	if err != nil {
		return nil, err
	}
	i := TrafficPolicyInstance{Id: uuid.NewString(), HostedZoneId: shortID(z.Zone.Id), Name: fqdn(in.Name), TTL: in.TTL, State: "Applied",
		TrafficPolicyId: p.Id, TrafficPolicyVersion: p.Version, TrafficPolicyType: p.Type,
	}
	for _, existing := range st.Instances {
		if instanceKey(existing) == instanceKey(i) {
			return nil, protocol.Conflict("TrafficPolicyInstanceAlreadyExists", "A traffic policy instance already exists for %s.", i.Name)
		}
	}
	st.Instances[i.Id] = i
	return &CreateTrafficPolicyInstanceResponse{TrafficPolicyInstance: i, Location: PathPrefix + "trafficpolicyinstance/" + i.Id}, nil
}

func findInstance(st *accountState, id string) (TrafficPolicyInstance, error) {
	i, ok := st.Instances[id]
	if !ok {
		return i, protocol.NotFound("NoSuchTrafficPolicyInstance", "No traffic policy instance found with ID: %s", id)
	}
	return i, nil
}

func (s *Service) getTrafficPolicyInstance(st *accountState, in *GetTrafficPolicyInstanceRequest) (*GetTrafficPolicyInstanceResponse, error) {
	i, err := findInstance(st, in.Id)
	return &GetTrafficPolicyInstanceResponse{TrafficPolicyInstance: i}, err
}

func (s *Service) updateTrafficPolicyInstance(st *accountState, in *UpdateTrafficPolicyInstanceRequest) (*UpdateTrafficPolicyInstanceResponse, error) {
	i, err := findInstance(st, in.Id)
	if err != nil {
		return nil, err
	}
	p, err := findPolicy(st, in.TrafficPolicyId, in.TrafficPolicyVersion)
	if err != nil {
		return nil, err
	}
	i.TTL, i.TrafficPolicyId, i.TrafficPolicyVersion, i.TrafficPolicyType = in.TTL, p.Id, p.Version, p.Type
	st.Instances[in.Id] = i
	return &UpdateTrafficPolicyInstanceResponse{TrafficPolicyInstance: i}, nil
}

func (s *Service) deleteTrafficPolicyInstance(st *accountState, in *DeleteTrafficPolicyInstanceRequest) (*DeleteTrafficPolicyInstanceResponse, error) {
	if _, err := findInstance(st, in.Id); err != nil {
		return nil, err
	}
	delete(st.Instances, in.Id)
	return &DeleteTrafficPolicyInstanceResponse{}, nil
}

func (s *Service) getTrafficPolicyInstanceCount(st *accountState, _ *GetTrafficPolicyInstanceCountRequest) (*GetTrafficPolicyInstanceCountResponse, error) {
	return &GetTrafficPolicyInstanceCountResponse{TrafficPolicyInstanceCount: len(st.Instances)}, nil
}

func instanceKey(i TrafficPolicyInstance) string {
	return i.HostedZoneId + "\x00" + i.Name + "\x00" + i.TrafficPolicyType
}

func listInstances(st *accountState, keep func(TrafficPolicyInstance) bool, zone, name, typ string, n int) ([]TrafficPolicyInstance, TrafficPolicyInstance) {
	var items []TrafficPolicyInstance
	for _, i := range st.Instances {
		if keep(i) {
			items = append(items, i)
		}
	}
	slices.SortFunc(items, func(a, b TrafficPolicyInstance) int { return cmp.Compare(instanceKey(a), instanceKey(b)) })
	items, next := page(items, strings.Join([]string{shortID(zone), fqdn(name), typ}, "\x00"), n, instanceKey)
	if next != "" {
		return items, items[:len(items)+1][len(items)]
	}
	return items, TrafficPolicyInstance{}
}

func (s *Service) listTrafficPolicyInstances(st *accountState, in *ListTrafficPolicyInstancesRequest) (*ListTrafficPolicyInstancesResponse, error) {
	items, next := listInstances(st, func(TrafficPolicyInstance) bool { return true }, in.HostedZoneIdMarker, in.TrafficPolicyInstanceNameMarker, in.TrafficPolicyInstanceTypeMarker, limit(in.MaxItems, 100))
	return &ListTrafficPolicyInstancesResponse{TrafficPolicyInstances: items, HostedZoneIdMarker: next.HostedZoneId, TrafficPolicyInstanceNameMarker: next.Name, TrafficPolicyInstanceTypeMarker: next.TrafficPolicyType, IsTruncated: next.Id != ""}, nil
}

func (s *Service) listTrafficPolicyInstancesByHostedZone(st *accountState, in *ListTrafficPolicyInstancesByHostedZoneRequest) (*ListTrafficPolicyInstancesByHostedZoneResponse, error) {
	if _, err := findZone(st, in.HostedZoneId); err != nil {
		return nil, err
	}
	keep := func(i TrafficPolicyInstance) bool { return i.HostedZoneId == shortID(in.HostedZoneId) }
	n := limit(in.MaxItems, 100)
	items, next := listInstances(st, keep, in.HostedZoneId, in.TrafficPolicyInstanceNameMarker, in.TrafficPolicyInstanceTypeMarker, n)
	return &ListTrafficPolicyInstancesByHostedZoneResponse{TrafficPolicyInstances: items, TrafficPolicyInstanceNameMarker: next.Name, TrafficPolicyInstanceTypeMarker: next.TrafficPolicyType, IsTruncated: next.Id != "", MaxItems: n}, nil
}

func (s *Service) listTrafficPolicyInstancesByPolicy(st *accountState, in *ListTrafficPolicyInstancesByPolicyRequest) (*ListTrafficPolicyInstancesByPolicyResponse, error) {
	if _, err := findPolicy(st, in.TrafficPolicyId, in.TrafficPolicyVersion); err != nil {
		return nil, err
	}
	keep := func(i TrafficPolicyInstance) bool {
		return i.TrafficPolicyId == in.TrafficPolicyId && i.TrafficPolicyVersion == in.TrafficPolicyVersion
	}
	items, next := listInstances(st, keep, in.HostedZoneIdMarker, in.TrafficPolicyInstanceNameMarker, in.TrafficPolicyInstanceTypeMarker, limit(in.MaxItems, 100))
	return &ListTrafficPolicyInstancesByPolicyResponse{TrafficPolicyInstances: items, HostedZoneIdMarker: next.HostedZoneId, TrafficPolicyInstanceNameMarker: next.Name, TrafficPolicyInstanceTypeMarker: next.TrafficPolicyType, IsTruncated: next.Id != ""}, nil
}
