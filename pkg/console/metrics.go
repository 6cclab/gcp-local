package console

import (
	"context"
	"io/fs"
	"path/filepath"
	"sync"
	"time"

	"github.com/6cclab/stackyard/pkg/containers"
)

// SampleEvery is how often gcp-local samples its containers and state.
const SampleEvery = 15 * time.Second

// maxSamples keeps a day of samples.
const maxSamples = int(24 * time.Hour / SampleEvery)

// Sample is one reading of what gcp-local is using.
type Sample struct {
	At         time.Time `json:"at"`
	Containers int       `json:"containers"`
	MemoryMB   float64   `json:"memoryMB"`
	StateBytes int64     `json:"stateBytes"`
}

// MetricsReport is what the overview's cards show: the samples since start
// (or the last day), the containers at the latest one, and why Docker
// couldn't be read, if it couldn't.
type MetricsReport struct {
	Samples     []Sample          `json:"samples"`
	Containers  []containers.Stat `json:"containers"`
	DockerError string            `json:"dockerError,omitempty"`
}

// Metrics samples the containers gcp-local started and the size of its
// state directory.
type Metrics struct {
	stateDir string
	stats    func(context.Context) ([]containers.Stat, error)
	now      func() time.Time

	mu     sync.Mutex
	report MetricsReport
}

// NewMetrics returns a sampler for a state directory; stats lists the
// containers gcp-local started.
func NewMetrics(stateDir string, stats func(context.Context) ([]containers.Stat, error), now func() time.Time) *Metrics {
	return &Metrics{stateDir: stateDir, stats: stats, now: now}
}

// Run samples now and on every tick until ctx ends.
func (m *Metrics) Run(ctx context.Context, tick <-chan time.Time) {
	m.Sample(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick:
			m.Sample(ctx)
		}
	}
}

// Sample takes one reading.
func (m *Metrics) Sample(ctx context.Context) {
	s := Sample{At: m.now(), StateBytes: dirSize(m.stateDir)}
	stats, err := m.stats(ctx)
	for _, st := range stats {
		s.Containers++
		s.MemoryMB += st.MemoryMB
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.report.Samples = append(m.report.Samples, s)
	if len(m.report.Samples) > maxSamples {
		m.report.Samples = m.report.Samples[len(m.report.Samples)-maxSamples:]
	}
	m.report.Containers, m.report.DockerError = stats, ""
	if err != nil {
		m.report.DockerError = err.Error()
	}
}

// Report is a copy of the readings so far.
func (m *Metrics) Report() MetricsReport {
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.report
	r.Samples = append([]Sample{}, r.Samples...)
	r.Containers = append([]containers.Stat{}, r.Containers...)
	return r
}

// dirSize adds up the sizes of the files under dir.
func dirSize(dir string) int64 {
	var total int64
	filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if info, err := d.Info(); err == nil {
				total += info.Size()
			}
		}
		return nil
	})
	return total
}
