package dns

import (
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

var quotas = map[string]int{
	"managedZones": 10000, "rrsetsPerManagedZone": 10000, "resourceRecordsPerRrset": 10000,
	"rrsetAdditionsPerChange": 1000, "rrsetDeletionsPerChange": 1000, "totalRrdataSizePerChange": 100000,
	"networksPerManagedZone": 1000, "managedZonesPerNetwork": 10000, "nameserversPerDelegation": 8,
	"targetNameServersPerManagedZone": 50, "targetNameServersPerPolicy": 50, "peeringZonesPerTargetNetwork": 1000,
	"policies": 100, "networksPerPolicy": 1000, "responsePolicies": 100, "networksPerResponsePolicy": 1000,
	"responsePolicyRulesPerResponsePolicy": 10000, "itemsPerRoutingPolicy": 100,
	"dnsKeysPerManagedZone": 2, "labelSets": 1000,
}

func limit(field string, count int) error {
	if count <= quotas[field] {
		return nil
	}
	return &apiError{http.StatusRequestEntityTooLarge, "quotaExceeded",
		fmt.Sprintf("Quota exceeded for '%s'. Limit: %d.", field, quotas[field])}
}

func (c *call) projectResource() doc {
	quota := doc{"kind": "dns#quota"}
	for key, value := range quotas {
		quota[key] = value
	}
	var specs []doc
	for _, role := range []string{"keySigning", "zoneSigning"} {
		for _, length := range []int{1024, 2048, 4096} {
			specs = append(specs, doc{"keyType": role, "algorithm": "rsasha256", "keyLength": length})
		}
		specs = append(specs, doc{"keyType": role, "algorithm": "ecdsap256sha256", "keyLength": 256})
	}
	quota["whitelistedKeySpecs"] = specs
	return doc{"kind": "dns#project", "id": c.project, "number": gcplocal.ProjectNumber(c.project), "quota": quota}
}

func (c *call) checkCount(field, kind, parent string) error {
	var count int
	if err := c.db.QueryRow("SELECT COUNT(*) FROM docs WHERE kind = ? AND parent = ?", kind, parent).Scan(&count); err != nil {
		return err
	}
	return limit(field, count+1)
}

func checkChangeQuota(ch *Change) error {
	if err := limit("rrsetAdditionsPerChange", len(ch.Additions)); err != nil {
		return err
	}
	if err := limit("rrsetDeletionsPerChange", len(ch.Deletions)); err != nil {
		return err
	}
	size := 0
	for _, sets := range [][]RRSet{ch.Additions, ch.Deletions} {
		for _, r := range sets {
			if err := limit("resourceRecordsPerRrset", len(r.Rrdatas)); err != nil {
				return err
			}
			for _, data := range r.Rrdatas {
				size += len(data)
			}
			size += len(r.RoutingPolicy)
		}
	}
	return limit("totalRrdataSizePerChange", size)
}

func (c *call) validateZone(z doc) error {
	if err := checkZone(z); err != nil {
		return err
	}
	cfg := object(z, "privateVisibilityConfig")
	if err := limit("networksPerManagedZone", len(objects(cfg, "networks"))); err != nil {
		return err
	}
	if err := c.checkNetworks(cfg, "entity.managedZone.privateVisibilityConfig.networks"); err != nil {
		return err
	}
	if err := limit("targetNameServersPerManagedZone", len(objects(object(z, "forwardingConfig"), "targetNameServers"))); err != nil {
		return err
	}
	peer := object(object(z, "peeringConfig"), "targetNetwork")
	if peer != nil {
		if err := c.checkNetwork(peer, "entity.managedZone.peeringConfig.targetNetwork"); err != nil {
			return err
		}
	}
	return c.checkZoneAttachments(z, cfg, peer)
}

func (c *call) checkZoneAttachments(z, config, peer doc) error {
	networks := objects(config, "networks")
	labels := object(z, "labels")
	if len(networks) == 0 && peer == nil && len(labels) == 0 {
		return nil
	}
	networkCounts := make(map[string]int, len(networks))
	for _, network := range networks {
		networkCounts[networkID(str(network, "networkUrl"))] = 1
	}
	peerNetwork := networkID(str(peer, "networkUrl"))
	peerCount := 1
	labelSets := map[string]bool{}
	if len(labels) > 0 {
		labelSets[canonicalLabels(labels)] = true
	}
	for project, db := range c.s.dbs {
		zones, err := listDocs(db, "zone", "")
		if err != nil {
			return err
		}
		for _, other := range zones {
			if project == c.project && str(other, "name") == str(z, "name") {
				continue
			}
			for network := range networkCounts {
				if networkMatches(object(other, "privateVisibilityConfig"), network) {
					networkCounts[network]++
				}
			}
			if peerNetwork != "" && networkID(str(object(object(other, "peeringConfig"), "targetNetwork"), "networkUrl")) == peerNetwork {
				peerCount++
			}
			if project == c.project && len(labels) > 0 {
				if existing := object(other, "labels"); len(existing) > 0 {
					labelSets[canonicalLabels(existing)] = true
				}
			}
		}
	}
	if err := limit("labelSets", len(labelSets)); err != nil {
		return err
	}
	for _, count := range networkCounts {
		if err := limit("managedZonesPerNetwork", count); err != nil {
			return err
		}
	}
	return limit("peeringZonesPerTargetNetwork", peerCount)
}

func canonicalLabels(labels doc) string {
	raw, _ := json.Marshal(labels)
	return string(raw)
}
