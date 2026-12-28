package detectemit

import (
	"cmp"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/VersusControl/versus-incident/pkg/core"
)

// MeasurementText says in a sentence what a metric or trace detector measured:
// the value, its usual level, how far apart they are, and for how many checks
// in a row. name is what was measured; the unit is the one the samples state,
// or else the one its golden signal has.
func MeasurementText(signalKind, name string, samples []core.Signal, value, usual float64, checks int) string {
	scale, unit := displayUnit(signalKind, samples)
	if scale == 100 && unit == "%" && !isRatio(cmp.Or(signalName(samples), name), value, usual) {
		scale, unit = 1, ""
	}
	value, usual = value*scale, usual*scale
	v, u := numbers(value, usual)
	how := compared(value, usual, comparisonWords{times: "as high", more: "higher", less: "lower", percent: unit == "%"})
	return fmt.Sprintf("Measured %s at %s, usually %s%s, %s.", name, withUnit(value, v, unit), withUnit(usual, u, unit), how, InChecks(checks))
}

// isRatio reports whether a value about errors is a share of all requests, by
// the words of its name and by both levels being between none and all of them.
// A number of errors, or how many come in a second, is not one.
func isRatio(name string, value, usual float64) bool {
	words := nameWords(name)
	for i, word := range words {
		switch word {
		case "count", "counts", "counter", "total", "totals", "number", "num", "sum", "rps", "qps":
			return false
		case "per":
			if i+1 < len(words) && slices.Contains([]string{"s", "sec", "second", "m", "min", "minute", "h", "hour", "day", "interval", "check"}, words[i+1]) {
				return false
			}
		}
	}
	return !(value > 1) && !(usual > 1)
}

// nameWords is the words of a signal's name in lower case: http_errors_total
// and httpErrorsTotal have the same.
func nameWords(name string) []string {
	var spaced strings.Builder
	last := ' '
	for _, c := range name {
		if unicode.IsUpper(c) && unicode.IsLower(last) {
			spaced.WriteByte(' ')
		}
		spaced.WriteRune(unicode.ToLower(c))
		last = c
	}
	return strings.FieldsFunc(spaced.String(), func(c rune) bool { return !unicode.IsLetter(c) && !unicode.IsDigit(c) })
}

func signalName(samples []core.Signal) string {
	for _, s := range samples {
		if name, ok := s.Fields[core.FieldSignal].(string); ok {
			return name
		}
	}
	return ""
}

// withUnit is a level with its unit. The unit is left out where there is no
// number, and in the singular after 1.
func withUnit(level float64, number, unit string) string {
	switch {
	case !finite(level):
		return number
	case number == "1" && unit == " requests a second":
		return number + " request a second"
	}
	return number + unit
}

func finite(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) }

// RateText says how often something was seen, for example "6 times a second,
// usually 0.4 times a second (15 times as often)". usualWord goes before the
// usual level and usualWhen after it; both levels are counts in one period.
func RateText(value, usual float64, period, usualWord, usualWhen string) string {
	if !finite(value) {
		return "an unknown number of times " + period
	}
	if !finite(usual) {
		return fmt.Sprintf("%s %s", timesText(number(value, 3)), period)
	}
	v, u := numbers(value, usual)
	if usualWhen != "" {
		usualWhen = " " + usualWhen
	}
	if usual <= 0 {
		return fmt.Sprintf("%s %s, usually not at all%s", timesText(v), period, usualWhen)
	}
	return fmt.Sprintf("%s %s, %s %s %s%s%s", timesText(v), period, usualWord, timesText(u), period, usualWhen,
		compared(value, usual, comparisonWords{times: "as often", more: "more often", less: "less often"}))
}

// InChecks says for how many checks in a row something held.
func InChecks(checks int) string {
	if checks <= 1 {
		return "in the last check"
	}
	return fmt.Sprintf("in %d checks in a row", checks)
}

// Times is a count in words: "once", "1,200 times".
func Times(n int) string { return timesText(decimal(float64(n), 0)) }

func timesText(number string) string {
	if number == "1" {
		return "once"
	}
	return number + " times"
}

type comparisonWords struct {
	times, more, less string
	// percent is set for values that are percentages themselves, where "20%
	// higher" could mean two things.
	percent bool
}

// compared is " (15 times as often)" or the like, and "" when there is no
// usual level to compare with or no difference worth a number.
func compared(value, usual float64, w comparisonWords) string {
	if usual <= 0 || value < 0 || !finite(value) || !finite(usual) {
		return ""
	}
	ratio := value / usual
	switch {
	case ratio > 1000:
		return fmt.Sprintf(" (more than 1,000 times %s)", w.times)
	case ratio >= 1.95:
		digits := 0
		if ratio < 10 {
			digits = 1
		}
		return fmt.Sprintf(" (%s times %s)", decimal(ratio, digits), w.times)
	}
	direction := w.more
	if ratio < 1 {
		direction = w.less
	}
	if w.percent {
		switch points := number(math.Abs(value-usual), 3); points {
		case "0", almostZero:
			return ""
		case "1":
			return fmt.Sprintf(" (1 percentage point %s)", direction)
		default:
			return fmt.Sprintf(" (%s percentage points %s)", points, direction)
		}
	}
	percent := math.Round(math.Abs(ratio-1) * 100)
	if percent == 0 {
		return ""
	}
	return fmt.Sprintf(" (%.0f%% %s)", percent, direction)
}

// numbers writes two values with three digits each, or with more when that
// would show different values as the same number.
func numbers(a, b float64) (string, string) {
	for digits := 3; ; digits++ {
		x, y := number(a, digits), number(b, digits)
		if x != y || a == b || digits == 8 {
			return x, y
		}
	}
}

// almostZero is written for a value too small for number.
const almostZero = "almost 0"

// number writes v with at least the given significant digits, never dropping
// digits before the decimal point.
func number(v float64, digits int) string {
	switch {
	case v == 0:
		return "0"
	case math.IsNaN(v):
		return "an unknown value"
	case math.IsInf(v, 1):
		return "an endlessly high value"
	case math.IsInf(v, -1):
		return "an endlessly low value"
	}
	text := decimal(v, min(max(digits-1-int(math.Floor(math.Log10(math.Abs(v)))), 0), 12))
	if text == "0" {
		return almostZero
	}
	return text
}

// decimal writes v with up to places decimals and separated thousands.
func decimal(v float64, places int) string {
	text := strconv.FormatFloat(v, 'f', places, 64)
	whole, fraction, _ := strings.Cut(text, ".")
	fraction = strings.TrimRight(fraction, "0")
	sign := ""
	if strings.HasPrefix(whole, "-") {
		sign, whole = "-", whole[1:]
	}
	for i := len(whole) - 3; i > 0; i -= 3 {
		whole = whole[:i] + "," + whole[i:]
	}
	if fraction != "" {
		whole += "." + fraction
	}
	if whole == "0" {
		return whole
	}
	return sign + whole
}
