package bigquery

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

type transferSchedule struct {
	interval   time.Duration
	start, end int // UTC minutes for a daily interval window
	minute     int
	days       map[time.Weekday]bool
	months     map[time.Month]bool
	ordinals   map[int]bool
	dates      map[int]bool
}

var intervalSchedule = regexp.MustCompile(`^every (?:(\d+) )?(minute|hour|day)s?(?: from (\d\d:\d\d) to (\d\d:\d\d))?(?: on ([a-z,]+))?$`)

// parseSchedule parses BigQuery's UTC transfer schedules. Unrestricted
// intervals are anchored to the time of the last scheduled run.
func parseSchedule(value string) (transferSchedule, error) {
	value = strings.Join(strings.Fields(strings.ToLower(value)), " ")
	s := transferSchedule{end: 23*60 + 59}
	bad := func() (transferSchedule, error) {
		return transferSchedule{}, fmt.Errorf("invalid BigQuery transfer schedule %q", value)
	}
	if m := intervalSchedule.FindStringSubmatch(value); m != nil {
		n := 1
		if m[1] != "" {
			var err error
			n, err = strconv.Atoi(m[1])
			if err != nil || n < 1 || n > 365*24*60 {
				return bad()
			}
		}
		unit := map[string]time.Duration{"minute": time.Minute, "hour": time.Hour, "day": 24 * time.Hour}[m[2]]
		s.interval = time.Duration(n) * unit
		if s.interval < 5*time.Minute {
			return transferSchedule{}, fmt.Errorf("scheduled queries require an interval of at least 5 minutes")
		}
		if m[3] != "" {
			var err error
			s.start, err = clockMinute(m[3])
			if err != nil {
				return bad()
			}
			s.end, err = clockMinute(m[4])
			if err != nil || s.end < s.start {
				return bad()
			}
		}
		if m[5] != "" {
			var ok bool
			s.days, ok = weekdays(m[5])
			if !ok {
				return bad()
			}
		}
		if (m[3] != "" || m[5] != "") && s.interval >= 24*time.Hour {
			return bad()
		}
		return s, nil
	}
	prefix, clock, ok := strings.Cut(value, " ")
	if !ok {
		return bad()
	}
	last := strings.LastIndexByte(value, ' ')
	prefix, clock = value[:last], value[last+1:]
	minute, err := clockMinute(clock)
	if err != nil {
		return bad()
	}
	s.minute = minute
	if prefix == "daily" || prefix == "every day" {
		return s, nil
	}
	prefix, months, hasMonths := strings.Cut(prefix, " of ")
	if hasMonths {
		var ok bool
		s.months, ok = scheduleMonths(months)
		if !ok {
			return bad()
		}
	}
	ordinal, dayList, hasDays := strings.Cut(prefix, " ")
	if ordinal == "every" && hasDays {
		s.days, ok = weekdays(dayList)
		if !ok {
			return bad()
		}
		return s, nil
	}
	s.ordinals = map[int]bool{}
	for _, part := range strings.Split(ordinal, ",") {
		switch part {
		case "first", "1st":
			s.ordinals[1] = true
		case "second", "2nd":
			s.ordinals[2] = true
		case "third", "3rd":
			s.ordinals[3] = true
		case "fourth", "4th":
			s.ordinals[4] = true
		case "fifth", "5th":
			s.ordinals[5] = true
		case "last":
			s.ordinals[-1] = true
		default:
			n, err := strconv.Atoi(part)
			if err != nil || n < 1 || n > 31 || hasDays {
				return bad()
			}
			if s.dates == nil {
				s.dates = map[int]bool{}
			}
			s.dates[n] = true
		}
	}
	if hasDays {
		s.days, ok = weekdays(dayList)
		if !ok {
			return bad()
		}
	} else {
		for n := range s.ordinals {
			if n < 1 {
				return bad()
			}
			if s.dates == nil {
				s.dates = map[int]bool{}
			}
			s.dates[n] = true
		}
		s.ordinals = nil
	}
	return s, nil
}

func clockMinute(value string) (int, error) {
	t, err := time.Parse("15:04", value)
	return t.Hour()*60 + t.Minute(), err
}

func weekdays(value string) (map[time.Weekday]bool, bool) {
	out := map[time.Weekday]bool{}
	for _, part := range strings.Split(value, ",") {
		found := false
		for day := time.Sunday; day <= time.Saturday; day++ {
			name := strings.ToLower(day.String())
			if part == name || part == name[:3] {
				out[day] = true
				found = true
				break
			}
		}
		if !found {
			return nil, false
		}
	}
	return out, true
}

func scheduleMonths(value string) (map[time.Month]bool, bool) {
	switch value {
	case "month":
		return nil, true
	case "quarter":
		return map[time.Month]bool{time.January: true, time.April: true, time.July: true, time.October: true}, true
	}
	out := map[time.Month]bool{}
	for _, part := range strings.Split(value, ",") {
		found := false
		for month := time.January; month <= time.December; month++ {
			name := strings.ToLower(month.String())
			if part == name || part == name[:3] {
				out[month] = true
				found = true
				break
			}
		}
		if !found {
			return nil, false
		}
	}
	return out, true
}

func (s transferSchedule) next(after time.Time) time.Time {
	after = after.UTC()
	if s.interval > 0 && s.days == nil && s.start == 0 && s.end == 23*60+59 {
		return after.Add(s.interval)
	}
	day := after.Truncate(24 * time.Hour)
	for i := 0; i < 8*366; i++ {
		if (s.days == nil || s.days[day.Weekday()]) &&
			(s.months == nil || s.months[day.Month()]) &&
			(s.dates == nil || s.dates[day.Day()]) &&
			(s.ordinals == nil || s.ordinals[(day.Day()-1)/7+1] || s.ordinals[-1] && day.AddDate(0, 0, 7).Month() != day.Month()) {
			if s.interval == 0 {
				candidate := day.Add(time.Duration(s.minute) * time.Minute)
				if candidate.After(after) {
					return candidate
				}
			} else {
				start := day.Add(time.Duration(s.start) * time.Minute)
				end := day.Add(time.Duration(s.end) * time.Minute)
				if !start.After(after) {
					start = start.Add((after.Sub(start)/s.interval + 1) * s.interval)
				}
				if !start.After(end) {
					return start
				}
			}
		}
		day = day.AddDate(0, 0, 1)
	}
	return time.Time{}
}
