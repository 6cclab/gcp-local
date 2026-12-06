package apigateway

import (
	"sync"
	"time"
)

// bucket is a token bucket: it holds up to burst tokens and gains rate
// tokens a second. A request takes one.
type bucket struct {
	tokens float64
	last   time.Time
	filled bool
}

// allow takes a token at now, if the bucket has one. A rate or burst of zero
// or less is no limit.
func (b *bucket) allow(now time.Time, rate float64, burst int) bool {
	if rate <= 0 && burst <= 0 {
		return true
	}
	capacity := float64(burst)
	if capacity < 1 {
		capacity = max(rate, 1)
	}
	if !b.filled {
		b.tokens, b.last, b.filled = capacity, now, true
	}
	if elapsed := now.Sub(b.last).Seconds(); elapsed > 0 {
		b.tokens = min(capacity, b.tokens+elapsed*rate)
		b.last = now
	}
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// quotaCounter counts requests in a usage plan's quota period.
type quotaCounter struct {
	window  time.Time
	used    int64
	started bool
}

// quotaWindow is the start of the period (DAY, WEEK or MONTH) that holds now,
// in UTC. A week starts on Monday.
func quotaWindow(now time.Time, period string) time.Time {
	now = now.UTC()
	day := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	switch period {
	case "WEEK":
		return day.AddDate(0, 0, -((int(day.Weekday()) + 6) % 7))
	case "MONTH":
		return time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	}
	return day
}

// take counts one request at now, unless the period's limit is used up. The
// offset is the number of requests already taken off the limit in the first
// period. A limit of zero or less is no quota.
func (q *quotaCounter) take(now time.Time, period string, limit, offset int64) bool {
	if limit <= 0 {
		return true
	}
	window := quotaWindow(now, period)
	if !q.started {
		q.started, q.window, q.used = true, window, offset
	} else if window.After(q.window) {
		q.window, q.used = window, 0
	}
	if q.used >= limit {
		return false
	}
	q.used++
	return true
}

// restore starts the counter in the period that holds now with used requests
// already counted: the count a restart read back from the database.
func (q *quotaCounter) restore(now time.Time, period string, used int64) {
	q.started, q.window, q.used = true, quotaWindow(now, period), used
}

// usageTracker holds the throttle buckets and quota counters of usage plans.
type usageTracker struct {
	mu      sync.Mutex
	buckets map[string]*bucket
	quotas  map[string]*quotaCounter
}

func newUsageTracker() *usageTracker {
	return &usageTracker{buckets: map[string]*bucket{}, quotas: map[string]*quotaCounter{}}
}

type usageVerdict int

const (
	usageOK usageVerdict = iota
	usageThrottled
	usageOverQuota
)

// admit counts a request by key under plan: first the throttle, then the
// quota, so a throttled request doesn't use quota.
func (u *usageTracker) admit(now time.Time, planID, key string, throttle, quota doc) usageVerdict {
	return u.admitSeeded(now, planID, key, throttle, quota, nil)
}

// admitSeeded is admit for a quota counter that may need to start from
// counts kept elsewhere: seed gives the requests already counted in the
// period that starts at window.
func (u *usageTracker) admitSeeded(now time.Time, planID, key string, throttle, quota doc, seed func(window time.Time) int64) usageVerdict {
	u.mu.Lock()
	defer u.mu.Unlock()
	if throttle != nil {
		id := planID + "/" + key
		b := u.buckets[id]
		if b == nil {
			b = &bucket{}
			u.buckets[id] = b
		}
		if !b.allow(now, num(throttle, "rateLimit"), int(num(throttle, "burstLimit"))) {
			return usageThrottled
		}
	}
	if quota != nil {
		id := planID + "/" + key
		q := u.quotas[id]
		if q == nil {
			q = &quotaCounter{}
			if seed != nil && int64(num(quota, "limit")) > 0 {
				q.restore(now, str(quota, "period"), seed(quotaWindow(now, str(quota, "period"))))
			}
			u.quotas[id] = q
		}
		if !q.take(now, str(quota, "period"), int64(num(quota, "limit")), int64(num(quota, "offset"))) {
			return usageOverQuota
		}
	}
	return usageOK
}

// forget drops what is tracked for a usage plan.
func (u *usageTracker) forget(planID string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	for k := range u.buckets {
		if len(k) > len(planID) && k[:len(planID)+1] == planID+"/" {
			delete(u.buckets, k)
		}
	}
	for k := range u.quotas {
		if len(k) > len(planID) && k[:len(planID)+1] == planID+"/" {
			delete(u.quotas, k)
		}
	}
}
