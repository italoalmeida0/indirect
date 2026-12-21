package apps

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// CronSchedule represents a parsed 5-field cron expression:
// minute (0-59), hour (0-23), day-of-month (1-31), month (1-12), day-of-week (0-6, Sun=0).
type CronSchedule struct {
	Expr          string
	minutes       uint64 // bits 0..59
	hours         uint32 // bits 0..23
	dom           uint32 // bits 1..31
	months        uint16 // bits 1..12
	dow           uint8  // bits 0..6 (0=Sunday)
	domWildcard   bool
	dowWildcard   bool
}

var monthAliases = map[string]int{
	"jan": 1, "feb": 2, "mar": 3, "apr": 4, "may": 5, "jun": 6,
	"jul": 7, "aug": 8, "sep": 9, "oct": 10, "nov": 11, "dec": 12,
}

var dowAliases = map[string]int{
	"sun": 0, "mon": 1, "tue": 2, "wed": 3, "thu": 4, "fri": 5, "sat": 6,
}

// ParseCron parses a standard 5-field cron expression (`*`, `*/n`, `a-b`, `a-b/n`, `a,b,c`).
func ParseCron(expr string) (*CronSchedule, error) {
	trimmed := strings.TrimSpace(expr)
	fields := strings.Fields(trimmed)
	if len(fields) != 5 {
		return nil, fmt.Errorf("invalid cron expression %q: expected 5 fields, got %d", expr, len(fields))
	}

	minMask, _, err := parseCronField(fields[0], 0, 59, nil, false)
	if err != nil {
		return nil, fmt.Errorf("invalid cron minute field %q: %w", fields[0], err)
	}
	hourMask, _, err := parseCronField(fields[1], 0, 23, nil, false)
	if err != nil {
		return nil, fmt.Errorf("invalid cron hour field %q: %w", fields[1], err)
	}
	domMask, domWild, err := parseCronField(fields[2], 1, 31, nil, false)
	if err != nil {
		return nil, fmt.Errorf("invalid cron day-of-month field %q: %w", fields[2], err)
	}
	monthMask, _, err := parseCronField(fields[3], 1, 12, monthAliases, false)
	if err != nil {
		return nil, fmt.Errorf("invalid cron month field %q: %w", fields[3], err)
	}
	dowMask, dowWild, err := parseCronField(fields[4], 0, 6, dowAliases, true)
	if err != nil {
		return nil, fmt.Errorf("invalid cron day-of-week field %q: %w", fields[4], err)
	}

	return &CronSchedule{
		Expr:        strings.Join(fields, " "),
		minutes:     minMask,
		hours:       uint32(hourMask),
		dom:         uint32(domMask),
		months:      uint16(monthMask),
		dow:         uint8(dowMask),
		domWildcard: domWild,
		dowWildcard: dowWild,
	}, nil
}

func parseCronField(field string, minVal, maxVal int, aliases map[string]int, allowSevenAsZero bool) (uint64, bool, error) {
	if field == "" {
		return 0, false, fmt.Errorf("empty field")
	}
	if field == "*" {
		var mask uint64
		for i := minVal; i <= maxVal; i++ {
			mask |= 1 << uint(i)
		}
		return mask, true, nil
	}

	var mask uint64
	parts := strings.Split(field, ",")
	for _, part := range parts {
		if part == "" {
			return 0, false, fmt.Errorf("empty list entry")
		}
		step := 1
		rangePart := part
		if idx := strings.IndexByte(part, '/'); idx >= 0 {
			rangePart = part[:idx]
			stepStr := part[idx+1:]
			if strings.ContainsRune(stepStr, '/') || stepStr == "" {
				return 0, false, fmt.Errorf("invalid step in %q", part)
			}
			n, err := strconv.Atoi(stepStr)
			if err != nil || n <= 0 {
				return 0, false, fmt.Errorf("step must be a positive integer in %q", part)
			}
			step = n
		}

		var start, end int
		if rangePart == "*" {
			start, end = minVal, maxVal
		} else if dash := strings.IndexByte(rangePart, '-'); dash >= 0 {
			left := rangePart[:dash]
			right := rangePart[dash+1:]
			if strings.ContainsRune(right, '-') || left == "" || right == "" {
				return 0, false, fmt.Errorf("invalid range %q", part)
			}
			var err error
			start, err = parseCronAtom(left, minVal, maxVal, aliases, allowSevenAsZero)
			if err != nil {
				return 0, false, err
			}
			end, err = parseCronAtom(right, minVal, maxVal, aliases, allowSevenAsZero)
			if err != nil {
				return 0, false, err
			}
			// For day-of-week, allow e.g. 5-7 (Fri-Sun) where 7 represents Sunday after 6.
			if allowSevenAsZero && right == "7" && end == 0 && start > 0 {
				for v := start; v <= 7; v += step {
					bit := v
					if bit == 7 {
						bit = 0
					}
					mask |= 1 << uint(bit)
				}
				continue
			}
			if start > end {
				return 0, false, fmt.Errorf("range start %d > end %d in %q", start, end, part)
			}
		} else {
			v, err := parseCronAtom(rangePart, minVal, maxVal, aliases, allowSevenAsZero)
			if err != nil {
				return 0, false, err
			}
			if strings.ContainsRune(part, '/') {
				start, end = v, maxVal
			} else {
				start, end = v, v
			}
		}

		for v := start; v <= end; v += step {
			mask |= 1 << uint(v)
		}
	}
	if mask == 0 {
		return 0, false, fmt.Errorf("field matches no values")
	}
	return mask, false, nil
}

func parseCronAtom(s string, minVal, maxVal int, aliases map[string]int, allowSevenAsZero bool) (int, error) {
	lower := strings.ToLower(strings.TrimSpace(s))
	if aliases != nil {
		if v, ok := aliases[lower]; ok {
			return v, nil
		}
	}
	n, err := strconv.Atoi(lower)
	if err != nil {
		return 0, fmt.Errorf("invalid value %q", s)
	}
	if allowSevenAsZero && n == 7 {
		return 0, nil
	}
	if n < minVal || n > maxVal {
		return 0, fmt.Errorf("value %d out of range [%d..%d]", n, minVal, maxVal)
	}
	return n, nil
}

// Matches reports whether t (truncated to minute granularity) satisfies the schedule.
func (s *CronSchedule) Matches(t time.Time) bool {
	if s == nil {
		return false
	}
	if (s.minutes & (1 << uint(t.Minute()))) == 0 {
		return false
	}
	if (s.hours & (1 << uint(t.Hour()))) == 0 {
		return false
	}
	if (s.months & (1 << uint(t.Month()))) == 0 {
		return false
	}
	domMatch := (s.dom & (1 << uint(t.Day()))) != 0
	dowMatch := (s.dow & (1 << uint(t.Weekday()))) != 0
	if !s.domWildcard && !s.dowWildcard {
		return domMatch || dowMatch
	}
	return domMatch && dowMatch
}

// NextAfter returns the earliest minute strictly after t matching the schedule,
// searching up to 4 years ahead.
func (s *CronSchedule) NextAfter(t time.Time) (time.Time, bool) {
	if s == nil {
		return time.Time{}, false
	}
	cur := t.Truncate(time.Minute).Add(time.Minute)
	limit := cur.AddDate(4, 0, 0)
	for cur.Before(limit) {
		if (s.months & (1 << uint(cur.Month()))) == 0 {
			cur = time.Date(cur.Year(), cur.Month()+1, 1, 0, 0, 0, 0, cur.Location())
			continue
		}
		domMatch := (s.dom & (1 << uint(cur.Day()))) != 0
		dowMatch := (s.dow & (1 << uint(cur.Weekday()))) != 0
		dayOK := (domMatch && dowMatch)
		if !s.domWildcard && !s.dowWildcard {
			dayOK = domMatch || dowMatch
		}
		if !dayOK {
			cur = time.Date(cur.Year(), cur.Month(), cur.Day()+1, 0, 0, 0, 0, cur.Location())
			continue
		}
		if (s.hours & (1 << uint(cur.Hour()))) == 0 {
			cur = cur.Add(time.Hour).Truncate(time.Hour)
			continue
		}
		if (s.minutes & (1 << uint(cur.Minute()))) != 0 {
			return cur, true
		}
		cur = cur.Add(time.Minute)
	}
	return time.Time{}, false
}
