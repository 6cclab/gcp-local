package events

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Schedule is a rule's ScheduleExpression: rate(5 minutes) or the six-field
// AWS cron(0 12 * * ? *).
type Schedule struct {
	rate time.Duration
	cron *cronSpec
	at   time.Time
	zone *time.Location
}

var ratePattern = regexp.MustCompile(`^rate\(\s*(\d+)\s+(minute|minutes|hour|hours|day|days)\s*\)$`)

// ParseSchedule reads a schedule expression.
func ParseSchedule(expr string) (Schedule, error) {
	return parseSchedule(expr, nil)
}

// ParseScheduleInZone parses a Scheduler expression in an IANA time zone.
func ParseScheduleInZone(expr, zone string) (Schedule, error) {
	if zone == "" {
		zone = "UTC"
	}
	if zone == "Local" {
		return Schedule{}, fmt.Errorf("Invalid schedule expression time zone %q", zone)
	}
	location, err := time.LoadLocation(zone)
	if err != nil {
		return Schedule{}, err
	}
	return parseSchedule(expr, location)
}

func parseSchedule(expr string, location *time.Location) (Schedule, error) {
	expr = strings.TrimSpace(expr)
	if m := ratePattern.FindStringSubmatch(expr); m != nil {
		n, _ := strconv.Atoi(m[1])
		if n < 1 {
			return Schedule{}, fmt.Errorf("Rate value must be a positive number")
		}
		unit := m[2]
		if (n == 1) != !strings.HasSuffix(unit, "s") {
			if n == 1 {
				return Schedule{}, fmt.Errorf("Rate value of 1 must use the singular unit %q", strings.TrimSuffix(unit, "s"))
			}
			return Schedule{}, fmt.Errorf("Rate value of %d must use the plural unit %q", n, unit+"s")
		}
		d := map[string]time.Duration{"minute": time.Minute, "hour": time.Hour, "day": 24 * time.Hour}[strings.TrimSuffix(unit, "s")]
		if int64(n) > (1<<63-1)/int64(d) {
			return Schedule{}, fmt.Errorf("Rate value is too large")
		}
		return Schedule{rate: time.Duration(n) * d}, nil
	}
	if strings.HasPrefix(expr, "cron(") && strings.HasSuffix(expr, ")") {
		c, err := parseCron(strings.TrimSuffix(strings.TrimPrefix(expr, "cron("), ")"))
		if err != nil {
			return Schedule{}, err
		}
		return Schedule{cron: c, zone: location}, nil
	}
	if location != nil && strings.HasPrefix(expr, "at(") && strings.HasSuffix(expr, ")") {
		const layout = "2006-01-02T15:04:05"
		value := expr[3 : len(expr)-1]
		wall, err := time.Parse(layout, value)
		if err != nil || wall.Format(layout) != value {
			return Schedule{}, fmt.Errorf("Invalid at() expression %q", expr)
		}
		at := firstLocalTime(wall, location)
		if at.IsZero() {
			return Schedule{}, fmt.Errorf("The local time %s does not exist in %s", value, location)
		}
		return Schedule{at: at}, nil
	}
	return Schedule{}, fmt.Errorf("ScheduleExpression must be rate(value unit) or cron(minutes hours day-of-month month day-of-week year)")
}

// Next is the first time after "after" the schedule fires. A rate counts
// from anchor (when the rule was created or enabled): the first run is one
// period later. A cron ignores the anchor and fires on the minute. The zero
// time means it never fires again.
func (s Schedule) Next(anchor, after time.Time) time.Time {
	if !s.at.IsZero() {
		if s.at.After(after) {
			return s.at
		}
		return time.Time{}
	}
	if s.cron != nil {
		if s.zone == nil || s.zone == time.UTC {
			return s.cron.next(after)
		}
		local := after.In(s.zone)
		wall := time.Date(local.Year(), local.Month(), local.Day(), local.Hour(), local.Minute(), local.Second(), local.Nanosecond(), time.UTC)
		for candidate := s.cron.next(wall); !candidate.IsZero(); candidate = s.cron.next(candidate) {
			if instant := firstLocalTime(candidate, s.zone); instant.After(after) {
				return instant
			}
		}
		return time.Time{}
	}
	if s.rate == 0 {
		return time.Time{}
	}
	if after.Before(anchor) {
		after = anchor
	}
	k := after.Sub(anchor)/s.rate + 1
	return anchor.Add(k * s.rate)
}

// NextScheduler includes the start date. Rate schedules run first at the
// start date (or when created if no start date was specified).
func (s Schedule) NextScheduler(anchor, after time.Time) time.Time {
	if s.rate != 0 && after.Before(anchor) {
		return anchor
	}
	return s.Next(anchor, after)
}

func (s Schedule) OneTime() bool { return !s.at.IsZero() }

// firstLocalTime converts wall time to its earliest matching instant.
// A forward jump has no match, and a backward jump can have two.
func firstLocalTime(wall time.Time, location *time.Location) time.Time {
	var first time.Time
	limit := wall.Add(26 * time.Hour)
	for sample := wall.Add(-26 * time.Hour); !sample.After(limit); {
		local := sample.In(location)
		_, offset := local.Zone()
		candidate := wall.Add(-time.Duration(offset) * time.Second)
		_, actual := candidate.In(location).Zone()
		if actual == offset && (first.IsZero() || candidate.Before(first)) {
			first = candidate
		}
		_, end := local.ZoneBounds()
		if end.IsZero() || !end.After(sample) {
			break
		}
		sample = end
	}
	return first
}

// --- cron ---

type cronSpec struct {
	minute, hour uint64
	month        uint64 // bit 1..12
	dom          dayField
	dow          dayField
	year         map[int]bool // nil: every year
}

// dayField is a day-of-month or day-of-week field.
type dayField struct {
	any   bool   // ? or *
	bits  uint64 // plain values
	last  bool   // L: last day of the month (dom), Saturday (dow)
	lastW bool   // LW: last weekday of the month
	nearW []int  // nW: the weekday nearest day n
	lastN []int  // nL (dow): the last weekday n of the month
	nthN  [][2]int
}

var (
	monthNames = []string{"JAN", "FEB", "MAR", "APR", "MAY", "JUN", "JUL", "AUG", "SEP", "OCT", "NOV", "DEC"}
	dayNames   = []string{"SUN", "MON", "TUE", "WED", "THU", "FRI", "SAT"}
)

func parseCron(body string) (*cronSpec, error) {
	f := strings.Fields(body)
	if len(f) != 6 {
		return nil, fmt.Errorf("cron needs six fields (minutes hours day-of-month month day-of-week year), found %d", len(f))
	}
	c := &cronSpec{}
	var err error
	if c.minute, err = parseBits(f[0], 0, 59, nil, "minutes"); err != nil {
		return nil, err
	}
	if c.hour, err = parseBits(f[1], 0, 23, nil, "hours"); err != nil {
		return nil, err
	}
	if c.month, err = parseBits(f[3], 1, 12, monthNames, "month"); err != nil {
		return nil, err
	}
	if c.dom, err = parseDay(f[2], false); err != nil {
		return nil, err
	}
	if c.dow, err = parseDay(f[4], true); err != nil {
		return nil, err
	}
	if f[2] != "?" && f[4] != "?" {
		return nil, fmt.Errorf("cron can't set both day-of-month and day-of-week; use ? in one of them")
	}
	if f[2] == "?" && f[4] == "?" {
		return nil, fmt.Errorf("cron needs a value in day-of-month or day-of-week; ? is for the other one")
	}
	if f[5] != "*" {
		if c.year, err = parseYears(f[5]); err != nil {
			return nil, err
		}
	}
	return c, nil
}

func parseYears(s string) (map[int]bool, error) {
	set := map[int]bool{}
	for _, part := range strings.Split(s, ",") {
		lo, hi, step, err := parseRange(part, 1970, 2199, nil, "year")
		if err != nil {
			return nil, err
		}
		for y := lo; y <= hi; y += step {
			set[y] = true
		}
	}
	return set, nil
}

// parseRange reads one list item: *, a, a-b, a/n, a-b/n, */n.
func parseRange(part string, min, max int, names []string, what string) (lo, hi, step int, err error) {
	step = 1
	rng, stepText, hasStep := strings.Cut(part, "/")
	if hasStep {
		if step, err = strconv.Atoi(stepText); err != nil || step < 1 {
			return 0, 0, 0, fmt.Errorf("the step %q in %s isn't a positive number", stepText, what)
		}
	}
	value := func(s string) (int, error) {
		if names != nil {
			for i, n := range names {
				if strings.EqualFold(s, n) {
					return i + min, nil
				}
			}
		}
		v, err := strconv.Atoi(s)
		if err != nil || v < min || v > max {
			return 0, fmt.Errorf("%q isn't a valid value for %s (%d-%d)", s, what, min, max)
		}
		return v, nil
	}
	switch {
	case rng == "*":
		return min, max, step, nil
	case strings.Contains(rng, "-"):
		a, b, _ := strings.Cut(rng, "-")
		if lo, err = value(a); err != nil {
			return
		}
		if hi, err = value(b); err != nil {
			return
		}
		if lo > hi {
			return 0, 0, 0, fmt.Errorf("the range %q in %s runs backwards", rng, what)
		}
		return lo, hi, step, nil
	default:
		if lo, err = value(rng); err != nil {
			return
		}
		if hasStep {
			return lo, max, step, nil
		}
		return lo, lo, 1, nil
	}
}

func parseBits(s string, min, max int, names []string, what string) (uint64, error) {
	var bits uint64
	for _, part := range strings.Split(s, ",") {
		lo, hi, step, err := parseRange(part, min, max, names, what)
		if err != nil {
			return 0, err
		}
		for v := lo; v <= hi; v += step {
			bits |= 1 << uint(v)
		}
	}
	return bits, nil
}

// parseDay reads day-of-month (1-31) or day-of-week (1-7, SUN is 1).
func parseDay(s string, week bool) (dayField, error) {
	var d dayField
	if s == "?" || s == "*" {
		d.any = true
		return d, nil
	}
	min, max, names, what := 1, 31, []string(nil), "day-of-month"
	if week {
		min, max, names, what = 1, 7, dayNames, "day-of-week"
	}
	for _, part := range strings.Split(s, ",") {
		up := strings.ToUpper(part)
		switch {
		case up == "L":
			d.last = true
		case up == "LW" && !week:
			d.lastW = true
		case strings.HasSuffix(up, "W") && !week:
			n, err := strconv.Atoi(strings.TrimSuffix(up, "W"))
			if err != nil || n < 1 || n > 31 {
				return d, fmt.Errorf("%q isn't a valid nearest-weekday value (1W-31W)", part)
			}
			d.nearW = append(d.nearW, n)
		case strings.HasSuffix(up, "L") && week:
			n, err := dayNumber(strings.TrimSuffix(up, "L"))
			if err != nil {
				return d, fmt.Errorf("%q isn't a valid last-weekday value (like 6L)", part)
			}
			d.lastN = append(d.lastN, n)
		case strings.Contains(up, "#") && week:
			a, b, _ := strings.Cut(up, "#")
			n, err1 := dayNumber(a)
			k, err2 := strconv.Atoi(b)
			if err1 != nil || err2 != nil || k < 1 || k > 5 {
				return d, fmt.Errorf("%q isn't a valid nth-weekday value (like 6#3)", part)
			}
			d.nthN = append(d.nthN, [2]int{n, k})
		default:
			lo, hi, step, err := parseRange(part, min, max, names, what)
			if err != nil {
				return d, err
			}
			for v := lo; v <= hi; v += step {
				d.bits |= 1 << uint(v)
			}
		}
	}
	return d, nil
}

func dayNumber(s string) (int, error) {
	for i, n := range dayNames {
		if s == n {
			return i + 1, nil
		}
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 1 || n > 7 {
		return 0, fmt.Errorf("not a day of the week")
	}
	return n, nil
}

func daysIn(year int, month time.Month) int {
	return time.Date(year, month+1, 0, 0, 0, 0, 0, time.UTC).Day()
}

func isWeekday(year int, month time.Month, day int) bool {
	w := time.Date(year, month, day, 0, 0, 0, 0, time.UTC).Weekday()
	return w != time.Saturday && w != time.Sunday
}

// matchesDay reports whether the day fits the day-of-month and day-of-week
// fields: whichever isn't "?" decides.
func (c *cronSpec) matchesDay(year int, month time.Month, day int) bool {
	n := daysIn(year, month)
	weekday := int(time.Date(year, month, day, 0, 0, 0, 0, time.UTC).Weekday()) + 1 // SUN = 1
	if !c.dom.any {
		d := c.dom
		if d.bits&(1<<uint(day)) != 0 || (d.last && day == n) {
			return true
		}
		if d.lastW {
			last := n
			for !isWeekday(year, month, last) {
				last--
			}
			if day == last {
				return true
			}
		}
		for _, target := range d.nearW {
			if target > n {
				continue
			}
			near := target
			switch time.Date(year, month, target, 0, 0, 0, 0, time.UTC).Weekday() {
			case time.Saturday:
				near = target - 1
				if near < 1 {
					near = target + 2
				}
			case time.Sunday:
				near = target + 1
				if near > n {
					near = target - 2
				}
			}
			if day == near {
				return true
			}
		}
		return false
	}
	d := c.dow
	if d.any {
		return true
	}
	if d.bits&(1<<uint(weekday)) != 0 || (d.last && weekday == 7) {
		return true
	}
	for _, w := range d.lastN {
		if weekday == w && day+7 > n {
			return true
		}
	}
	for _, nth := range d.nthN {
		if weekday == nth[0] && (day-1)/7+1 == nth[1] {
			return true
		}
	}
	return false
}

func (c *cronSpec) yearOK(y int) bool { return c.year == nil && y <= 2199 || c.year[y] }

// next is the first matching minute strictly after "after" (in UTC).
func (c *cronSpec) next(after time.Time) time.Time {
	t := after.UTC().Truncate(time.Minute).Add(time.Minute)
	for t.Year() <= 2199 {
		if !c.yearOK(t.Year()) {
			t = time.Date(t.Year()+1, 1, 1, 0, 0, 0, 0, time.UTC)
			continue
		}
		if c.month&(1<<uint(t.Month())) == 0 {
			t = time.Date(t.Year(), t.Month()+1, 1, 0, 0, 0, 0, time.UTC)
			continue
		}
		if !c.matchesDay(t.Year(), t.Month(), t.Day()) {
			t = time.Date(t.Year(), t.Month(), t.Day()+1, 0, 0, 0, 0, time.UTC)
			continue
		}
		for h := t.Hour(); h < 24; h++ {
			if c.hour&(1<<uint(h)) == 0 {
				continue
			}
			from := 0
			if h == t.Hour() {
				from = t.Minute()
			}
			for m := from; m < 60; m++ {
				if c.minute&(1<<uint(m)) != 0 {
					return time.Date(t.Year(), t.Month(), t.Day(), h, m, 0, 0, time.UTC)
				}
			}
		}
		t = time.Date(t.Year(), t.Month(), t.Day()+1, 0, 0, 0, 0, time.UTC)
	}
	return time.Time{}
}
