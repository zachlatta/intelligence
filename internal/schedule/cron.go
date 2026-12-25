package schedule

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Cron is a standard five-field cron expression: minute, hour, day of month, month, day of week.
// Each field takes *, a number or name, a range a-b, a list a,b, and a step */n or a-b/n (a/n is
// a to the field's end). Day of week is 0-7 (0 and 7 are Sunday) or SUN-SAT; month is 1-12 or
// JAN-DEC. When both day fields are restricted, a day matching either one fires (Vixie cron).
// @yearly, @annually, @monthly, @weekly, @daily, @midnight and @hourly stand for their usual
// expressions.
//
// The database has a copy of these rules and of Next, to list the slots that did not run:
// workflow_schedule_cron_field and workflow_schedule_cadence_slots, from the migration
// 20261225T1615_workflow_schedule_slots.sql. Change both together, theirs in a new migration;
// TestTheDatabaseFindsTheSchedulersSlots compares them.
type Cron struct {
	minute, hour, dom, month, dow uint64 // bit n set: value n matches
	domStar, dowStar              bool   // the field was written starting with *
}

var cronMacros = map[string]string{
	"@yearly": "0 0 1 1 *", "@annually": "0 0 1 1 *", "@monthly": "0 0 1 * *", "@weekly": "0 0 * * 0",
	"@daily": "0 0 * * *", "@midnight": "0 0 * * *", "@hourly": "0 * * * *",
}

var monthNames = map[string]int{"jan": 1, "feb": 2, "mar": 3, "apr": 4, "may": 5, "jun": 6, "jul": 7, "aug": 8, "sep": 9, "oct": 10, "nov": 11, "dec": 12}
var dayNames = map[string]int{"sun": 0, "mon": 1, "tue": 2, "wed": 3, "thu": 4, "fri": 5, "sat": 6}

// cronSearchDays bounds Next's search: long enough for a leap day (eight years apart at most).
const cronSearchDays = 366 * 9

// ParseCron parses expr, refusing one that is malformed or can never fire.
func ParseCron(expr string) (Cron, error) {
	expr = strings.TrimSpace(expr)
	if m, ok := cronMacros[strings.ToLower(expr)]; ok {
		expr = m
	} else if strings.HasPrefix(expr, "@") {
		return Cron{}, fmt.Errorf("cron %q: unknown macro (want @hourly, @daily, @weekly, @monthly or @yearly)", expr)
	}
	f := strings.Fields(expr)
	if len(f) != 5 {
		return Cron{}, fmt.Errorf("cron %q: want five fields (minute hour day-of-month month day-of-week)", expr)
	}
	var c Cron
	var err error
	fields := []struct {
		name     string
		lo, hi   int
		names    map[string]int
		bits     *uint64
		star     *bool
		sunday7  bool
		expr     string
		position int
	}{
		{"minute", 0, 59, nil, &c.minute, nil, false, f[0], 0},
		{"hour", 0, 23, nil, &c.hour, nil, false, f[1], 1},
		{"day of month", 1, 31, nil, &c.dom, &c.domStar, false, f[2], 2},
		{"month", 1, 12, monthNames, &c.month, nil, false, f[3], 3},
		{"day of week", 0, 7, dayNames, &c.dow, &c.dowStar, true, f[4], 4},
	}
	for _, fd := range fields {
		*fd.bits, err = parseCronField(fd.expr, fd.lo, fd.hi, fd.names)
		if err != nil {
			return Cron{}, fmt.Errorf("cron %q: %s: %w", expr, fd.name, err)
		}
		if fd.star != nil {
			*fd.star = strings.HasPrefix(fd.expr, "*")
		}
		if fd.sunday7 && *fd.bits&(1<<7) != 0 {
			*fd.bits = *fd.bits&^(1<<7) | 1
		}
	}
	if _, ok := c.Next(time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC), time.UTC); !ok {
		return Cron{}, fmt.Errorf("cron %q never fires", expr)
	}
	return c, nil
}

func parseCronField(s string, lo, hi int, names map[string]int) (uint64, error) {
	var bits uint64
	for part := range strings.SplitSeq(s, ",") {
		if part == "" {
			return 0, errors.New("empty list item")
		}
		base, stepText, hasStep := strings.Cut(part, "/")
		step := 1
		if hasStep {
			n, err := strconv.Atoi(stepText)
			if err != nil || n < 1 {
				return 0, fmt.Errorf("step %q: want a positive number", stepText)
			}
			step = n
		}
		var a, b int
		switch {
		case base == "*":
			a, b = lo, hi
		case strings.Contains(base, "-"):
			x, y, _ := strings.Cut(base, "-")
			var err error
			if a, err = cronValue(x, lo, hi, names); err != nil {
				return 0, err
			}
			if b, err = cronValue(y, lo, hi, names); err != nil {
				return 0, err
			}
			if a > b {
				return 0, fmt.Errorf("range %q runs backwards", base)
			}
		default:
			v, err := cronValue(base, lo, hi, names)
			if err != nil {
				return 0, err
			}
			a, b = v, v
			if hasStep {
				b = hi
			}
		}
		for v := a; v <= b; v += step {
			bits |= 1 << v
		}
	}
	return bits, nil
}

func cronValue(s string, lo, hi int, names map[string]int) (int, error) {
	if v, ok := names[strings.ToLower(s)]; ok {
		return v, nil
	}
	v, err := strconv.Atoi(s)
	if err != nil {
		return 0, fmt.Errorf("%q is not a number", s)
	}
	if v < lo || v > hi {
		return 0, fmt.Errorf("%d is out of range %d-%d", v, lo, hi)
	}
	return v, nil
}

func (c Cron) dayMatches(day int, wd time.Weekday) bool {
	dom := c.dom&(1<<day) != 0
	dow := c.dow&(1<<int(wd)) != 0
	if !c.domStar && !c.dowStar {
		return dom || dow
	}
	return dom && dow
}

// Next is the first slot strictly after after, in loc's wall clock, and whether there is one.
// A wall time that does not exist on a day (clocks jump forward over it) fires at the instant
// it normalizes to, just after the jump; one that happens twice fires once, at its first.
func (c Cron) Next(after time.Time, loc *time.Location) (time.Time, bool) {
	if loc == nil {
		loc = time.UTC
	}
	start := after.In(loc)
	y, m, d := start.Date()
	for i := range cronSearchDays {
		// Noon always exists, so the date is right even where a jump skips midnight.
		day := time.Date(y, m, d+i, 12, 0, 0, 0, loc)
		dy, dm, dd := day.Date()
		if c.month&(1<<int(dm)) == 0 || !c.dayMatches(dd, day.Weekday()) {
			continue
		}
		// The earliest of the day's slots after after: a normalized slot (02:30 → 03:30 EDT) can
		// come after a later wall time's, so the day's slots are compared, not taken in order.
		var best time.Time
		for h := range 24 {
			if c.hour&(1<<h) == 0 {
				continue
			}
			for mi := range 60 {
				if c.minute&(1<<mi) == 0 {
					continue
				}
				cand := time.Date(dy, dm, dd, h, mi, 0, 0, loc)
				if ch, cm := cand.Hour(), cand.Minute(); ch != h || cm != mi {
					// In a jump's gap Go picks an instant with another wall time; move it by
					// the difference, to the same wall time on the far side of the jump.
					want := time.Date(dy, dm, dd, h, mi, 0, 0, time.UTC)
					cy, cmo, cd := cand.Date()
					got := time.Date(cy, cmo, cd, ch, cm, 0, 0, time.UTC)
					cand = cand.Add(want.Sub(got))
				}
				if cand.After(after) && (best.IsZero() || cand.Before(best)) {
					best = cand
				}
			}
		}
		if !best.IsZero() {
			return best, true
		}
	}
	return time.Time{}, false
}
