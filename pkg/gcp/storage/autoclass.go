package storage

import (
	"database/sql"
	"encoding/json"
	"time"
)

const autoclassAccess = "_autoclassAccess"

type autoclassConfig struct {
	Enabled         bool      `json:"enabled"`
	Terminal        string    `json:"terminalStorageClass,omitempty"`
	ToggleTime      time.Time `json:"toggleTime"`
	TerminalUpdated time.Time `json:"terminalStorageClassUpdateTime"`
}

func autoclassOf(extra map[string]json.RawMessage) autoclassConfig {
	var config autoclassConfig
	json.Unmarshal(extra["autoclass"], &config)
	return config
}

func normalizeAutoclass(old, fields map[string]json.RawMessage, now time.Time) error {
	if fields["autoclass"] == nil {
		return nil
	}
	var config autoclassConfig
	if err := json.Unmarshal(fields["autoclass"], &config); err != nil {
		return badRequest("invalid", "Invalid Autoclass configuration.")
	}
	previous := autoclassOf(old)
	if config.Terminal == "" {
		config.Terminal = firstNonEmpty(previous.Terminal, "NEARLINE")
	}
	if config.Terminal != "NEARLINE" && config.Terminal != "ARCHIVE" {
		return badRequest("invalid", "Autoclass terminalStorageClass must be NEARLINE or ARCHIVE.")
	}
	config.TerminalUpdated = previous.TerminalUpdated
	if config.Terminal != previous.Terminal || config.TerminalUpdated.IsZero() {
		config.TerminalUpdated = now.UTC()
	}
	config.ToggleTime = previous.ToggleTime
	if config.Enabled != previous.Enabled || config.ToggleTime.IsZero() {
		config.ToggleTime = now.UTC()
	}
	fields["autoclass"] = mustJSON(config)
	return nil
}

func autoclassTransition(last, now time.Time, terminal string) (string, time.Time) {
	const day = 24 * time.Hour
	idle := now.Sub(last)
	switch {
	case terminal == "ARCHIVE" && idle >= 365*day:
		return "ARCHIVE", last.Add(365 * day)
	case terminal == "ARCHIVE" && idle >= 90*day:
		return "COLDLINE", last.Add(90 * day)
	case idle >= 30*day:
		return "NEARLINE", last.Add(30 * day)
	default:
		return "STANDARD", last
	}
}

func (c autoclassConfig) apply(o *objectRecord, now time.Time) {
	if !c.Enabled {
		return
	}
	last := o.Created
	var accessed time.Time
	json.Unmarshal(o.Extra[autoclassAccess], &accessed)
	if accessed.After(last) {
		last = accessed
	}
	if c.ToggleTime.After(last) {
		last = c.ToggleTime
	}
	if o.SoftDeleted != nil {
		now = *o.SoftDeleted
	}
	class, changed := autoclassTransition(last, now, c.Terminal)
	if class == "STANDARD" && !accessed.IsZero() && !accessed.Before(c.ToggleTime) {
		var previous time.Time
		json.Unmarshal(o.Extra["timeStorageClassUpdated"], &previous)
		if !previous.IsZero() {
			changed = previous
		}
	}
	o.Extra = mergeExtra(o.Extra, map[string]json.RawMessage{
		"storageClass": mustJSON(class), "timeStorageClassUpdated": mustJSON(changed.UTC()),
	})
}

func (s *Service) recordAccess(db *sql.DB, o *objectRecord) error {
	rules, err := s.rulesLocked(db, o.Bucket)
	if err != nil || !rules.Autoclass.Enabled {
		return err
	}
	now := s.now().UTC()
	var class string
	json.Unmarshal(o.Extra["storageClass"], &class)
	if class != "STANDARD" {
		o.Extra["timeStorageClassUpdated"] = mustJSON(now)
	}
	o.Extra[autoclassAccess] = mustJSON(now)
	o.Extra["storageClass"] = mustJSON("STANDARD")
	_, err = db.Exec(`UPDATE objects SET extra=? WHERE bucket=? AND name=? AND generation=?`,
		string(mustJSON(o.Extra)), o.Bucket, o.Name, o.Generation)
	return err
}
