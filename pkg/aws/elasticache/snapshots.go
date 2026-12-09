package elasticache

import (
	"context"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

func dumpName(shard int) string { return fmt.Sprintf("%04d.rdb", shard+1) }

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	out, err := os.CreateTemp(filepath.Dir(dst), ".rdb-")
	if err != nil {
		return err
	}
	defer os.Remove(out.Name())
	_, err = io.Copy(out, in)
	closeErr := out.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(out.Name(), dst)
}

func (s *Service) createSnapshot(sc scope, action string, in fields) (fields, error) {
	id := strings.ToLower(in.str("SnapshotName"))
	if action == "CopySnapshot" {
		id = strings.ToLower(in.str("TargetSnapshotName"))
	}
	r, err := s.create(sc, "snapshot", id, in)
	if err != nil {
		return nil, err
	}
	if action == "CopySnapshot" {
		source, err := sc.require("snapshot", strings.ToLower(in.str("SourceSnapshotName")))
		if err != nil {
			return nil, err
		}
		if source.Status != "available" {
			return nil, invalidState(source)
		}
		r.Spec = maps.Clone(source.Spec)
		r.Spec["CopySource"] = source.ID
		s.schedule(r, "copying", "snapshot")
	} else {
		source, err := snapshotSource(sc, r)
		if err != nil {
			return nil, err
		}
		if source.Status != "available" {
			return nil, invalidState(source)
		}
		if source.Spec.str("Engine") == "memcached" {
			return nil, protocol.Errorf(http.StatusBadRequest, "SnapshotFeatureNotSupportedFault", "Snapshots are not supported for Memcached clusters.")
		}
		for _, name := range []string{"Engine", "EngineVersion", "CacheNodeType", "CacheParameterGroupName", "CacheSubnetGroupName", "NumCacheNodes", "NumNodeGroups", "Port", "PreferredAvailabilityZone", "PreferredMaintenanceWindow", "SnapshotRetentionLimit", "SnapshotWindow", "AutoMinorVersionUpgrade"} {
			if value, ok := source.Spec[name]; ok {
				r.Spec[name] = value
			}
		}
		r.Spec["CacheClusterCreateTime"] = protocol.At(source.Created)
		r.Spec["SnapshotSource"] = "manual"
		s.schedule(r, "creating", "snapshot")
		source.Status = "snapshotting"
		source.Spec["PendingSnapshot"] = r.ID
		if err := sc.save(source); err != nil {
			return nil, err
		}
		if err := sc.save(r); err != nil {
			s.releaseSnapshotSource(sc, r)
			return nil, err
		}
		return s.wrapped(sc, r, in), nil
	}
	if err := sc.save(r); err != nil {
		return nil, err
	}
	return s.wrapped(sc, r, in), nil
}

func snapshotSource(sc scope, r *resource) (*resource, error) {
	group, cluster := r.Spec.str("ReplicationGroupId"), r.Spec.str("CacheClusterId")
	if group != "" && cluster == "" {
		return sc.require("replicationgroup", group)
	}
	if cluster != "" && group == "" {
		return sc.require("cluster", cluster)
	}
	return nil, invalid("Specify either CacheClusterId or ReplicationGroupId.")
}

func (s *Service) releaseSnapshotSource(sc scope, r *resource) error {
	source, err := snapshotSource(sc, r)
	if err != nil {
		return err
	}
	if source.Spec.str("PendingSnapshot") != r.ID {
		return nil
	}
	delete(source.Spec, "PendingSnapshot")
	if source.Status == "snapshotting" {
		source.Status = "available"
	}
	return sc.save(source)
}

func (s *Service) takeSnapshot(ctx context.Context, sc scope, r *resource) error {
	target := s.path(sc, r)
	if name := r.Spec.str("CopySource"); name != "" {
		path := s.path(sc, &resource{Kind: "snapshot", ID: name})
		entries, err := os.ReadDir(path)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if strings.HasSuffix(entry.Name(), ".rdb") {
				if err := copyFile(filepath.Join(path, entry.Name()), filepath.Join(target, entry.Name())); err != nil {
					return err
				}
			}
		}
		return nil
	}
	source, err := snapshotSource(sc, r)
	if err != nil {
		return err
	}
	var metadata []fields
	for _, n := range source.Nodes {
		if !n.Primary {
			continue
		}
		if _, err := s.command(ctx, n, source.password(), "SAVE"); err != nil {
			return err
		}
		if err := copyFile(filepath.Join(s.dataDir(sc, source, n), "dump.rdb"), filepath.Join(target, dumpName(n.Shard))); err != nil {
			return err
		}
		metadata = append(metadata, fields{"CacheNodeId": n.ID, "NodeGroupId": fmt.Sprintf("%04d", n.Shard+1), "SnapshotCreateTime": protocol.At(r.Created)})
	}
	r.Spec["NodeSnapshots"] = metadata
	return nil
}
