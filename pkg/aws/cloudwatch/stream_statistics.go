package cloudwatch

import (
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

type statisticRange struct {
	kind      string
	low, high float64
	percent   bool
}

var rangeStatistic = regexp.MustCompile(`^(TM|WM|TC|TS|PR)\(([^:]*):([^:]*)\)$`)

func parseStatisticRange(stat string) (statisticRange, bool) {
	if stat == "IQM" {
		return statisticRange{"TM", 25, 75, true}, true
	}
	var kind, low, high string
	if m := rangeStatistic.FindStringSubmatch(stat); m != nil {
		kind, low, high = m[1], m[2], m[3]
	} else if len(stat) > 2 && slices.Contains([]string{"tm", "wm", "tc", "ts"}, stat[:2]) {
		kind, high = strings.ToUpper(stat[:2]), stat[2:]+"%"
	} else {
		return statisticRange{}, false
	}
	pct := strings.HasSuffix(low, "%") || strings.HasSuffix(high, "%")
	out := statisticRange{kind: kind, low: math.Inf(-1), high: math.Inf(1), percent: pct}
	if (kind == "PR" && pct) || (low == "" && high == "") {
		return out, false
	}
	if pct {
		out.low, out.high = 0, 100
	}
	bound := func(s string, dest *float64) bool {
		if s == "" {
			return true
		}
		if has := strings.HasSuffix(s, "%"); has != pct {
			return false
		}
		v, err := strconv.ParseFloat(strings.TrimSuffix(s, "%"), 64)
		if err != nil || !validNumber(v) || pct && (v < 0 || v > 100) {
			return false
		}
		*dest = v
		return true
	}
	ok := bound(low, &out.low) && bound(high, &out.high) && out.low < out.high
	return out, ok
}

func extendedStreamStatistic(a aggregate, stat string) (float64, bool) {
	if v, ok := statistic(a, stat); ok {
		return v, true
	}
	r, ok := parseStatisticRange(stat)
	if !ok || a.Min < 0 || a.withoutRaw || len(a.Values) == 0 {
		return 0, false
	}
	samples := slices.Clone(a.Values)
	slices.SortFunc(samples, func(a, b weighted) int {
		if a.Value < b.Value {
			return -1
		}
		if a.Value > b.Value {
			return 1
		}
		return 0
	})
	var count, sum, offset float64
	low, high := r.low, r.high
	if r.kind == "WM" && r.percent {
		low, _ = statistic(a, "p"+strconv.FormatFloat(low, 'f', -1, 64))
		high, _ = statistic(a, "p"+strconv.FormatFloat(high, 'f', -1, 64))
	}
	for _, p := range samples {
		weight := p.Count
		v := p.Value
		switch {
		case r.kind == "WM":
			v = min(high, max(low, v))
		case r.percent:
			weight = max(0, min(offset+p.Count, r.high*a.Count/100)-max(offset, r.low*a.Count/100))
		case v <= low || v > high:
			weight = 0
		}
		count += weight
		sum += weight * v
		offset += p.Count
	}
	switch r.kind {
	case "PR":
		return 100 * count / a.Count, true
	case "TC":
		return count, true
	case "TS":
		return sum, true
	default:
		if count > 0 {
			return sum / count, true
		}
		return 0, false
	}
}
