// Package timewindow provides bounded time-series window resolution, zero-value bucket filling,
// and a generic TTL + singleflight read cache shared across query-side services.
package timewindow

import (
	"strconv"
	"strings"
	"time"

	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

const (
	// Last1h aggregates a rolling 1-hour window into 1-minute buckets.
	Last1h Window = "1h"
	// Last24h aggregates a rolling 24-hour window into hourly buckets.
	Last24h Window = "24h"
	// Last7d aggregates a rolling 7-day window into timezone-aligned calendar-day buckets.
	Last7d Window = "7d"
	// Last30d aggregates a rolling 30-day window into timezone-aligned calendar-day buckets.
	Last30d Window = "30d"

	// UnitMinute identifies per-minute SQL date_trunc aggregation buckets.
	UnitMinute = "minute"
	// UnitHour identifies hourly SQL date_trunc aggregation buckets.
	UnitHour = "hour"
	// UnitDay identifies calendar-day SQL date_trunc aggregation buckets.
	UnitDay = "day"

	// MinTZOffsetMin is the minimum allowed fixed UTC offset in minutes (UTC-12:00).
	MinTZOffsetMin int32 = -720
	// MaxTZOffsetMin is the maximum allowed fixed UTC offset in minutes (UTC+14:00).
	MaxTZOffsetMin int32 = 840

	// DefaultQueryTimeout is the canonical bounded statement timeout for read-only time-series queries.
	DefaultQueryTimeout = 3 * time.Second

	// MinCustomDuration is the minimum allowed duration for an explicit custom [from, to) range.
	MinCustomDuration = time.Minute
	// MaxCustomDuration is the maximum allowed duration for an explicit custom [from, to) range (90 days).
	MaxCustomDuration = 90 * hoursPerDay * time.Hour

	// CodeInvalidInput is the canonical apperr code returned when window, bounds, or tz_offset_min is invalid.
	CodeInvalidInput = "timewindow.invalid_input"

	buckets1h               = 60
	buckets24h              = 24
	buckets7d               = 7
	buckets30d              = 30
	hoursPerDay             = 24
	customMinuteMaxDuration = 2 * time.Hour
	customHourMaxDuration   = 72 * time.Hour
	paramMin                = "min"
	paramMax                = "max"
)

// Window selects one of the fixed bounded aggregation windows for time-series queries.
type Window string

// Range describes the validated half-open UTC boundaries [Start, End) and bucket geometry
// for a fixed-offset time-series aggregation query.
type Range struct {
	// Window is the normalized bounded aggregation window.
	Window Window
	// TZOffsetMin is the caller's fixed UTC offset in minutes within [MinTZOffsetMin, MaxTZOffsetMin].
	TZOffsetMin int32
	// Unit is the SQL date_trunc granularity ("minute", "hour", or "day").
	Unit string
	// Start is the inclusive UTC start instant of the earliest bucket.
	Start time.Time
	// End is the exclusive UTC end instant immediately following the final bucket.
	End time.Time
	// IncompleteAfter is the UTC start instant of the final in-progress bucket.
	IncompleteAfter time.Time
	// Step is the uniform duration between consecutive bucket start instants.
	Step time.Duration
	// BucketCount is the exact number of buckets in [Start, End).
	BucketCount int
}

type windowSpec struct {
	window Window
	unit   string
	step   time.Duration
	count  int
}

// Resolve validates window and tzOffsetMin and computes DST-safe fixed-offset UTC bucket boundaries.
func Resolve(window Window, tzOffsetMin int32, now time.Time) (Range, error) {
	v := apperr.NewValidator(CodeInvalidInput, "invalid time window parameters")
	spec := resolveWindowSpec(window, v)
	validateTZOffset(tzOffsetMin, v)
	if err := v.Err(); err != nil {
		return Range{}, err
	}
	return buildRange(spec, tzOffsetMin, now), nil
}

// ResolveBounds resolves either a preset rolling window (when both from and to are nil) or an explicit
// bounded [from, to) UTC interval (between MinCustomDuration and MaxCustomDuration) with automatic
// bucket granularity aligned to tzOffsetMin.
func ResolveBounds(window Window, from, to *time.Time, tzOffsetMin int32, now time.Time) (Range, error) {
	if from == nil && to == nil {
		return Resolve(window, tzOffsetMin, now)
	}
	v := apperr.NewValidator(CodeInvalidInput, "invalid time window parameters")
	validateTZOffset(tzOffsetMin, v)
	fromUTC, toUTC, ok := validateCustomBounds(from, to, v)
	if err := v.Err(); err != nil || !ok {
		return Range{}, err
	}
	return buildCustomRange(fromUTC, toUTC, tzOffsetMin, now), nil
}

// IsCustom reports whether the range was resolved from explicit [from, to) timestamps rather than a preset window.
func (r Range) IsCustom() bool {
	return r.Window == ""
}

// BucketStarts returns all UTC bucket start instants in ascending chronological order.
func (r Range) BucketStarts() []time.Time {
	if r.BucketCount <= 0 || r.Step <= 0 {
		return nil
	}
	out := make([]time.Time, r.BucketCount)
	start := r.Start.UTC()
	for i := range r.BucketCount {
		out[i] = start.Add(time.Duration(i) * r.Step).UTC()
	}
	return out
}

// FillBuckets aligns sparse query rows to every bucket in rng, inserting zero(bucketStart)
// for missing buckets and preserving ascending chronological order.
func FillBuckets[T any](rng Range, rows []T, bucketAt func(T) time.Time, zero func(time.Time) T) []T {
	starts := rng.BucketStarts()
	if len(starts) == 0 {
		return nil
	}
	byUnix := make(map[int64]T, len(rows))
	for _, row := range rows {
		byUnix[bucketAt(row).UTC().Unix()] = row
	}
	out := make([]T, len(starts))
	for i, ts := range starts {
		if row, ok := byUnix[ts.Unix()]; ok {
			out[i] = row
			continue
		}
		out[i] = zero(ts)
	}
	return out
}

func resolveWindowSpec(raw Window, v *apperr.Validator) windowSpec {
	normalized := Window(strings.ToLower(strings.TrimSpace(string(raw))))
	switch normalized {
	case "":
		v.Add("window", apperr.ViolationRequired, "window must be LAST_1H, LAST_24H, LAST_7D, or LAST_30D")
	case Last1h:
		return windowSpec{window: normalized, unit: UnitMinute, step: time.Minute, count: buckets1h}
	case Last24h:
		return windowSpec{window: normalized, unit: UnitHour, step: time.Hour, count: buckets24h}
	case Last7d:
		return windowSpec{window: normalized, unit: UnitDay, step: hoursPerDay * time.Hour, count: buckets7d}
	case Last30d:
		return windowSpec{window: normalized, unit: UnitDay, step: hoursPerDay * time.Hour, count: buckets30d}
	default:
		v.Add("window", apperr.ViolationInvalidEnum, "window must be LAST_1H, LAST_24H, LAST_7D, or LAST_30D")
	}
	return windowSpec{}
}

func buildRange(spec windowSpec, tzOffsetMin int32, now time.Time) Range {
	incompleteAfter := floorBucket(now, spec.unit, tzOffsetMin)
	start := incompleteAfter.Add(-time.Duration(spec.count-1) * spec.step).UTC()
	end := incompleteAfter.Add(spec.step).UTC()

	return Range{
		Window:          spec.window,
		TZOffsetMin:     tzOffsetMin,
		Unit:            spec.unit,
		Start:           start,
		End:             end,
		IncompleteAfter: incompleteAfter,
		Step:            spec.step,
		BucketCount:     spec.count,
	}
}

func validateTZOffset(tzOffsetMin int32, v *apperr.Validator) {
	if tzOffsetMin < MinTZOffsetMin || tzOffsetMin > MaxTZOffsetMin {
		v.AddWithParams(
			"tz_offset_min",
			apperr.ViolationOutOfRange,
			"tz_offset_min must be between -720 and 840",
			map[string]string{
				paramMin: strconv.Itoa(int(MinTZOffsetMin)),
				paramMax: strconv.Itoa(int(MaxTZOffsetMin)),
			},
		)
	}
}

func validateCustomBounds(from, to *time.Time, v *apperr.Validator) (time.Time, time.Time, bool) {
	if from == nil || from.IsZero() {
		v.Add("from", apperr.ViolationRequired, "from is required when to is provided")
	}
	if to == nil || to.IsZero() {
		v.Add("to", apperr.ViolationRequired, "to is required when from is provided")
	}
	if from == nil || to == nil || from.IsZero() || to.IsZero() {
		return time.Time{}, time.Time{}, false
	}
	fromUTC, toUTC := from.UTC(), to.UTC()
	if !toUTC.After(fromUTC) {
		v.Add("to", apperr.ViolationOutOfRange, "to must be after from")
		return time.Time{}, time.Time{}, false
	}
	dur := toUTC.Sub(fromUTC)
	if dur < MinCustomDuration {
		v.Add("to", apperr.ViolationOutOfRange, "custom time range must be at least 1 minute")
		return time.Time{}, time.Time{}, false
	}
	if dur > MaxCustomDuration {
		v.Add("to", apperr.ViolationOutOfRange, "custom time range must not exceed 90 days")
		return time.Time{}, time.Time{}, false
	}
	return fromUTC, toUTC, true
}

func buildCustomRange(fromUTC, toUTC time.Time, tzOffsetMin int32, now time.Time) Range {
	unit, step := selectCustomGranularity(toUTC.Sub(fromUTC))
	start := floorBucket(fromUTC, unit, tzOffsetMin)
	lastBucket := floorBucket(toUTC.Add(-time.Nanosecond), unit, tzOffsetMin)
	end := lastBucket.Add(step).UTC()
	count := int(end.Sub(start) / step)
	incompleteAfter := clampTime(floorBucket(now, unit, tzOffsetMin), start, end)

	return Range{
		TZOffsetMin:     tzOffsetMin,
		Unit:            unit,
		Start:           start,
		End:             end,
		IncompleteAfter: incompleteAfter,
		Step:            step,
		BucketCount:     count,
	}
}

func selectCustomGranularity(dur time.Duration) (string, time.Duration) {
	switch {
	case dur <= customMinuteMaxDuration:
		return UnitMinute, time.Minute
	case dur <= customHourMaxDuration:
		return UnitHour, time.Hour
	default:
		return UnitDay, hoursPerDay * time.Hour
	}
}

func floorBucket(t time.Time, unit string, tzOffsetMin int32) time.Time {
	offset := time.Duration(tzOffsetMin) * time.Minute
	local := t.UTC().Add(offset)
	var truncated time.Time
	switch unit {
	case UnitMinute:
		truncated = time.Date(local.Year(), local.Month(), local.Day(), local.Hour(), local.Minute(), 0, 0, time.UTC)
	case UnitHour:
		truncated = time.Date(local.Year(), local.Month(), local.Day(), local.Hour(), 0, 0, 0, time.UTC)
	default:
		truncated = time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, time.UTC)
	}
	return truncated.Add(-offset).UTC()
}

func clampTime(v, minVal, maxVal time.Time) time.Time {
	if v.Before(minVal) {
		return minVal
	}
	if v.After(maxVal) {
		return maxVal
	}
	return v
}
