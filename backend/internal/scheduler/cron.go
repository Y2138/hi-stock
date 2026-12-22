package scheduler

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// CronSchedule represents a parsed 5-field standard cron expression (min hour dom month dow).
type CronSchedule struct {
	Minute    map[int]bool
	Hour      map[int]bool
	DOM       map[int]bool
	Month     map[int]bool
	DOW       map[int]bool
	alternate *CronSchedule
}

// ParseCron parses a 5-field cron expression supporting `*`, `*/n`, `a-b`, `a-b/n`, and comma lists.
func ParseCron(expr string) (*CronSchedule, error) {
	// Entry slots are pairs, not a Cartesian product of minutes and hours.
	if expr == EntryCheckCron {
		first, second, _ := strings.Cut(expr, ";")
		schedule, err := ParseCron(first)
		if err != nil {
			return nil, err
		}
		schedule.alternate, err = ParseCron(second)
		return schedule, err
	}
	fields := strings.Fields(strings.TrimSpace(expr))
	if len(fields) != 5 {
		return nil, fmt.Errorf("invalid cron %q: expected 5 fields, got %d", expr, len(fields))
	}
	min, err := parseCronField(fields[0], 0, 59)
	if err != nil {
		return nil, fmt.Errorf("cron minute: %w", err)
	}
	hr, err := parseCronField(fields[1], 0, 23)
	if err != nil {
		return nil, fmt.Errorf("cron hour: %w", err)
	}
	dom, err := parseCronField(fields[2], 1, 31)
	if err != nil {
		return nil, fmt.Errorf("cron dom: %w", err)
	}
	mon, err := parseCronField(fields[3], 1, 12)
	if err != nil {
		return nil, fmt.Errorf("cron month: %w", err)
	}
	dow, err := parseCronField(fields[4], 0, 7)
	if err != nil {
		return nil, fmt.Errorf("cron dow: %w", err)
	}
	if dow[7] {
		dow[0] = true
	}
	return &CronSchedule{Minute: min, Hour: hr, DOM: dom, Month: mon, DOW: dow}, nil
}

// Matches reports whether t (evaluated in its own Location, e.g. Asia/Shanghai) matches the cron schedule.
func (c *CronSchedule) Matches(t time.Time) bool {
	if c.alternate != nil && c.alternate.Matches(t) {
		return true
	}
	return c.Minute[t.Minute()] &&
		c.Hour[t.Hour()] &&
		c.DOM[t.Day()] &&
		c.Month[int(t.Month())] &&
		c.DOW[int(t.Weekday())]
}

func parseCronField(field string, minVal, maxVal int) (map[int]bool, error) {
	out := make(map[int]bool)
	for _, part := range strings.Split(field, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			return nil, fmt.Errorf("empty cron segment")
		}
		step := 1
		rangePart := part
		if strings.Contains(part, "/") {
			halves := strings.SplitN(part, "/", 2)
			rangePart = halves[0]
			s, err := strconv.Atoi(halves[1])
			if err != nil || s <= 0 {
				return nil, fmt.Errorf("invalid step %q", halves[1])
			}
			step = s
		}
		var lo, hi int
		if rangePart == "*" {
			lo, hi = minVal, maxVal
		} else if strings.Contains(rangePart, "-") {
			bounds := strings.SplitN(rangePart, "-", 2)
			var err error
			lo, err = strconv.Atoi(bounds[0])
			if err != nil {
				return nil, fmt.Errorf("invalid range start %q", bounds[0])
			}
			hi, err = strconv.Atoi(bounds[1])
			if err != nil {
				return nil, fmt.Errorf("invalid range end %q", bounds[1])
			}
		} else {
			v, err := strconv.Atoi(rangePart)
			if err != nil {
				return nil, fmt.Errorf("invalid value %q", rangePart)
			}
			lo, hi = v, v
			if strings.Contains(part, "/") {
				hi = maxVal
			}
		}
		if lo < minVal || hi > maxVal || lo > hi {
			return nil, fmt.Errorf("value out of bounds [%d,%d]: %q", minVal, maxVal, part)
		}
		for v := lo; v <= hi; v += step {
			out[v] = true
		}
	}
	return out, nil
}
