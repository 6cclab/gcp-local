package containers

import (
	"context"
	"crypto/rand"
	"errors"
	"slices"
	"strings"
	"time"
)

var errPending = errors.New("pending request timed out")
var errStartupPending = errors.New("the request was aborted while waiting for an instance to start")

func (p *Pool) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

func (p *Pool) after(d time.Duration) <-chan time.Time {
	if p.After != nil {
		return p.After(d)
	}
	return time.After(d)
}

// admission returns an available instance index, or whether to start one.
func admission(instances []*instance, concurrency, limit int) (int, bool) {
	for i, inst := range instances {
		if inst.addr != "" && (concurrency <= 0 || inst.busy < concurrency) {
			return i, false
		}
	}
	return -1, len(instances) < max(1, limit)
}

func (g *group) notify() {
	close(g.changed)
	g.changed = make(chan struct{})
}

func (p *Pool) acquire(ctx context.Context, key string, r Request, warm bool) (*instance, error) {
	var deadline <-chan time.Time
	var waiting *group
	for {
		p.mu.Lock()
		if p.groups == nil {
			p.groups = make(map[string]*group)
		}
		g := p.groups[key]
		if waiting != nil && waiting != g {
			p.mu.Unlock()
			return nil, errPending
		}
		if g == nil || g.version != r.Version {
			if g != nil {
				for _, previous := range p.detach(key, g) {
					if previous.stop != nil {
						go previous.stop(context.Background())
					}
				}
			}
			g = &group{version: r.Version, changed: make(chan struct{}), min: r.MinInstances}
			p.groups[key] = g
		}
		index, start := admission(g.instances, r.Concurrency, r.MaxInstances)
		if warm {
			if len(g.instances) >= r.MinInstances {
				changed := g.changed
				starting := slices.ContainsFunc(g.instances, func(inst *instance) bool { return inst.addr == "" })
				p.mu.Unlock()
				if !starting {
					return nil, nil
				}
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-changed:
					waiting = g
					continue
				}
			}
			index, start = -1, true
		}
		if index >= 0 {
			inst := g.instances[index]
			inst.busy++
			p.mu.Unlock()
			return inst, nil
		}
		if start {
			inst := &instance{busy: 1}
			g.instances = append(g.instances, inst)
			p.mu.Unlock()
			return p.start(ctx, key, g, inst, r)
		}
		waiting = g
		changed := g.changed
		if deadline == nil {
			delay := 10 * time.Second
			if g.starts > 0 {
				delay = max(delay, g.startup/time.Duration(g.starts)*7/2)
			}
			deadline = p.after(delay)
		}
		p.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-deadline:
			p.mu.Lock()
			starting := false
			for _, inst := range g.instances {
				if inst.addr == "" {
					starting = true
					break
				}
			}
			p.mu.Unlock()
			if starting {
				return nil, errStartupPending
			}
			return nil, errPending
		case <-changed:
		}
	}
}

func (p *Pool) start(ctx context.Context, key string, g *group, inst *instance, r Request) (*instance, error) {
	started := p.now()
	ctx, cancel := context.WithTimeout(ctx, max(p.coldStart(), r.StartupTimeout))
	defer cancel()
	start := r.Start
	if start == nil {
		start = func(ctx context.Context) (string, func(context.Context), error) {
			c, err := r.Container(ctx)
			if err != nil {
				return "", nil, err
			}
			c.Name += "-" + rand.Text()
			addr, err := p.Runtime.Start(ctx, c)
			return addr, func(ctx context.Context) { p.Runtime.Stop(ctx, c.Name) }, err
		}
	}
	addr, stop, err := start(ctx)
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.groups[key] != g && err == nil {
		err = errors.New("instance was removed during startup")
	}
	if err != nil || addr == "" {
		removeInstance(g, inst)
		if stop != nil {
			go stop(context.Background())
		}
		if err == nil {
			err = errors.New("instance has no ingress address")
		}
	} else {
		inst.addr, inst.stop = addr, stop
		g.starts++
		g.startup += p.now().Sub(started)
	}
	g.notify()
	return inst, err
}

func removeInstance(g *group, inst *instance) {
	for i, candidate := range g.instances {
		if candidate == inst {
			g.instances = append(g.instances[:i], g.instances[i+1:]...)
			return
		}
	}
}

func (p *Pool) release(key string, inst *instance) {
	p.mu.Lock()
	defer p.mu.Unlock()
	inst.busy--
	inst.idleSince = p.now()
	if g := p.groups[key]; g != nil {
		g.notify()
	}
}

// Warm starts the configured minimum number of instances.
func (p *Pool) Warm(ctx context.Context, key string, r Request) error {
	for {
		inst, err := p.acquire(ctx, key, r, true)
		if inst == nil || err != nil {
			return err
		}
		p.release(key, inst)
	}
}

// Sweep stops excess instances after 15 minutes without requests.
func (p *Pool) Sweep(ctx context.Context) {
	var stops []func(context.Context)
	p.mu.Lock()
	now := p.now()
	for _, g := range p.groups {
		for _, inst := range append([]*instance(nil), g.instances...) {
			if len(g.instances) > g.min && inst.busy == 0 && now.Sub(inst.idleSince) >= 15*time.Minute {
				removeInstance(g, inst)
				stops = append(stops, inst.stop)
				g.notify()
			}
		}
	}
	p.mu.Unlock()
	for _, stop := range stops {
		if stop != nil {
			stop(ctx)
		}
	}
}

// detach removes a group while holding mu.
func (p *Pool) detach(key string, g *group) []*instance {
	delete(p.groups, key)
	g.notify()
	return g.instances
}

// Stop removes a service or revision group.
func (p *Pool) Stop(ctx context.Context, key string) { p.stopMatching(ctx, key, false) }

// StopPrefix removes every revision under a service.
func (p *Pool) StopPrefix(ctx context.Context, prefix string) { p.stopMatching(ctx, prefix, true) }

func (p *Pool) stopMatching(ctx context.Context, key string, prefix bool) {
	var stops []func(context.Context)
	p.mu.Lock()
	for name, g := range p.groups {
		if name == key || prefix && strings.HasPrefix(name, key) {
			for _, inst := range p.detach(name, g) {
				if inst.stop != nil {
					stops = append(stops, inst.stop)
				}
			}
		}
	}
	p.mu.Unlock()
	for _, stop := range stops {
		stop(ctx)
	}
}

// Running reports whether a key or one of its revisions has a ready instance.
func (p *Pool) Running(key string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for name, g := range p.groups {
		if name == key || strings.HasPrefix(name, key+"/revisions/") {
			for _, inst := range g.instances {
				if inst.addr != "" {
					return true
				}
			}
		}
	}
	return false
}

// Restart replaces the instance at addr if it still belongs to key.
func (p *Pool) Restart(ctx context.Context, key, addr string, r Request) {
	p.mu.Lock()
	g := p.groups[key]
	if g == nil {
		p.mu.Unlock()
		return
	}
	for i, old := range g.instances {
		if old.addr != addr {
			continue
		}
		inst := &instance{busy: 1}
		g.instances[i] = inst
		p.mu.Unlock()
		if old.stop != nil {
			old.stop(ctx)
		}
		if _, err := p.start(ctx, key, g, inst, r); err == nil {
			p.release(key, inst)
		}
		return
	}
	p.mu.Unlock()
}

// SetMinimum updates how many instances remain warm when idle.
func (p *Pool) SetMinimum(key string, count int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if g := p.groups[key]; g != nil {
		g.min = count
	}
}
