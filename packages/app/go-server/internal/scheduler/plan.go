package scheduler

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

const timeLayout = "2006-01-02T15:04:05.000Z"

func date(t time.Time) string { return t.UTC().Format(timeLayout) }

func parseDate(value string) time.Time {
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05.999999999", "2006-01-02 15:04:05.999999999Z07:00", "2006-01-02 15:04:05.999999999"} {
		if t, err := time.Parse(layout, value); err == nil {
			return t
		}
	}
	return time.Time{}
}

func firstFiring(d definition, now time.Time) time.Time {
	if d.limit.Valid && d.scheduledCount >= d.limit.Int64 {
		return time.Time{}
	}
	start := now
	if from := parseDate(d.from); from.After(start) {
		start = from
	}
	if d.every <= 0 {
		return nextAfter(d, start)
	}
	if to := parseDate(d.to); !to.IsZero() && start.After(to) {
		return time.Time{}
	}
	return start
}

func nextAfter(d definition, after time.Time) time.Time {
	if d.limit.Valid && d.scheduledCount >= d.limit.Int64 {
		return time.Time{}
	}
	if from := parseDate(d.from); !from.IsZero() && after.Before(from) {
		after = from.Add(-time.Millisecond)
	}
	var next time.Time
	if d.every > 0 && d.every <= math.MaxInt64/int64(time.Millisecond) {
		every := time.Duration(d.every) * time.Millisecond
		next = parseDate(d.nextRun)
		if next.IsZero() {
			next = after.Add(every)
		} else if !next.After(after) {
			next = after.Add(every - after.Sub(next)%every)
		}
	} else if rule, err := parseCron(d.cron, d.timezone); err == nil {
		next = rule.next(after)
	}
	if to := parseDate(d.to); !to.IsZero() && next.After(to) {
		return time.Time{}
	}
	return next
}

func upcoming(d definition, count int, now time.Time) []string {
	runs := make([]string, 0, count)
	for d.enabled && d.lifecycle == "active" && len(runs) < count {
		next := nextAfter(d, now)
		if next.IsZero() {
			break
		}
		runs = append(runs, date(next))
		d.nextRun = date(next)
		d.scheduledCount++
		now = next
	}
	return runs
}

type cronRule struct {
	fields   [6]uint64
	location *time.Location
	domAny   bool
	dowAny   bool
	lastDay  bool
	lastDOW  uint64
	nthDOW   [7]uint8
}

var cronAliases = map[string]string{
	"@yearly": "0 0 1 1 *", "@annually": "0 0 1 1 *", "@monthly": "0 0 1 * *",
	"@weekly": "0 0 * * 0", "@daily": "0 0 * * *", "@midnight": "0 0 * * *",
	"@hourly": "0 * * * *", "@weekdays": "0 0 * * 1-5", "@weekends": "0 0 * * 0,6",
}

var cronMonths = strings.Fields("JAN FEB MAR APR MAY JUN JUL AUG SEP OCT NOV DEC")
var cronWeekdays = strings.Fields("SUN MON TUE WED THU FRI SAT")

func parseCron(text, zone string) (cronRule, error) {
	var rule cronRule
	var err error
	if zone == "" {
		zone = "UTC"
	}
	if rule.location, err = time.LoadLocation(zone); err != nil {
		return rule, err
	}
	if alias, ok := cronAliases[text]; ok {
		text = alias
	}
	parts := strings.Fields(strings.ToUpper(text))
	if len(parts) == 5 {
		parts = append([]string{"0"}, parts...)
	}
	if len(parts) != len(rule.fields) {
		return rule, fmt.Errorf("cron needs five or six fields")
	}
	minima := [...]int{0, 0, 0, 1, 1, 0}
	maxima := [...]int{59, 59, 23, 31, 12, 7}
	rule.domAny = parts[3] == "*" || parts[3] == "?"
	rule.dowAny = parts[5] == "*" || parts[5] == "?"
	for i, part := range parts {
		number := func(value string) (int, error) {
			var names []string
			switch i {
			case 4:
				names = cronMonths
			case 5:
				names = cronWeekdays
			}
			for index, name := range names {
				if value == name {
					return index + minima[i], nil
				}
			}
			n, err := strconv.Atoi(value)
			if err != nil || n < minima[i] || n > maxima[i] {
				return 0, fmt.Errorf("invalid cron field %q", part)
			}
			return n, nil
		}
		for _, item := range strings.Split(part, ",") {
			if i == 3 && item == "L" {
				rule.lastDay = true
				continue
			}
			if i == 5 {
				if weekday, occurrence, ok := strings.Cut(item, "#"); ok {
					day, err := number(weekday)
					count, countErr := strconv.Atoi(occurrence)
					if err != nil || countErr != nil || count < 1 || count > 5 {
						return rule, fmt.Errorf("invalid cron weekday %q", item)
					}
					rule.nthDOW[day%7] |= 1 << count
					continue
				}
				if weekday, ok := strings.CutSuffix(item, "L"); ok {
					day, err := number(weekday)
					if err != nil {
						return rule, err
					}
					rule.lastDOW |= 1 << (day % 7)
					continue
				}
			}
			rangeText, stepText, stepped := strings.Cut(item, "/")
			step := 1
			if stepped {
				var err error
				step, err = strconv.Atoi(stepText)
				if err != nil || step < 1 {
					return rule, fmt.Errorf("invalid cron step %q", stepText)
				}
				step = min(step, 60)
			}
			first, last := minima[i], maxima[i]
			if rangeText != "*" && rangeText != "?" {
				left, right, ranged := strings.Cut(rangeText, "-")
				var err error
				if first, err = number(left); err != nil {
					return rule, err
				}
				if ranged {
					if last, err = number(right); err != nil || last < first {
						return rule, fmt.Errorf("invalid cron range %q", rangeText)
					}
				} else if !stepped {
					last = first
				}
			}
			for value := first; value <= last; value += step {
				if i == 5 {
					rule.fields[i] |= 1 << (value % 7)
				} else {
					rule.fields[i] |= 1 << value
				}
			}
		}
	}
	return rule, nil
}

func inCron(field uint64, value int) bool { return field&(1<<value) != 0 }

func (r cronRule) dateMatches(t time.Time) bool {
	year, month, day := t.Date()
	if !inCron(r.fields[4], int(month)) {
		return false
	}
	last := time.Date(year, month+1, 0, 12, 0, 0, 0, time.UTC).Day()
	weekday := int(t.Weekday())
	dom := inCron(r.fields[3], day) || (r.lastDay && day == last)
	dow := inCron(r.fields[5], weekday) || (inCron(r.lastDOW, weekday) && day+7 > last) || inCron(uint64(r.nthDOW[weekday]), (day-1)/7+1)
	if r.domAny || r.dowAny {
		return dom && dow
	}
	return dom || dow
}

func (r cronRule) next(after time.Time) time.Time {
	t := after.In(r.location).Truncate(time.Second).Add(time.Second)
	end := t.AddDate(8, 0, 0)
	for t.Before(end) {
		matchesDate := r.dateMatches(t)
		if !matchesDate {
			year, month, day := t.Date()
			next := time.Date(year, month, day+1, 0, 0, 0, 0, r.location)
			if next.After(t) {
				t = next
				continue
			}
		}
		if matchesDate && inCron(r.fields[2], t.Hour()) && inCron(r.fields[1], t.Minute()) {
			for second := t.Second(); second < 60; second++ {
				if inCron(r.fields[0], second) {
					return t.Add(time.Duration(second-t.Second()) * time.Second)
				}
			}
		}
		t = t.Add(time.Duration(60-t.Second()) * time.Second)
	}
	return time.Time{}
}
