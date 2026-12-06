package datastore

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

func snapshotKey(name string) string {
	p := strings.Split(name, "/")
	return dataKey(p[1], p[3])
}

// ExportSnapshot writes a Datastore-mode database snapshot to the shared
// state mount on behalf of Firestore Admin.
func (s *Service) ExportSnapshot(ctx context.Context, name, parent, export string) error {
	addr, err := s.wait(ctx)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return err
	}
	key := snapshotKey(name)
	return s.emulatorCall(addr, emulatorDataPath(key, "export"), map[string]string{
		"database": database(key), "export_directory": s.containerPath(parent), "export_name": export,
	})
}

// ImportSnapshot loads a snapshot into the specified Datastore-mode database.
func (s *Service) ImportSnapshot(ctx context.Context, name, metadata string) error {
	addr, err := s.wait(ctx)
	if err != nil {
		return err
	}
	key := snapshotKey(name)
	if err := s.emulatorCall(addr, emulatorDataPath(key, "import"), map[string]string{
		"database": database(key), "export_directory": s.containerPath(metadata),
	}); err != nil {
		return err
	}
	s.touch(key)
	return nil
}

// DeleteSnapshotDatabase clears a Datastore-mode database and its restart data.
func (s *Service) DeleteSnapshotDatabase(ctx context.Context, name string) error {
	key := snapshotKey(name)
	s.snapshotMu.Lock()
	defer s.snapshotMu.Unlock()
	if addr := s.emulatorAddr(); addr != "" {
		target := database(key)
		if strings.HasSuffix(target, "/") {
			target += "(default)"
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodDelete, "http://"+addr+"/emulator/v1/"+target+"/documents", nil)
		if err != nil {
			return err
		}
		res, err := s.client.Do(req)
		if err != nil {
			return err
		}
		res.Body.Close()
		if res.StatusCode/100 != 2 {
			return fmt.Errorf("clear Datastore database %s: %s", name, res.Status)
		}
	}
	s.mu.Lock()
	delete(s.seen, key)
	delete(s.dirty, key)
	s.mu.Unlock()
	if dir, ok := s.exportDir(key); ok {
		entries, _ := os.ReadDir(dir)
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), "export-") {
				if err := os.RemoveAll(filepath.Join(dir, entry.Name())); err != nil {
					return err
				}
			}
		}
	}
	return nil
}
