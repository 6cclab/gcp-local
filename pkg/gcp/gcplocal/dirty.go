package gcplocal

import (
	"sync"
	"time"
)

// Dirty tracks what was written and isn't saved yet, so a service can save
// it a few seconds after the first write instead of after every one. Time
// comes from Now, so a test moves it by hand.
type Dirty struct {
	// Delay is how long after its first unsaved write something is saved.
	Delay time.Duration
	// Now is the clock; nil means time.Now.
	Now func() time.Time

	mu    sync.Mutex
	since map[string]time.Time
}

func (d *Dirty) now() time.Time {
	if d.Now != nil {
		return d.Now()
	}
	return time.Now()
}

// Mark records a write to key. A key already waiting keeps its first time,
// so steady writes can't hold the save back: it comes Delay after the first.
func (d *Dirty) Mark(key string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.since == nil {
		d.since = map[string]time.Time{}
	}
	if _, ok := d.since[key]; !ok {
		d.since[key] = d.now()
	}
}

// Take removes and returns the keys to save: those waiting for Delay or
// longer, or all of them when all is set (when stopping).
func (d *Dirty) Take(all bool) []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	now := d.now()
	var keys []string
	for k, t := range d.since {
		if all || now.Sub(t) >= d.Delay {
			keys = append(keys, k)
			delete(d.since, k)
		}
	}
	return keys
}

// Pending reports whether anything waits to be saved.
func (d *Dirty) Pending() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.since) > 0
}
