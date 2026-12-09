package apigateway

import (
	"fmt"
	"sort"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

// A usage plan's counters are kept in the service's database, one row per
// plan, key and day, so GetUsage and the quota survive a restart. Throttle
// buckets are not kept: they refill in seconds.

func init() { ops["GetUsage"] = getUsage }

const dayFormat = "2006-01-02"

// addUsage counts one request against a plan's key on a day.
func (st store) addUsage(planID, keyID string, now time.Time) error {
	day := now.UTC().Format(dayFormat)
	id := keyID + "|" + day
	res, err := st.db.Exec(`UPDATE apigw SET data=json_set(data, '$.used', json_extract(data, '$.used') + 1)
		WHERE region=? AND kind='usage' AND owner=? AND id=?`, st.region, planID, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		return nil
	}
	return st.put("usage", planID, id, doc{"keyId": keyID, "day": day, "used": float64(1)})
}

// usageByDay is the requests counted for a plan's key, by day (YYYY-MM-DD).
func (st store) usageByDay(planID, keyID string) (map[string]int64, error) {
	rows, err := st.list("usage", planID)
	if err != nil {
		return nil, err
	}
	out := map[string]int64{}
	for _, row := range rows {
		if str(row, "keyId") == keyID {
			out[str(row, "day")] += int64(num(row, "used"))
		}
	}
	return out, nil
}

// quotaUsed is what a quota counter starts a period with after a restart: the
// requests counted since the period began, plus the plan's offset when the
// key had no usage before that period.
func (st store) quotaUsed(planID, keyID string, window time.Time, offset int64) int64 {
	byDay, err := st.usageByDay(planID, keyID)
	if err != nil {
		return offset
	}
	start := window.Format(dayFormat)
	var used int64
	earlier := false
	for day, n := range byDay {
		if day >= start {
			used += n
		} else if n > 0 {
			earlier = true
		}
	}
	if !earlier {
		used += offset
	}
	return used
}

// usageReport is GetUsage's items for one key: [used, remaining] for each day
// from start to end. remaining is what is left of the quota period's limit
// at the end of that day, and 0 when the plan has no quota.
func usageReport(byDay map[string]int64, quota doc, start, end time.Time) []any {
	limit := int64(num(quota, "limit"))
	var out []any
	for d := start; !d.After(end); d = d.AddDate(0, 0, 1) {
		var remaining int64
		if limit > 0 {
			var used int64
			for w := quotaWindow(d, str(quota, "period")); !w.After(d); w = w.AddDate(0, 0, 1) {
				used += byDay[w.Format(dayFormat)]
			}
			remaining = max(limit-used, 0)
		}
		out = append(out, []any{byDay[d.Format(dayFormat)], remaining})
	}
	return out
}

func getUsage(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
	planID := str(in, "usagePlanId")
	plan, err := s.loadPlan(st, planID)
	if err != nil {
		return nil, err
	}
	start, err := time.Parse(dayFormat, str(in, "startDate"))
	if err != nil {
		return nil, badRequest("Invalid startDate %q: use YYYY-MM-DD.", str(in, "startDate"))
	}
	end, err := time.Parse(dayFormat, str(in, "endDate"))
	if err != nil {
		return nil, badRequest("Invalid endDate %q: use YYYY-MM-DD.", str(in, "endDate"))
	}
	if end.Before(start) {
		return nil, badRequest("endDate must not be before startDate.")
	}
	if end.Sub(start) > 366*24*time.Hour {
		return nil, badRequest("The date range is longer than a year.")
	}
	var keyIDs []string
	if id := str(in, "keyId"); id != "" {
		if _, err := st.get("usageplankey", planID, id); err != nil {
			return nil, notFound("Invalid API Key identifier specified")
		}
		keyIDs = []string{id}
	} else {
		keys, err := st.list("usageplankey", planID)
		if err != nil {
			return nil, err
		}
		for _, k := range keys {
			keyIDs = append(keyIDs, str(k, "id"))
		}
		sort.Strings(keyIDs)
	}
	items := doc{}
	for _, id := range keyIDs {
		byDay, err := st.usageByDay(planID, id)
		if err != nil {
			return nil, err
		}
		items[id] = usageReport(byDay, obj(plan, "quota"), start, end)
	}
	return doc{"usagePlanId": planID, "startDate": start.Format(dayFormat), "endDate": end.Format(dayFormat), "items": items}, nil
}

var _ = fmt.Sprint
