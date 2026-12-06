// Package meter defines usage measurements and the catalog IDs used by sources.
package meter

import "time"

const (
	ComputeService  = "6F81-5844-456A"
	StorageService  = "95FF-2EF5-5EA1"
	RunService      = "152E-C115-5142"
	SQLService      = "9662-B51E-5089"
	ComputeCPU      = "0000-0000-0001"
	ComputeRAM      = "0000-0000-0002"
	StorageStandard = "0000-0000-0003"
	StorageNearline = "0000-0000-0004"
	StorageColdline = "0000-0000-0005"
	StorageArchive  = "0000-0000-0006"
	RunCPU          = "0000-0000-0007"
	RunRAM          = "0000-0000-0008"
	SQLInstance     = "0000-0000-0009"
)

// Usage is a measured or injected charge. Times bound a half-open interval.
// Equal times describe a charge at a single instant.
type Usage struct {
	Project   string             `json:"project"`
	Service   string             `json:"service"`
	SKU       string             `json:"sku"`
	Amount    float64            `json:"amount"`
	Cost      float64            `json:"cost"`
	Start     time.Time          `json:"start"`
	End       time.Time          `json:"end"`
	Labels    map[string]string  `json:"labels,omitempty"`
	Credits   map[string]float64 `json:"credits,omitempty"`
	Account   string             `json:"billingAccount,omitempty"`
	Ancestors []string           `json:"-"`
}

// UsageSource measures usage for a linked project over the requested interval.
// The billing catalog supplies the unit and price for each returned SKU.
type UsageSource interface {
	BillingUsage(project string, start, end time.Time) ([]Usage, error)
}
