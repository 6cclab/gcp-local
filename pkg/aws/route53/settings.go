package route53

import (
	"maps"
	"slices"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/protocol"

	"github.com/google/uuid"
)

func tagKey(st *accountState, typ, id string) (string, error) {
	var err error
	switch typ {
	case "hostedzone":
		_, err = findZone(st, id)
	case "healthcheck":
		_, err = findHealth(st, id)
	default:
		err = protocol.Errorf(400, "InvalidInput", "Invalid resource type: %s", typ)
	}
	return typ + "/" + shortID(id), err
}

func (s *Service) changeTagsForResource(st *accountState, in *ChangeTagsForResourceRequest) (*ChangeTagsForResourceResponse, error) {
	key, err := tagKey(st, in.ResourceType, in.ResourceId)
	if err != nil {
		return nil, err
	}
	tags := st.Tags[key]
	if tags == nil {
		tags = map[string]string{}
		st.Tags[key] = tags
	}
	for _, tag := range in.RemoveTagKeys {
		delete(tags, tag)
	}
	for _, tag := range in.AddTags {
		tags[tag.Key] = tag.Value
	}
	return &ChangeTagsForResourceResponse{}, nil
}

func tagsFor(st *accountState, typ, id string) (ResourceTagSet, error) {
	key, err := tagKey(st, typ, id)
	if err != nil {
		return ResourceTagSet{}, err
	}
	out := ResourceTagSet{ResourceType: typ, ResourceId: shortID(id)}
	for _, name := range slices.Sorted(maps.Keys(st.Tags[key])) {
		out.Tags = append(out.Tags, Tag{Key: name, Value: st.Tags[key][name]})
	}
	return out, nil
}

func (s *Service) listTagsForResource(st *accountState, in *ListTagsForResourceRequest) (*ListTagsForResourceResponse, error) {
	tags, err := tagsFor(st, in.ResourceType, in.ResourceId)
	return &ListTagsForResourceResponse{ResourceTagSet: tags}, err
}

func (s *Service) listTagsForResources(st *accountState, in *ListTagsForResourcesRequest) (*ListTagsForResourcesResponse, error) {
	out := &ListTagsForResourcesResponse{}
	for _, id := range in.ResourceIds {
		tags, err := tagsFor(st, in.ResourceType, id)
		if err != nil {
			return nil, err
		}
		out.ResourceTagSets = append(out.ResourceTagSets, tags)
	}
	return out, nil
}

func (s *Service) createQueryLoggingConfig(st *accountState, in *CreateQueryLoggingConfigRequest) (*CreateQueryLoggingConfigResponse, error) {
	z, err := findZone(st, in.HostedZoneId)
	if err != nil {
		return nil, err
	}
	key := shortID(z.Zone.Id)
	if z.Zone.Config.PrivateZone {
		return nil, protocol.Errorf(400, "InvalidInput", "Query logging requires a public hosted zone.")
	}
	for _, config := range st.Logs {
		if config.HostedZoneId == key {
			return nil, protocol.Conflict("QueryLoggingConfigAlreadyExists", "A query logging configuration already exists for this hosted zone.")
		}
	}
	c := QueryLoggingConfig{Id: uuid.NewString(), HostedZoneId: key, CloudWatchLogsLogGroupArn: in.CloudWatchLogsLogGroupArn}
	st.Logs[c.Id] = c
	return &CreateQueryLoggingConfigResponse{QueryLoggingConfig: c, Location: PathPrefix + "queryloggingconfig/" + c.Id}, nil
}

func noLogging(id string) error {
	return protocol.NotFound("NoSuchQueryLoggingConfig", "No query logging configuration found with ID: %s", id)
}

func (s *Service) getQueryLoggingConfig(st *accountState, in *GetQueryLoggingConfigRequest) (*GetQueryLoggingConfigResponse, error) {
	c, ok := st.Logs[in.Id]
	if !ok {
		return nil, noLogging(in.Id)
	}
	return &GetQueryLoggingConfigResponse{QueryLoggingConfig: c}, nil
}

func (s *Service) deleteQueryLoggingConfig(st *accountState, in *DeleteQueryLoggingConfigRequest) (*DeleteQueryLoggingConfigResponse, error) {
	if _, ok := st.Logs[in.Id]; !ok {
		return nil, noLogging(in.Id)
	}
	delete(st.Logs, in.Id)
	return &DeleteQueryLoggingConfigResponse{}, nil
}

func (s *Service) listQueryLoggingConfigs(st *accountState, in *ListQueryLoggingConfigsRequest) (*ListQueryLoggingConfigsResponse, error) {
	var items []QueryLoggingConfig
	for _, id := range slices.Sorted(maps.Keys(st.Logs)) {
		c := st.Logs[id]
		if in.HostedZoneId == "" || shortID(in.HostedZoneId) == c.HostedZoneId {
			items = append(items, c)
		}
	}
	items, next := page(items, in.NextToken, limit(in.MaxResults, 100), func(c QueryLoggingConfig) string { return c.Id })
	return &ListQueryLoggingConfigsResponse{QueryLoggingConfigs: items, NextToken: next}, nil
}

func (s *Service) enableHostedZoneDNSSEC(st *accountState, in *EnableHostedZoneDNSSECRequest) (*EnableHostedZoneDNSSECResponse, error) {
	z, err := findZone(st, in.HostedZoneId)
	if err != nil {
		return nil, err
	}
	if z.Zone.Config.PrivateZone {
		return nil, protocol.Errorf(400, "InvalidInput", "DNSSEC requires a public hosted zone.")
	}
	z.DNSSEC = true
	return &EnableHostedZoneDNSSECResponse{ChangeInfo: s.newChange(st, "")}, nil
}

func (s *Service) disableHostedZoneDNSSEC(st *accountState, in *DisableHostedZoneDNSSECRequest) (*DisableHostedZoneDNSSECResponse, error) {
	z, err := findZone(st, in.HostedZoneId)
	if err != nil {
		return nil, err
	}
	z.DNSSEC = false
	return &DisableHostedZoneDNSSECResponse{ChangeInfo: s.newChange(st, "")}, nil
}

func (s *Service) getDNSSEC(st *accountState, in *GetDNSSECRequest) (*GetDNSSECResponse, error) {
	z, err := findZone(st, in.HostedZoneId)
	if err != nil {
		return nil, err
	}
	status := "NOT_SIGNING"
	if z.DNSSEC {
		status = "SIGNING"
	}
	out := &GetDNSSECResponse{Status: DNSSECStatus{ServeSignature: status}}
	for _, name := range slices.Sorted(maps.Keys(z.Keys)) {
		out.KeySigningKeys = append(out.KeySigningKeys, z.Keys[name])
	}
	return out, nil
}

func (s *Service) createKeySigningKey(st *accountState, in *CreateKeySigningKeyRequest) (*CreateKeySigningKeyResponse, error) {
	z, err := findZone(st, in.HostedZoneId)
	if err != nil {
		return nil, err
	}
	if _, ok := z.Keys[in.Name]; ok {
		return nil, protocol.Conflict("KeySigningKeyAlreadyExists", "A key-signing key already exists with name %s.", in.Name)
	}
	if in.Name == "" || in.KeyManagementServiceArn == "" || (in.Status != "ACTIVE" && in.Status != "INACTIVE") || z.Zone.Config.PrivateZone {
		return nil, protocol.Errorf(400, "InvalidInput", "Specify a name, key ARN, and ACTIVE or INACTIVE status for a public hosted zone.")
	}
	now := s.now().UTC()
	key := KeySigningKey{Name: in.Name, KmsArn: in.KeyManagementServiceArn, Status: in.Status, CreatedDate: now, LastModifiedDate: now}
	z.Keys[in.Name] = key
	return &CreateKeySigningKeyResponse{ChangeInfo: s.newChange(st, ""), KeySigningKey: key, Location: PathPrefix + "keysigningkey/" + shortID(z.Zone.Id) + "/" + in.Name}, nil
}

func signingKey(st *accountState, zoneID, name string) (*zoneState, KeySigningKey, error) {
	z, err := findZone(st, zoneID)
	if err != nil {
		return nil, KeySigningKey{}, err
	}
	k, ok := z.Keys[name]
	if !ok {
		return nil, KeySigningKey{}, protocol.NotFound("NoSuchKeySigningKey", "No key-signing key found with name %s.", name)
	}
	return z, k, nil
}

func (s *Service) setKeyStatus(st *accountState, zoneID, name, status string) (ChangeInfo, error) {
	z, key, err := signingKey(st, zoneID, name)
	if err != nil {
		return ChangeInfo{}, err
	}
	key.Status, key.LastModifiedDate = status, s.now().UTC()
	z.Keys[name] = key
	return s.newChange(st, ""), nil
}

func (s *Service) activateKeySigningKey(st *accountState, in *ActivateKeySigningKeyRequest) (*ActivateKeySigningKeyResponse, error) {
	c, err := s.setKeyStatus(st, in.HostedZoneId, in.Name, "ACTIVE")
	return &ActivateKeySigningKeyResponse{ChangeInfo: c}, err
}

func (s *Service) deactivateKeySigningKey(st *accountState, in *DeactivateKeySigningKeyRequest) (*DeactivateKeySigningKeyResponse, error) {
	c, err := s.setKeyStatus(st, in.HostedZoneId, in.Name, "INACTIVE")
	return &DeactivateKeySigningKeyResponse{ChangeInfo: c}, err
}

func (s *Service) deleteKeySigningKey(st *accountState, in *DeleteKeySigningKeyRequest) (*DeleteKeySigningKeyResponse, error) {
	z, k, err := signingKey(st, in.HostedZoneId, in.Name)
	if err != nil {
		return nil, err
	}
	if strings.EqualFold(k.Status, "ACTIVE") {
		return nil, protocol.Errorf(400, "InvalidKSKState", "Deactivate the key-signing key before deleting it.")
	}
	delete(z.Keys, in.Name)
	return &DeleteKeySigningKeyResponse{ChangeInfo: s.newChange(st, "")}, nil
}
