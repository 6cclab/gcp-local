package storage

import (
	"encoding/json"
	"time"

	"github.com/6cclab/stackyard/pkg/gcp/billing/meter"
)

var storageSKUs = map[string]string{
	"STANDARD": meter.StorageStandard, "REGIONAL": meter.StorageStandard,
	"MULTI_REGIONAL": meter.StorageStandard, "DURABLE_REDUCED_AVAILABILITY": meter.StorageStandard,
	"NEARLINE": meter.StorageNearline, "COLDLINE": meter.StorageColdline, "ARCHIVE": meter.StorageArchive,
}

func (s *Service) BillingUsage(project string, start, end time.Time) ([]meter.Usage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	rows, err := db.Query(`SELECT COALESCE(json_extract(o.extra, '$.storageClass'), b.storage_class),
		b.labels, MAX(o.created_at, ?), SUM(o.size)
		FROM objects o JOIN buckets b ON b.name = o.bucket
		WHERE (o.hard_delete_at IS NULL OR o.hard_delete_at > ?)
		AND (b.hard_delete_at IS NULL OR b.hard_delete_at > ?)
		GROUP BY 1, 2, 3 ORDER BY 1, 2, 3`, start.UnixMicro(), end.UnixMicro(), end.UnixMicro())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var usage []meter.Usage
	for rows.Next() {
		var class, raw string
		var created int64
		var size float64
		if err := rows.Scan(&class, &raw, &created, &size); err != nil {
			return nil, err
		}
		var labels map[string]string
		if err := json.Unmarshal([]byte(raw), &labels); err != nil {
			return nil, err
		}
		began := time.UnixMicro(created)
		if began.Before(start) {
			began = start
		}
		months := end.Sub(began).Hours() / 730
		if sku := storageSKUs[class]; sku != "" && months > 0 {
			usage = append(usage, meter.Usage{Service: meter.StorageService, SKU: sku, Amount: size / (1 << 30) * months, Start: began, End: end, Labels: labels})
		}
	}
	return usage, rows.Err()
}
