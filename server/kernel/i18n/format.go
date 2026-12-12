package i18n

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata" // Embed IANA timezone database so minimal/scratch containers load zones without /usr/share/zoneinfo.

	"golang.org/x/text/currency"
	"golang.org/x/text/language"
	"golang.org/x/text/message"
	"golang.org/x/text/number"
)

const (
	// CJK date and date-time layouts use Unicode escapes so non-test OSS source files remain ASCII-clean.
	cjkDateLayout          = "2006\u5e741\u67082\u65e5"
	cjkDateTimeClockLayout = "2006\u5e741\u67082\u65e5 15:04"
	cjkDateTimeWrapper     = "%s\uff08%s\uff09"

	enDateLayout          = "Jan 2, 2006"
	enDateTimeClockLayout = "Jan 2, 2006 at 3:04 PM"
	enDateTimeWrapper     = "%s (%s)"
)

var (
	zeroDecimalCurrencies = map[string]struct{}{
		"BIF": {}, "CLP": {}, "DJF": {}, "GNF": {}, "ISK": {}, "JPY": {},
		"KMF": {}, "KRW": {}, "PYG": {}, "RWF": {}, "UGX": {}, "UYI": {},
		"VND": {}, "VUV": {}, "XAF": {}, "XOF": {}, "XPF": {},
	}

	threeDecimalCurrencies = map[string]struct{}{
		"BHD": {}, "IQD": {}, "JOD": {}, "KWD": {}, "LYD": {}, "OMR": {}, "TND": {},
	}
)

// LoadZone parses an IANA timezone name into a *time.Location, falling back to time.UTC when empty or unknown.
func LoadZone(name string) *time.Location {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return time.UTC
	}
	loc, err := time.LoadLocation(trimmed)
	if err != nil {
		return time.UTC
	}
	return loc
}

// FormatMoney formats an integer amount in minor currency units (for example cents or yen) using CLDR locale rules.
func FormatMoney(locale string, minorUnits int64, currencyCode string) string {
	code := strings.ToUpper(strings.TrimSpace(currencyCode))
	exp := currencyExponent(code)
	sign, major := splitMinorUnits(minorUnits, exp)

	printer := message.NewPrinter(parseFormatTag(locale))
	formattedNum := printer.Sprint(number.Decimal(major, number.Scale(exp)))

	cur, err := currency.ParseISO(code)
	if err != nil {
		if code == "" {
			return sign + formattedNum
		}
		return sign + formattedNum + " " + code
	}

	// Format symbol and number separately so user-facing copy renders "$12.00" instead of "$ 12.00".
	sym := printer.Sprint(currency.Symbol(cur))
	return sign + sym + formattedNum
}

// FormatDate formats ts in the given IANA timezone according to locale conventions.
func FormatDate(locale string, ts time.Time, tz string) string {
	local := ts.In(LoadZone(tz))
	return local.Format(dateLayoutFor(locale))
}

// FormatDateTime formats ts with date, clock time, and an explicit UTC offset label in the given IANA timezone.
func FormatDateTime(locale string, ts time.Time, tz string) string {
	local := ts.In(LoadZone(tz))
	clock := local.Format(dateTimeClockLayoutFor(locale))
	return fmt.Sprintf(dateTimeWrapperFor(locale), clock, utcOffsetLabel(local))
}

// FormatNumber formats an integer with CLDR locale-aware grouping separators.
func FormatNumber(locale string, value int64) string {
	return message.NewPrinter(parseFormatTag(locale)).Sprint(number.Decimal(value))
}

func parseFormatTag(locale string) language.Tag {
	trimmed := strings.TrimSpace(locale)
	if trimmed == "" {
		return language.AmericanEnglish
	}
	tag, err := language.Parse(trimmed)
	if err != nil {
		return language.AmericanEnglish
	}
	return tag
}

func isCJKDateLocale(locale string) bool {
	base, _ := parseFormatTag(locale).Base()
	code := base.String()
	return code == "zh" || code == "ja"
}

func dateLayoutFor(locale string) string {
	if isCJKDateLocale(locale) {
		return cjkDateLayout
	}
	return enDateLayout
}

func dateTimeClockLayoutFor(locale string) string {
	if isCJKDateLocale(locale) {
		return cjkDateTimeClockLayout
	}
	return enDateTimeClockLayout
}

func dateTimeWrapperFor(locale string) string {
	if isCJKDateLocale(locale) {
		return cjkDateTimeWrapper
	}
	return enDateTimeWrapper
}

func utcOffsetLabel(ts time.Time) string {
	_, offset := ts.Zone()
	if offset == 0 {
		return "UTC"
	}
	sign := "+"
	if offset < 0 {
		sign = "-"
		offset = -offset
	}
	hours := offset / 3600
	minutes := (offset % 3600) / 60
	if minutes == 0 {
		return fmt.Sprintf("UTC%s%d", sign, hours)
	}
	return fmt.Sprintf("UTC%s%d:%02d", sign, hours, minutes)
}

func currencyExponent(code string) int {
	if _, ok := zeroDecimalCurrencies[code]; ok {
		return 0
	}
	if _, ok := threeDecimalCurrencies[code]; ok {
		return 3
	}
	return 2
}

func splitMinorUnits(minorUnits int64, exp int) (string, float64) {
	sign := ""
	var absVal float64
	if minorUnits < 0 {
		sign = "-"
		if minorUnits == math.MinInt64 {
			absVal = float64(uint64(1) << 63)
		} else {
			absVal = float64(-minorUnits)
		}
	} else {
		absVal = float64(minorUnits)
	}
	return sign, absVal / math.Pow10(exp)
}

func formatMoneyAny(locale string, minorUnits any, currencyCode string) string {
	units, ok := anyToInt64(minorUnits)
	if !ok {
		code := strings.ToUpper(strings.TrimSpace(currencyCode))
		if code == "" {
			return fmt.Sprint(minorUnits)
		}
		return fmt.Sprintf("%v %s", minorUnits, code)
	}
	return FormatMoney(locale, units, currencyCode)
}

func formatNumberAny(locale string, value any) string {
	if n, ok := anyToInt64(value); ok {
		return FormatNumber(locale, n)
	}
	if f, ok := anyToFloat64(value); ok {
		return message.NewPrinter(parseFormatTag(locale)).Sprint(number.Decimal(f))
	}
	return fmt.Sprint(value)
}

func formatDateAny(locale string, value any, tz string) string {
	ts, dateOnly, ok := anyToTime(value)
	if !ok {
		return fmt.Sprint(value)
	}
	if dateOnly {
		return ts.Format(dateLayoutFor(locale))
	}
	return FormatDate(locale, ts, tz)
}

func formatDateTimeAny(locale string, value any, tz string) string {
	ts, dateOnly, ok := anyToTime(value)
	if !ok {
		return fmt.Sprint(value)
	}
	if dateOnly {
		return ts.Format(dateLayoutFor(locale))
	}
	return FormatDateTime(locale, ts, tz)
}

func anyToInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case int64:
		return n, true
	case int:
		return int64(n), true
	case int32:
		return int64(n), true
	case int16:
		return int64(n), true
	case int8:
		return int64(n), true
	case float64:
		return floatToWholeInt64(n)
	case float32:
		return floatToWholeInt64(float64(n))
	case string:
		parsed, err := strconv.ParseInt(strings.TrimSpace(n), 10, 64)
		return parsed, err == nil
	default:
		return 0, false
	}
}

func floatToWholeInt64(f float64) (int64, bool) {
	if math.IsNaN(f) || math.IsInf(f, 0) || f != math.Trunc(f) {
		return 0, false
	}
	return int64(f), true
}

func anyToFloat64(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case string:
		parsed, err := strconv.ParseFloat(strings.TrimSpace(n), 64)
		return parsed, err == nil
	default:
		return 0, false
	}
}

func anyToTime(v any) (time.Time, bool, bool) {
	switch x := v.(type) {
	case time.Time:
		return x, false, true
	case string:
		trimmed := strings.TrimSpace(x)
		if trimmed == "" {
			return time.Time{}, false, false
		}
		for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
			if parsed, err := time.Parse(layout, trimmed); err == nil {
				return parsed, false, true
			}
		}
		if parsed, err := time.Parse(time.DateOnly, trimmed); err == nil {
			return parsed, true, true
		}
		return time.Time{}, false, false
	default:
		return time.Time{}, false, false
	}
}
