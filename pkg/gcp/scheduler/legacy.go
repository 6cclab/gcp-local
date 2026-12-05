package scheduler

// The App Engine cron.yaml schedule syntax, which Cloud Scheduler also reads
// (https://cloud.google.com/appengine/docs/standard/scheduling-jobs-with-cron-yaml):
//
//	every 5 minutes                          every 30 mins
//	every 5 minutes from 10:00 to 14:00      every 1 hours from 08:00 to 16:00
//	every 2 hours synchronized
//	every day 00:00                          every monday 09:00
//	1st,3rd tuesday                          2nd,third wednesday of month 09:00
//	2nd monday,thu                           2nd wednesday of march 17:00
//	1st,second mon,wed,fri of may 10:00      1st mon,wednesday,thu of sep,oct,nov 17:00
//	1,8,15,22 of month 09:00                 1 of jan,april,july,oct 00:00
//
// An unix-cron schedule can't say most of these (the Nth weekday of a month,
// a window inside a day), so they are schedules of their own. Times default
// to 00:00. Sub-daily intervals count from the start of each day (or from the
// "from" time), so an interval that doesn't divide the day restarts at
// midnight; Google's unsynchronized intervals count from the last run.

import (
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/robfig/cron/v3"
)

// daySchedule fires at the times of a day listed by times, on the days
// matching match.
type daySchedule struct {
	match func(day time.Time) bool
	times func(day time.Time) []time.Time
}

func (d daySchedule) Next(t time.Time) time.Time {
	loc := t.Location()
	day := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, loc)
	// The sparsest legal schedule (the 5th Monday of February) repeats within
	// about a decade.
	for i := 0; i < 366*12; i++ {
		if d.match(day) {
			for _, at := range d.times(day) {
				if at.After(t) {
					return at
				}
			}
		}
		day = day.AddDate(0, 0, 1)
	}
	return time.Time{}
}

func clock(day time.Time, minutes int) time.Time {
	return time.Date(day.Year(), day.Month(), day.Day(), minutes/60, minutes%60, 0, 0, day.Location())
}

var (
	legacyInterval = regexp.MustCompile(`^every (\d+) (?:minutes?|mins?|hours?)(?: from (\d{1,2}):(\d\d) to (\d{1,2}):(\d\d)| synchronized)?$`)
	legacyTime     = regexp.MustCompile(` (\d{1,2}):(\d\d)$`)
	legacyOrdinals = map[string]int{"1st": 1, "first": 1, "2nd": 2, "second": 2, "3rd": 3, "third": 3, "4th": 4, "fourth": 4, "5th": 5, "fifth": 5}
	legacyWeekdays = map[string]time.Weekday{"monday": time.Monday, "mon": time.Monday, "tuesday": time.Tuesday, "tue": time.Tuesday,
		"wednesday": time.Wednesday, "wed": time.Wednesday, "thursday": time.Thursday, "thu": time.Thursday, "friday": time.Friday,
		"fri": time.Friday, "saturday": time.Saturday, "sat": time.Saturday, "sunday": time.Sunday, "sun": time.Sunday}
	legacyMonths = map[string]time.Month{"january": 1, "jan": 1, "february": 2, "feb": 2, "march": 3, "mar": 3, "april": 4, "apr": 4,
		"may": 5, "june": 6, "jun": 6, "july": 7, "jul": 7, "august": 8, "aug": 8, "september": 9, "sep": 9, "sept": 9,
		"october": 10, "oct": 10, "november": 11, "nov": 11, "december": 12, "dec": 12}
)

func hhmm(h, m string) (int, bool) {
	hour, _ := strconv.Atoi(h)
	minute, _ := strconv.Atoi(m)
	return hour*60 + minute, hour < 24 && minute < 60
}

// legacySchedule parses a cron.yaml schedule, or reports false.
func legacySchedule(spec string) (cron.Schedule, bool) {
	s := strings.Join(strings.Fields(strings.ToLower(spec)), " ")
	for _, sep := range []string{", ", " ,"} {
		s = strings.ReplaceAll(s, sep, ",")
	}
	if m := legacyInterval.FindStringSubmatch(s); m != nil {
		return legacyIntervalSchedule(s, m)
	}
	at := 0
	if m := legacyTime.FindStringSubmatchIndex(s); m != nil {
		var ok bool
		if at, ok = hhmm(s[m[2]:m[3]], s[m[4]:m[5]]); !ok {
			return nil, false
		}
		s = s[:m[0]]
	}
	every := strings.HasPrefix(s, "every ")
	s = strings.TrimPrefix(s, "every ")
	left, right, hasOf := strings.Cut(s, " of ")

	var allMonths = func(time.Month) bool { return true }
	months := allMonths
	if hasOf && right != "month" {
		set := map[time.Month]bool{}
		for _, name := range strings.Split(right, ",") {
			mo, ok := legacyMonths[strings.TrimSpace(name)]
			if !ok {
				return nil, false
			}
			set[mo] = true
		}
		months = func(m time.Month) bool { return set[m] }
	}
	times := func(day time.Time) []time.Time { return []time.Time{clock(day, at)} }

	words := strings.Fields(left)
	switch {
	case left == "day" && every && !hasOf:
		return daySchedule{match: func(time.Time) bool { return true }, times: times}, true
	case len(words) == 1 && !strings.ContainsAny(left, "abcdefghijklmnopqrstuvwxyz") && hasOf:
		// Days of the month: 1,8,15,22 of month.
		set := map[int]bool{}
		for _, n := range strings.Split(left, ",") {
			d, err := strconv.Atoi(n)
			if err != nil || d < 1 || d > 31 {
				return nil, false
			}
			set[d] = true
		}
		return daySchedule{match: func(day time.Time) bool { return months(day.Month()) && set[day.Day()] }, times: times}, true
	}

	// Weekdays, with ordinals (the 2nd and 4th Monday) or after "every".
	var ords map[int]bool
	days := left
	if len(words) == 2 {
		ords = map[int]bool{}
		for _, o := range strings.Split(words[0], ",") {
			n, ok := legacyOrdinals[o]
			if !ok {
				return nil, false
			}
			ords[n] = true
		}
		days = words[1]
	} else if len(words) != 1 || !every {
		return nil, false
	}
	wd := map[time.Weekday]bool{}
	for _, name := range strings.Split(days, ",") {
		d, ok := legacyWeekdays[name]
		if !ok {
			return nil, false
		}
		wd[d] = true
	}
	return daySchedule{times: times, match: func(day time.Time) bool {
		return months(day.Month()) && wd[day.Weekday()] && (ords == nil || ords[(day.Day()-1)/7+1])
	}}, true
}

func legacyIntervalSchedule(s string, m []string) (cron.Schedule, bool) {
	n, _ := strconv.Atoi(m[1])
	if n < 1 {
		return nil, false
	}
	step := n
	if strings.Contains(s, "hour") {
		step = n * 60
	}
	from, to := 0, 24*60-1
	if m[2] != "" {
		var ok1, ok2 bool
		if from, ok1 = hhmm(m[2], m[3]); !ok1 {
			return nil, false
		}
		if to, ok2 = hhmm(m[4], m[5]); !ok2 || to < from {
			return nil, false
		}
	}
	return daySchedule{match: func(time.Time) bool { return true }, times: func(day time.Time) []time.Time {
		var out []time.Time
		for at := from; at <= to; at += step {
			out = append(out, clock(day, at))
		}
		return out
	}}, true
}
