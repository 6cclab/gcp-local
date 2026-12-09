package run

import (
	"time"

	"cloud.google.com/go/run/apiv2/runpb"
	"google.golang.org/protobuf/encoding/protojson"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/6cclab/stackyard/pkg/gcp/billing/meter"
)

func (s *Service) BillingUsage(project string, start, end time.Time) ([]meter.Usage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db := s.dbs[project]
	if db == nil {
		return nil, nil
	}
	rows, err := db.Query(`SELECT name, spec FROM run_revisions ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var usage []meter.Usage
	for rows.Next() {
		var name, raw string
		if err := rows.Scan(&name, &raw); err != nil {
			return nil, err
		}
		active, idle := s.pool.Count(name)
		if active+idle == 0 {
			continue
		}
		rev := new(runpb.Revision)
		if err := protojson.Unmarshal([]byte(raw), rev); err != nil {
			return nil, err
		}
		began := start
		if created := rev.GetCreateTime().AsTime(); created.After(began) {
			began = created
		}
		seconds := end.Sub(began).Seconds() * float64(active+idle)
		for _, c := range rev.GetContainers() {
			limits := c.GetResources().GetLimits()
			cpu := runLimit(limits["cpu"], 1)
			memory := runLimit(limits["memory"], 512*1024*1024) / (1 << 30)
			usage = append(usage,
				meter.Usage{Service: meter.RunService, SKU: meter.RunCPU, Amount: seconds * cpu, Start: began, End: end, Labels: rev.GetLabels()},
				meter.Usage{Service: meter.RunService, SKU: meter.RunRAM, Amount: seconds * memory, Start: began, End: end, Labels: rev.GetLabels()},
			)
		}
	}
	return usage, rows.Err()
}

func runLimit(value string, fallback float64) float64 {
	if q, err := resource.ParseQuantity(value); err == nil {
		return q.AsApproximateFloat64()
	}
	return fallback
}
