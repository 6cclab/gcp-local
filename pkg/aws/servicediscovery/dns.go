package servicediscovery

import "context"

// DNS is where the hosted zones and records of DNS namespaces go: Route 53.
type DNS interface {
	// CreateZone makes a hosted zone, private when vpcID is set, and returns
	// its ID.
	CreateZone(ctx context.Context, name, vpcID, vpcRegion string) (string, error)
	// DeleteZone deletes a hosted zone.
	DeleteZone(ctx context.Context, zoneID string) error
	// Change upserts and deletes record sets in a hosted zone.
	Change(ctx context.Context, zoneID string, upsert, remove []Record) error
}

// Record is a Route 53 record set that Cloud Map keeps for an instance.
type Record struct {
	Name     string
	Type     string
	TTL      int64
	SetID    string
	Weighted bool // a weighted record set; otherwise multivalue answer
	Values   []string
}
