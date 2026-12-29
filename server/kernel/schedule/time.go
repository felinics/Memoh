// Package schedule models dynamic, tenant-owned timers independently of the queue.
package schedule

import (
	"errors"
	"io/fs"
	"regexp"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata" // Minimal worker images may not contain the IANA database.
)

var (
	// ErrScheduleTrigger indicates an invalid or unsatisfiable time rule.
	ErrScheduleTrigger = errors.New("invalid schedule trigger")
	// time.Parse accepts out-of-range offsets and silently truncates long fractions.
	scheduleInstant = regexp.MustCompile(`^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(\.\d{1,9})?(Z|[+-]([01]\d|2[0-3]):[0-5]\d)$`)
)

// Trigger selects exactly one of an absolute timestamp, a delay or a zoned cron.
type Trigger struct {
	// At is a future RFC 3339 timestamp with an explicit offset.
	At string
	// DelaySeconds is a positive delay from the registration clock.
	DelaySeconds *int64
	// Cron contains CRON_TZ=<zone> followed by five calendar fields.
	Cron string
}

// ScheduleTime keeps the original one-shot instant or a zoned rule. TriggerAt
// is the next eligible instant, absent while paused, never the rule itself.
type ScheduleTime struct {
	// At retains the original one-shot time, including during pauses.
	At time.Time `json:",omitzero"`
	// Cron is the canonical recurring rule, empty for a one-shot.
	Cron string `json:",omitzero"`
	// TriggerAt is the next eligible instant or zero while paused.
	TriggerAt time.Time `json:",omitzero"`
}

type cronField uint64

type cronBounds struct {
	min, max int
	names    string
}

// Change preserves an overdue occurrence unless the caller replaces the rule
// or explicitly resumes a paused timer.
func (s ScheduleTime) Change(now time.Time, trigger *Trigger, enabled *bool) (ScheduleTime, error) {
	active := !s.TriggerAt.IsZero()
	if enabled != nil {
		active = *enabled
	}
	var err error
	if trigger != nil {
		s, err = trigger.Resolve(now)
	} else if s.TriggerAt.IsZero() && active {
		s, err = s.Resume(now)
	}
	if !active {
		s.TriggerAt = time.Time{}
	}
	return s, err
}

// Resolve converts a trigger once, using the database clock.
func (t Trigger) Resolve(now time.Time) (ScheduleTime, error) {
	var at time.Time
	switch {
	case t.Cron != "" && t.At == "" && t.DelaySeconds == nil:
		return nextCron(t.Cron, now)
	case t.At != "" && t.Cron == "" && t.DelaySeconds == nil:
		if !scheduleInstant.MatchString(t.At) {
			return ScheduleTime{}, ErrScheduleTrigger
		}
		instant, err := time.Parse(time.RFC3339Nano, t.At)
		if err != nil {
			return ScheduleTime{}, ErrScheduleTrigger
		}
		at = instant.UTC()
	case t.DelaySeconds != nil && t.Cron == "" && t.At == "":
		delay := *t.DelaySeconds
		if delay <= 0 || delay >= time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC).Unix()-now.Unix() {
			return ScheduleTime{}, ErrScheduleTrigger
		}
		at = time.Unix(now.Unix()+delay, int64(now.Nanosecond())).UTC()
	default:
		return ScheduleTime{}, ErrScheduleTrigger
	}
	return oneShot(at, now)
}

func oneShot(at, now time.Time) (ScheduleTime, error) {
	if !at.After(now) {
		return ScheduleTime{}, ErrScheduleTrigger
	}
	// PostgreSQL stores microseconds. Never truncate a future trigger into the past.
	if at.Nanosecond()%1000 != 0 {
		at = at.Truncate(time.Microsecond).Add(time.Microsecond)
	}
	if at.Year() > 9999 {
		return ScheduleTime{}, ErrScheduleTrigger
	}
	return ScheduleTime{At: at, TriggerAt: at}, nil
}

// Resume skips suspended cron occurrences and makes overdue one-shots eligible now.
func (s ScheduleTime) Resume(now time.Time) (ScheduleTime, error) {
	if s.Cron != "" {
		return nextCron(s.Cron, now)
	}
	s.TriggerAt = s.At
	if s.At.Before(now) {
		s.TriggerAt = now.UTC()
	}
	return s, nil
}

func (f cronField) has(n int) bool { return f&(1<<n) != 0 }

func (b cronBounds) atom(s string) (int, bool) {
	if len(s) == 3 {
		for i := 0; i < len(b.names); i += 3 {
			if strings.EqualFold(s, b.names[i:i+3]) {
				return b.min + i/3, true
			}
		}
	}
	n, err := strconv.ParseUint(s, 10, 8)
	return int(n), err == nil && int(n) >= b.min && int(n) <= b.max
}

func (b cronBounds) span(base string, stepped bool) (int, int, bool) {
	if base == "*" {
		return b.min, b.max, true
	}
	left, right, ranged := strings.Cut(base, "-")
	first, ok := b.atom(left)
	if !ok {
		return 0, 0, false
	}
	if ranged {
		last, valid := b.atom(right)
		return first, last, valid && last >= first
	}
	// A step on a single atom spans from the atom to the field's upper bound.
	if stepped {
		return first, b.max, true
	}
	return first, first, true
}

func (b cronBounds) parse(raw string) (cronField, error) {
	var field cronField
	for part := range strings.SplitSeq(raw, ",") {
		base, by, stepped := strings.Cut(part, "/")
		step := 1
		if stepped {
			n, err := strconv.ParseUint(by, 10, 31)
			if err != nil || n == 0 {
				return 0, ErrScheduleTrigger
			}
			step = int(n)
		}
		first, last, ok := b.span(base, stepped)
		if !ok {
			return 0, ErrScheduleTrigger
		}
		for i := first; i <= last; i += min(step, b.max+1) {
			field |= 1 << i
		}
	}
	return field, nil
}

func cronLocation(field string) (*time.Location, error) {
	zone, ok := strings.CutPrefix(field, "CRON_TZ=")
	if !ok || !fs.ValidPath(zone) || strings.ContainsAny(zone, "\\\x00") ||
		zone == "Local" || zone == "localtime" || zone == "Factory" || zone == "posixrules" ||
		strings.HasPrefix(zone, "posix/") || strings.HasPrefix(zone, "right/") {
		return nil, ErrScheduleTrigger
	}
	return time.LoadLocation(zone)
}

func nextCron(expr string, after time.Time) (ScheduleTime, error) {
	fields := strings.Fields(expr)
	if len(fields) != 6 {
		return ScheduleTime{}, ErrScheduleTrigger
	}
	loc, err := cronLocation(fields[0])
	if err != nil {
		return ScheduleTime{}, ErrScheduleTrigger
	}
	var masks [5]cronField
	for i, bounds := range [...]cronBounds{
		{0, 59, ""}, {0, 23, ""}, {1, 31, ""}, {1, 12, "JANFEBMARAPRMAYJUNJULAUGSEPOCTNOVDEC"}, {0, 7, "SUNMONTUEWEDTHUFRISAT"},
	} {
		masks[i], err = bounds.parse(fields[i+1])
		if err != nil {
			return ScheduleTime{}, err
		}
	}
	andDays := strings.HasPrefix(fields[3], "*") || strings.HasPrefix(fields[5], "*")
	// Weekday and date constraints can intersect more than a decade apart.
	// A full Gregorian cycle covers all leap-year and weekday combinations.
	lastYear := min(after.In(loc).Year()+400, 9999)
	// Walk forward on the instant timeline. Never skip past an offset transition:
	// a repeated wall minute is eligible twice, and a missing minute never exists.
	for t := after.In(loc).Add(time.Second - time.Duration(after.Nanosecond())); t.Year() <= lastYear; {
		advance := cronAdvance(t, masks, andDays)
		if advance == 0 {
			if t.UTC().Year() > 9999 {
				break
			}
			return ScheduleTime{Cron: strings.Join(fields, " "), TriggerAt: t.UTC()}, nil
		}
		next := t.Add(time.Duration(advance) * time.Second)
		if _, end := t.ZoneBounds(); end.After(t) && end.Before(next) {
			next = end
		}
		t = next
	}
	return ScheduleTime{}, ErrScheduleTrigger
}

func cronAdvance(t time.Time, masks [5]cronField, andDays bool) int {
	dom := masks[2].has(t.Day())
	dow := masks[4].has(int(t.Weekday())) || t.Weekday() == time.Sunday && masks[4].has(7)
	day := dom || dow
	if andDays {
		day = dom && dow
	}
	switch {
	case !masks[3].has(int(t.Month())):
		// Compute wall seconds only; the caller clips this jump at the next zone change.
		last := time.Date(t.Year(), t.Month()+1, 0, 0, 0, 0, 0, time.UTC).Day()
		return ((last-t.Day()+1)*24-t.Hour())*3600 - t.Minute()*60 - t.Second()
	case !day:
		return (24-t.Hour())*3600 - t.Minute()*60 - t.Second()
	case !masks[1].has(t.Hour()):
		return (60-t.Minute())*60 - t.Second()
	case !masks[0].has(t.Minute()) || t.Second() != 0:
		return 60 - t.Second()
	default:
		return 0
	}
}
