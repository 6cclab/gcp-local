package ssm

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/ec2"
)

const inventory = "inventory"

type inventoryRecord struct {
	ID    string
	Items map[string]InventoryItem
}

func (s *Service) registerInventory() {
	registerSSM(s, "PutInventory", serial(s, s.putInventory))
	registerSSM(s, "GetInventory", s.getInventory)
	registerSSM(s, "ListInventoryEntries", s.listInventoryEntries)
}

func (s *Service) putInventory(ctx context.Context, in *PutInventoryInput) (*PutInventoryOutput, error) {
	if in.InstanceId == "" || len(in.Items) == 0 {
		return nil, invalid("InstanceId and Items are required.")
	}
	r, err := readResource[inventoryRecord](s, ctx, inventory, in.InstanceId)
	if missing(err) {
		r = inventoryRecord{ID: in.InstanceId, Items: map[string]InventoryItem{}}
	} else if err != nil {
		return nil, err
	}
	for _, item := range in.Items {
		if item.TypeName == "" || item.SchemaVersion == "" {
			return nil, ssmerr("InvalidItemContent", "TypeName and SchemaVersion are required.")
		}
		capture, err := time.Parse(time.RFC3339, item.CaptureTime)
		if err != nil {
			return nil, ssmerr("InvalidItemContent", "CaptureTime must be an ISO 8601 timestamp.")
		}
		if previous, err := time.Parse(time.RFC3339, r.Items[item.TypeName].CaptureTime); err == nil && capture.Before(previous) {
			return nil, ssmerr("InvalidInventoryItemContext", "CaptureTime is older than the last inventory item.")
		}
		r.Items[item.TypeName] = item
	}
	return &PutInventoryOutput{Message: "Inventory upload successful."}, s.save(ctx, inventory, in.InstanceId, r)
}

func (s *Service) collectInventory(ctx context.Context, g ec2.ManagedGuest) error {
	osRelease, err := s.ec2.ExecManaged(ctx, g, "cat", "/etc/os-release")
	if err != nil {
		return fmt.Errorf("read instance OS information: %w", err)
	}
	osInfo := map[string]string{}
	for line := range strings.SplitSeq(string(osRelease), "\n") {
		key, value, ok := strings.Cut(line, "=")
		if ok {
			osInfo[key] = strings.Trim(value, `"'`)
		}
	}
	pkgScript := `if command -v dpkg-query >/dev/null; then dpkg-query -W -f='${Package}\t${Version}\t${Architecture}\n'; elif command -v rpm >/dev/null; then rpm -qa --queryformat '%{NAME}\t%{VERSION}-%{RELEASE}\t%{ARCH}\n'; fi`
	packages, err := s.ec2.ExecManaged(ctx, g, "/bin/sh", "-c", pkgScript)
	if err != nil {
		return fmt.Errorf("read instance packages: %w", err)
	}
	var apps []map[string]string
	for line := range strings.SplitSeq(string(packages), "\n") {
		f := strings.Split(line, "\t")
		if len(f) == 3 {
			apps = append(apps, map[string]string{"Name": f[0], "Version": f[1], "Architecture": f[2]})
		}
	}
	name, version := platform(g)
	if osInfo["NAME"] != "" {
		name = osInfo["NAME"]
	}
	if osInfo["VERSION_ID"] != "" {
		version = osInfo["VERSION_ID"]
	}
	now := s.now().UTC().Format(time.RFC3339Nano)
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err = s.putInventory(ctx, &PutInventoryInput{InstanceId: g.ID, Items: []InventoryItem{
		{TypeName: "AWS:InstanceInformation", SchemaVersion: "1.0", CaptureTime: now, Content: []map[string]string{
			{"InstanceId": g.ID, "PlatformType": "Linux", "PlatformName": name, "PlatformVersion": version, "IpAddress": g.IP, "InstanceStatus": "Active"},
		}},
		{TypeName: "AWS:Application", SchemaVersion: "1.1", CaptureTime: now, Content: apps},
	}})
	return err
}

func matchInventory(value string, filter InventoryFilter) bool {
	switch filter.Type {
	case "", "Equal":
		return slices.Contains(filter.Values, value)
	case "NotEqual":
		return !slices.Contains(filter.Values, value)
	case "BeginWith":
		return slices.ContainsFunc(filter.Values, func(v string) bool { return strings.HasPrefix(value, v) })
	case "LessThan":
		return slices.ContainsFunc(filter.Values, func(v string) bool { return value < v })
	case "GreaterThan":
		return slices.ContainsFunc(filter.Values, func(v string) bool { return value > v })
	case "Exists":
		return value != ""
	}
	return false
}

func (s *Service) getInventory(ctx context.Context, in *GetInventoryInput) (*GetInventoryOutput, error) {
	records, err := listResources[inventoryRecord](s, ctx, inventory)
	if err != nil {
		return nil, err
	}
	var result []InventoryResultEntity
	for _, r := range records {
		if slices.ContainsFunc(in.Filters, func(f InventoryFilter) bool {
			kind, key, ok := strings.Cut(f.Key, ".")
			if !ok && f.Key == "InstanceId" {
				return !matchInventory(r.ID, f)
			}
			return !slices.ContainsFunc(r.Items[kind].Content, func(entry map[string]string) bool { return matchInventory(entry[key], f) })
		}) {
			continue
		}
		entity := InventoryResultEntity{Id: r.ID, Data: map[string]*InventoryResultItem{}}
		for kind, item := range r.Items {
			if len(in.ResultAttributes) > 0 && !slices.ContainsFunc(in.ResultAttributes, func(a ResultAttribute) bool { return a.TypeName == kind }) {
				continue
			}
			entity.Data[kind] = &InventoryResultItem{TypeName: kind, SchemaVersion: item.SchemaVersion, CaptureTime: item.CaptureTime, ContentHash: item.ContentHash, Content: item.Content}
		}
		result = append(result, entity)
	}
	items, next, err := page(result, in.MaxResults, in.NextToken)
	return &GetInventoryOutput{Entities: items, NextToken: next}, err
}

func (s *Service) listInventoryEntries(ctx context.Context, in *ListInventoryEntriesInput) (*ListInventoryEntriesOutput, error) {
	r, err := readResource[inventoryRecord](s, ctx, inventory, in.InstanceId)
	if err != nil && !missing(err) {
		return nil, err
	}
	item := r.Items[in.TypeName]
	entries := slices.DeleteFunc(item.Content, func(entry map[string]string) bool {
		return slices.ContainsFunc(in.Filters, func(f InventoryFilter) bool {
			return !matchInventory(entry[strings.TrimPrefix(f.Key, in.TypeName+".")], f)
		})
	})
	entries, next, err := page(entries, in.MaxResults, in.NextToken)
	return &ListInventoryEntriesOutput{InstanceId: in.InstanceId, TypeName: in.TypeName, Entries: entries, NextToken: next, SchemaVersion: item.SchemaVersion, CaptureTime: item.CaptureTime}, err
}

func sortedKeys[V any](m map[string]V) []string { return slices.Sorted(maps.Keys(m)) }
