package main

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata"
)

type cronSpec struct {
	minutes [60]bool
	hours   [24]bool
	dom     [32]bool
	months  [13]bool
	dow     [7]bool
	domWild bool
	dowWild bool
}

var cronMonthNames = map[string]int{
	"jan": 1, "feb": 2, "mar": 3, "apr": 4, "may": 5, "jun": 6,
	"jul": 7, "aug": 8, "sep": 9, "oct": 10, "nov": 11, "dec": 12,
}

var cronDowNames = map[string]int{
	"sun": 0, "mon": 1, "tue": 2, "wed": 3, "thu": 4, "fri": 5, "sat": 6,
}

func parseCron(expr string) (*cronSpec, error) {
	trimmed := strings.TrimSpace(expr)
	if trimmed == "" {
		return nil, errors.New("cron expression is required")
	}
	switch strings.ToLower(trimmed) {
	case "@hourly":
		trimmed = "0 * * * *"
	case "@daily", "@midnight":
		trimmed = "0 0 * * *"
	case "@weekly":
		trimmed = "0 0 * * 0"
	case "@monthly":
		trimmed = "0 0 1 * *"
	case "@yearly", "@annually":
		trimmed = "0 0 1 1 *"
	}
	fields := strings.Fields(trimmed)
	if len(fields) != 5 {
		return nil, fmt.Errorf("cron expression must have 5 fields (minute hour day month weekday), got %d", len(fields))
	}
	var spec cronSpec
	if _, err := parseCronField(fields[0], 0, 59, nil, false, spec.minutes[:]); err != nil {
		return nil, fmt.Errorf("cron minute: %w", err)
	}
	if _, err := parseCronField(fields[1], 0, 23, nil, false, spec.hours[:]); err != nil {
		return nil, fmt.Errorf("cron hour: %w", err)
	}
	domWild, err := parseCronField(fields[2], 1, 31, nil, false, spec.dom[:])
	if err != nil {
		return nil, fmt.Errorf("cron day of month: %w", err)
	}
	spec.domWild = domWild
	if _, err = parseCronField(fields[3], 1, 12, cronMonthNames, false, spec.months[:]); err != nil {
		return nil, fmt.Errorf("cron month: %w", err)
	}
	dowWild, err := parseCronField(fields[4], 0, 6, cronDowNames, true, spec.dow[:])
	if err != nil {
		return nil, fmt.Errorf("cron weekday: %w", err)
	}
	spec.dowWild = dowWild
	return &spec, nil
}

func parseCronField(field string, minVal, maxVal int, names map[string]int, wrapSeven bool, out []bool) (wildcard bool, err error) {
	if field == "*" {
		for i := minVal; i <= maxVal; i++ {
			out[i] = true
		}
		return true, nil
	}
	parts := strings.Split(field, ",")
	for _, part := range parts {
		if part == "" {
			return false, errors.New("empty list item")
		}
		rangeExpr := part
		step := 1
		if slash := strings.IndexByte(part, '/'); slash >= 0 {
			rangeExpr = part[:slash]
			stepStr := part[slash+1:]
			step, err = strconv.Atoi(stepStr)
			if err != nil || step <= 0 {
				return false, fmt.Errorf("invalid step %q", stepStr)
			}
			if rangeExpr == "" {
				return false, errors.New("missing range before step")
			}
		}
		var start, end int
		if rangeExpr == "*" {
			start, end = minVal, maxVal
		} else if dash := strings.IndexByte(rangeExpr, '-'); dash >= 0 {
			start, err = parseCronAtom(rangeExpr[:dash], minVal, maxVal, names, wrapSeven, false)
			if err != nil {
				return false, err
			}
			end, err = parseCronAtom(rangeExpr[dash+1:], minVal, maxVal, names, wrapSeven, true)
			if err != nil {
				return false, err
			}
			if start > end {
				return false, fmt.Errorf("range start %d exceeds end %d", start, end)
			}
		} else {
			start, err = parseCronAtom(rangeExpr, minVal, maxVal, names, wrapSeven, false)
			if err != nil {
				return false, err
			}
			if strings.ContainsRune(part, '/') {
				end = maxVal
			} else {
				end = start
			}
		}
		for v := start; v <= end; v += step {
			idx := v
			if wrapSeven && idx == 7 {
				idx = 0
			}
			out[idx] = true
		}
	}
	return false, nil
}

func parseCronAtom(raw string, minVal, maxVal int, names map[string]int, wrapSeven, allowSevenEnd bool) (int, error) {
	lower := strings.ToLower(strings.TrimSpace(raw))
	if names != nil {
		if v, ok := names[lower]; ok {
			return v, nil
		}
	}
	v, err := strconv.Atoi(lower)
	if err != nil {
		return 0, fmt.Errorf("invalid value %q", raw)
	}
	if wrapSeven && v == 7 {
		if allowSevenEnd {
			return 7, nil
		}
		return 0, nil
	}
	if v < minVal || v > maxVal {
		return 0, fmt.Errorf("value %d out of range [%d,%d]", v, minVal, maxVal)
	}
	return v, nil
}

func (c *cronSpec) dayMatches(local time.Time) bool {
	if c.domWild && c.dowWild {
		return true
	}
	if c.domWild {
		return c.dow[int(local.Weekday())]
	}
	if c.dowWild {
		return c.dom[local.Day()]
	}
	return c.dom[local.Day()] || c.dow[int(local.Weekday())]
}

func (c *cronSpec) matches(local time.Time) bool {
	return c.minutes[local.Minute()] &&
		c.hours[local.Hour()] &&
		c.months[int(local.Month())] &&
		c.dayMatches(local)
}

func addUTCMinutes(t time.Time, minutes int) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute()+minutes, 0, 0, time.UTC)
}

// nextAfter returns the first matching UTC minute strictly after after in loc.
func (c *cronSpec) nextAfter(loc *time.Location, after time.Time) (time.Time, bool) {
	if loc == nil {
		loc = time.UTC
	}
	cur := addUTCMinutes(after.UTC(), 1)
	limit := cur.Add(4 * 366 * 24 * time.Hour)
	for !cur.After(limit) {
		local := cur.In(loc)
		if c.matches(local) {
			return cur, true
		}
		if (!c.hours[local.Hour()] || !c.months[int(local.Month())] || !c.dayMatches(local)) && local.Minute() < 45 {
			cur = addUTCMinutes(cur, 15)
			continue
		}
		cur = addUTCMinutes(cur, 1)
	}
	return time.Time{}, false
}

// nextN returns up to n matching UTC timestamps strictly after after.
func (c *cronSpec) nextN(loc *time.Location, after time.Time, n int) []time.Time {
	out := make([]time.Time, 0, n)
	cursor := after
	for len(out) < n {
		next, ok := c.nextAfter(loc, cursor)
		if !ok {
			break
		}
		out = append(out, next)
		cursor = next
	}
	return out
}

// latestBetween returns the latest matching UTC minute strictly after after and at or before until.
func (c *cronSpec) latestBetween(loc *time.Location, after, until time.Time) (time.Time, bool) {
	if loc == nil {
		loc = time.UTC
	}
	cur := until.UTC().Truncate(time.Minute)
	floor := after.UTC()
	if !cur.After(floor) {
		return time.Time{}, false
	}
	oldest := cur.Add(-4 * 366 * 24 * time.Hour)
	if oldest.After(floor) {
		floor = oldest
	}
	for cur.After(floor) {
		local := cur.In(loc)
		if c.matches(local) {
			return cur, true
		}
		if (!c.hours[local.Hour()] || !c.months[int(local.Month())] || !c.dayMatches(local)) && local.Minute() > 15 {
			candidate := cur.Add(-15 * time.Minute)
			if candidate.After(floor) {
				cur = candidate
				continue
			}
		}
		cur = cur.Add(-time.Minute)
	}
	return time.Time{}, false
}
