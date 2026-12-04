package logs

import (
	"cmp"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

type aggregation struct {
	name, op   string
	expr       *expression
	percentile float64
}

type statsGroup struct {
	queryColumn
	period int64
}

type statsRule struct {
	aggregates []aggregation
	groups     []statsGroup
}

var callPattern = regexp.MustCompile(`(?s)^([a-zA-Z_]+)\s*\((.*)\)$`)
var binPeriod = regexp.MustCompile(`^([0-9]+)([smhd])$`)

func parseStats(s string) (statsRule, error) {
	var rule statsRule
	parts := splitTop(s, "by")
	if len(parts) > 2 {
		return rule, fmt.Errorf("expected one by clause")
	}
	for _, item := range splitTop(parts[0], ",") {
		agg, err := parseAggregation(item)
		if err != nil {
			return rule, err
		}
		rule.aggregates = append(rule.aggregates, agg)
	}
	if len(parts) == 2 {
		for _, item := range splitTop(parts[1], ",") {
			group, err := parseStatsGroup(item)
			if err != nil {
				return rule, err
			}
			rule.groups = append(rule.groups, group)
		}
	}
	return rule, nil
}

func parseAggregation(s string) (aggregation, error) {
	source, name, err := namedExpression(s)
	agg := aggregation{name: name}
	if err != nil {
		return agg, err
	}
	call := callPattern.FindStringSubmatch(source)
	if call == nil {
		return agg, fmt.Errorf("expected an aggregation, found %q", source)
	}
	agg.op = strings.ToLower(call[1])
	args := splitTop(call[2], ",")
	n := 1
	switch agg.op {
	case "count":
		if len(args) == 1 && (args[0] == "" || args[0] == "*") {
			return agg, nil
		}
	case "count_distinct", "countdistinct", "sum", "avg", "min", "max", "stddev", "earliest", "latest":
	case "pct":
		n = 2
	default:
		return agg, fmt.Errorf("unknown aggregation function %q", call[1])
	}
	if len(args) != n {
		return agg, fmt.Errorf("%s needs %d argument(s)", call[1], n)
	}
	if agg.op == "pct" {
		p, ok := number(args[1])
		if !ok || p < 0 || p > 100 {
			return agg, fmt.Errorf("pct needs a percentile between 0 and 100")
		}
		agg.percentile = p
	}
	agg.expr, err = parseExpression(args[0])
	if err != nil {
		return agg, fmt.Errorf("%s: %w", call[1], err)
	}
	return agg, nil
}

func parseStatsGroup(s string) (statsGroup, error) {
	source, name, err := namedExpression(s)
	group := statsGroup{queryColumn: queryColumn{name: name}}
	if err != nil {
		return group, err
	}
	call := callPattern.FindStringSubmatch(source)
	if call == nil || !strings.EqualFold(call[1], "bin") {
		column, err := parseColumns(s)
		if err != nil {
			return group, err
		}
		group.queryColumn = column[0]
		return group, nil
	}
	period := binPeriod.FindStringSubmatch(strings.TrimSpace(call[2]))
	if period == nil {
		return group, fmt.Errorf("bin needs a positive period in s, m, h or d")
	}
	n, err := strconv.ParseInt(period[1], 10, 64)
	if err != nil || n < 1 {
		return group, fmt.Errorf("bin needs a positive period, found %q", call[2])
	}
	switch period[2] {
	case "s":
		group.period = min(n, 60) * 1000
	case "m":
		group.period = min(n, 60) * 60_000
	case "h":
		group.period = min(n, 24) * 3_600_000
	case "d":
		if n > math.MaxInt64/86_400_000 {
			return group, fmt.Errorf("bin period %q is too large", call[2])
		}
		group.period = n * 86_400_000
	}
	return group, nil
}

func (g statsGroup) value(row queryRow) (string, bool) {
	if g.expr != nil {
		return g.expr.eval(row)
	}
	if row.event == nil {
		return "", false
	}
	ts := row.event.Timestamp
	remainder := ts % g.period
	if remainder < 0 {
		remainder += g.period
	}
	if remainder >= g.period-remainder {
		return formatTimestamp(ts + (g.period - remainder)), true
	}
	return formatTimestamp(ts - remainder), true
}

func (rule statsRule) fields() []string {
	var names []string
	for _, g := range rule.groups {
		names = append(names, g.name)
	}
	for _, a := range rule.aggregates {
		names = append(names, a.name)
	}
	return names
}

// Length prefixes distinguish missing fields, empty strings and delimiters in data.
func groupKey(row queryRow, fields []string) (string, bool) {
	var key strings.Builder
	complete := true
	for _, field := range fields {
		value, ok := row.get(field)
		if !ok {
			key.WriteByte('-')
			complete = false
			continue
		}
		key.WriteString(strconv.Itoa(len(value)))
		key.WriteByte(':')
		key.WriteString(value)
	}
	return key.String(), complete
}

type statsBucket struct {
	row    queryRow
	states []aggregateState
}

func (rule statsRule) apply(rows []queryRow) []queryRow {
	names := rule.fields()[:len(rule.groups)]
	indexes := make(map[string]int)
	var buckets []statsBucket
	if len(rule.groups) == 0 {
		indexes[""] = 0
		buckets = append(buckets, statsBucket{states: make([]aggregateState, len(rule.aggregates))})
	}
	for _, row := range rows {
		var group queryRow
		for _, g := range rule.groups {
			if value, ok := g.value(row); ok {
				group.set(g.name, value)
			}
		}
		key, _ := groupKey(group, names)
		i, exists := indexes[key]
		if !exists {
			i = len(buckets)
			indexes[key] = i
			buckets = append(buckets, statsBucket{row: group, states: make([]aggregateState, len(rule.aggregates))})
		}
		for j, agg := range rule.aggregates {
			buckets[i].states[j].add(agg, row)
		}
	}
	results := make([]queryRow, len(buckets))
	for i, b := range buckets {
		results[i] = b.row
		for j, agg := range rule.aggregates {
			if value, ok := b.states[j].result(agg); ok {
				results[i].set(agg.name, value)
			}
		}
	}
	return results
}

type aggregateState struct {
	count                    int
	total, mean, squaredDiff float64
	value                    string
	timestamp                int64
	distinct                 map[string]struct{}
	samples                  []float64
}

func (s *aggregateState) add(agg aggregation, row queryRow) {
	if agg.expr == nil {
		s.count++
		return
	}
	value, ok := agg.expr.eval(row)
	if !ok {
		return
	}
	switch agg.op {
	case "count":
		s.count++
	case "count_distinct", "countdistinct":
		if s.distinct == nil {
			s.distinct = make(map[string]struct{})
		}
		s.distinct[value] = struct{}{}
	case "min", "max":
		order := compareValues(value, s.value)
		if s.count == 0 || (agg.op == "min" && order < 0) || (agg.op == "max" && order > 0) {
			s.value = value
		}
		s.count++
	case "earliest", "latest":
		if row.event == nil {
			return
		}
		ts := row.event.Timestamp
		if s.count == 0 || (agg.op == "earliest" && ts < s.timestamp) || (agg.op == "latest" && ts > s.timestamp) {
			s.value, s.timestamp = value, ts
		}
		s.count++
	default:
		n, ok := number(value)
		if !ok {
			return
		}
		s.count++
		s.total += n
		if agg.op == "pct" {
			s.samples = append(s.samples, n)
		}
		if agg.op == "stddev" {
			// Welford's method avoids subtracting large, nearly equal squares.
			delta := n - s.mean
			s.mean += delta / float64(s.count)
			s.squaredDiff += delta * (n - s.mean)
		}
	}
}

func (s *aggregateState) result(agg aggregation) (string, bool) {
	switch agg.op {
	case "count":
		return strconv.Itoa(s.count), true
	case "count_distinct", "countdistinct":
		return strconv.Itoa(len(s.distinct)), true
	}
	if s.count == 0 {
		return "", false
	}
	switch agg.op {
	case "sum":
		return formatNumber(s.total), true
	case "avg":
		return formatNumber(s.total / float64(s.count)), true
	case "stddev":
		return formatNumber(math.Sqrt(s.squaredDiff / float64(s.count))), true
	case "pct":
		sort.Float64s(s.samples)
		rank := float64(s.count-1) * agg.percentile / 100
		low, high := int(math.Floor(rank)), int(math.Ceil(rank))
		return formatNumber(s.samples[low] + (rank-float64(low))*(s.samples[high]-s.samples[low])), true
	default:
		return s.value, true
	}
}

func compareValues(a, b string) int {
	x, xOK := number(a)
	y, yOK := number(b)
	switch {
	case xOK && yOK:
		return cmp.Compare(x, y)
	case xOK:
		return 1
	case yOK:
		return -1
	}
	for len(a) != 0 && len(b) != 0 {
		if isDigit(a[0]) && isDigit(b[0]) {
			an, bn := digitPrefix(a), digitPrefix(b)
			if an != bn {
				return cmp.Compare(an, bn)
			}
			if order := strings.Compare(a[:an], b[:bn]); order != 0 {
				return order
			}
			a, b = a[an:], b[bn:]
			continue
		}
		if a[0] != b[0] {
			return cmp.Compare(a[0], b[0])
		}
		a, b = a[1:], b[1:]
	}
	return cmp.Compare(len(a), len(b))
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

func digitPrefix(s string) int {
	i := 0
	for i < len(s) && isDigit(s[i]) {
		i++
	}
	return i
}
