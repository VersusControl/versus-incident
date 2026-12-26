package agent

import (
	"fmt"
	"strings"
	"time"

	"github.com/VersusControl/versus-incident/pkg/agent/detectemit"
	"github.com/VersusControl/versus-incident/pkg/config"
	"github.com/VersusControl/versus-incident/pkg/stats"
)

// spike.go — the log volume-spike detector.
//
// A known log pattern is re-flagged as a spike when its per-second match RATE
// jumps well above the learned normal. The bar is a z-score — how many standard
// deviations above the baseline this tick sits — so it self-scales to each
// pattern's own volatility: a +1000 burst on a chatty, high-volume pattern
// trips even though its mean is large, which the old volume-blind
// mean × multiplier ratio could not. An absolute ceiling is a deterministic
// safety net that always surfaces a tick past a hard count, even during warmup.
//
// All inputs are the numbers the fold already tracks (rate, mean, std) so a
// verdict is fully reconstructable from stored state — deterministic and
// auditable, no LLM in the decision.

// logMinBucketSamples is how many observations a seasonal bucket needs before
// the detector scores against it directly (below it, it falls back to the
// global baseline). Mirrors the enterprise brain's bucket-confidence gate.
const logMinBucketSamples = 5

// Baseline modes select WHICH learned baseline the spike z-score is measured
// against. Seasonal buckets are always folded, so the mode can be flipped with
// no re-learn.
const (
	// baselineModeDefault scores against the global rate baseline: mean =
	// baseline_frequency, spread = baseline_variance.
	baselineModeDefault = "default"
	// baselineModeAverage scores against the cumulative arithmetic mean of the
	// rate as the center, reusing the global EWMA spread as the scale.
	baselineModeAverage = "average"
	// baselineModeTimeOfDay scores against the current hour-of-day bucket
	// (24 UTC buckets), falling back to the global baseline until that hour is
	// confident.
	baselineModeTimeOfDay = "time_of_day"
)

// normalizeBaselineMode maps a raw config/pattern mode value to one of the
// three known modes, folding any unset or unrecognized value to the global
// default so a typo can never silently disable scoring.
func normalizeBaselineMode(mode string) string {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case baselineModeAverage:
		return baselineModeAverage
	case baselineModeTimeOfDay:
		return baselineModeTimeOfDay
	default:
		return baselineModeDefault
	}
}

// spikeParams are the resolved (defaults applied) spike-detection knobs. They
// drive both the baseline fold (the outlier-reject cutoff, the seasonal period)
// and the detector, so the two paths agree on what "normal" and "Nσ" mean.
type spikeParams struct {
	Z                float64 // z-score threshold; also the fold's outlier-reject cutoff
	AbsCeiling       int     // absolute safety net; 0 = disabled
	SustainTicks     int     // consecutive spiking ticks before firing; 1 = no debounce
	MinFrequency     int     // absolute noise floor on the tick count
	MinBaselineCount int     // warmup/confidence gate on total sightings
	PollSeconds      float64 // rate = tickCount / PollSeconds; 0 = score the raw count
	SeasonalPeriod   int     // hour-of-day buckets folded every tick (always 24 for logs)
	MinBucketSamples int     // seasonal bucket confidence gate
}

// resolveSpikeParams reads the catalog config, applies the founder-approved
// defaults for any unset key, and folds in the worker's poll interval.
func resolveSpikeParams(cat config.AgentCatalogConfig, pollSeconds float64) spikeParams {
	p := spikeParams{
		Z:                cat.SpikeZ,
		AbsCeiling:       cat.SpikeAbsCeiling,
		SustainTicks:     cat.SpikeSustainTicks,
		MinFrequency:     cat.SpikeMinFrequency,
		MinBaselineCount: cat.SpikeMinBaselineCount,
		PollSeconds:      pollSeconds,
		// Time-of-day seasonal is always folded, fixed to hour-of-day. The
		// operator picks whether to SCORE against it via the stored baseline
		// mode, but the 24 buckets are always kept up to date so the choice
		// needs no re-learn.
		SeasonalPeriod:   stats.HoursPerDay,
		MinBucketSamples: logMinBucketSamples,
	}
	if p.Z <= 0 {
		p.Z = config.DefaultSpikeZ
	}
	if p.SustainTicks <= 0 {
		p.SustainTicks = config.DefaultSpikeSustainTicks
	}
	if p.MinFrequency <= 0 {
		p.MinFrequency = config.DefaultSpikeMinFrequency
	}
	if p.MinBaselineCount <= 0 {
		p.MinBaselineCount = config.DefaultSpikeMinBaselineCount
	}
	if p.AbsCeiling < 0 {
		p.AbsCeiling = 0
	}
	return p
}

// fold derives the baseline-fold configuration from the spike params so the
// fold's outlier-reject cutoff, seasonal period, and confidence gates match the
// detector's exactly.
func (p spikeParams) fold() BaselineFold {
	return BaselineFold{
		PollSeconds:      p.PollSeconds,
		RejectZ:          p.Z,
		SeasonalPeriod:   p.SeasonalPeriod,
		MinBaselineCount: p.MinBaselineCount,
		MinBucketSamples: p.MinBucketSamples,
	}
}

// spikeResult is the detector's read on one tick: whether it is a spike, the
// z-score of its rate, the rate itself, and whether it tripped the absolute
// ceiling (which bypasses the sustained-tick debounce, being the hard net).
type spikeResult struct {
	Spike     bool
	Ceiling   bool
	Confident bool // the baseline has enough sightings to compare with
	Z         float64
	Rate      float64
}

// evalSpike scores one tick against the pre-fold baseline (mean/std for the
// tick's time slot). It is pure: the same inputs always yield the same result.
//
//	rate  = tickFreq / rateSeconds(pollSeconds, window) (per-second)
//	z     = (rate − mean) / max(std, floor)
//	spike = (confident && z ≥ Z) || (AbsCeiling>0 && tickFreq ≥ AbsCeiling)
//
// The absolute ceiling fires regardless of the warmup gate. The min-frequency
// floor keeps a low-count pattern from paging on a handful of matches, and the
// warmup gate (total sightings ≥ MinBaselineCount) holds the z-score until the
// baseline is trustworthy.
func evalSpike(mean, std float64, prevCount, tickFreq int, p spikeParams) spikeResult {
	return evalSpikeOver(mean, std, prevCount, tickFreq, 0, p)
}

// evalSpikeOver is evalSpike for a tick whose read spans window of source
// time. The rate divides by the same seconds the baseline fold uses for that
// tick (rateSeconds), so a tick is always scored like it was learned.
func evalSpikeOver(mean, std float64, prevCount, tickFreq int, window time.Duration, p spikeParams) spikeResult {
	rate := float64(tickFreq)
	if secs := rateSeconds(p.PollSeconds, window); secs > 0 {
		rate = float64(tickFreq) / secs
	}
	// Warmup/confidence gate + real baseline.
	confident := prevCount >= p.MinBaselineCount && mean > 0
	res := spikeResult{Z: stats.ZScore(rate, mean, std), Rate: rate, Confident: confident}

	// Absolute ceiling — the deterministic "always page above N" net, valid
	// even during warmup.
	if p.AbsCeiling > 0 && tickFreq >= p.AbsCeiling {
		res.Spike = true
		res.Ceiling = true
		return res
	}

	// Absolute noise floor.
	if tickFreq < p.MinFrequency {
		return res
	}
	if confident && res.Z >= p.Z {
		res.Spike = true
	}
	return res
}

// rateSeconds is the divisor that turns a tick's line count into a per-second
// rate: the source time the tick actually read when that is longer than one
// poll, else the poll interval. A catch-up read (a fresh install or lost
// cursor reading the lookback window, then a capped page catching up) covers
// minutes of history in one tick; dividing it by one poll would learn several
// times the real rate. Never shorter than a poll, so a burst landing inside a
// single tick still scores at full strength and steady ticks score as before.
// Zero poll seconds means raw-count mode and returns 0.
func rateSeconds(pollSeconds float64, window time.Duration) float64 {
	if pollSeconds <= 0 {
		return 0
	}
	if w := window.Seconds(); w > pollSeconds {
		return w
	}
	return pollSeconds
}

// usualOnAverage is the baseline label of the average mode.
const usualOnAverage = "on average"

// spikeReason says in a sentence what the detector counted, what is usual and
// how far apart they are, for the alert and the detect log. label is
// resolveBaseline's name for the baseline that was scored; checks is how many
// checks in a row spiked.
func spikeReason(res spikeResult, mean float64, tickFreq int, p spikeParams, label string, checks int) string {
	period, value, usual := "a check", float64(tickFreq), mean
	if p.PollSeconds > 0 {
		period, value, usual = readablePeriod(res.Rate, mean)
	}
	word, when := "usually", label
	if label == usualOnAverage {
		word, when = usualOnAverage, ""
	}
	seen := detectemit.RateText(value, usual, period, word, when)
	if !res.Ceiling {
		return fmt.Sprintf("Seen %s, %s.", seen, detectemit.InChecks(checks))
	}
	limit := fmt.Sprintf("Seen %s in the last check, at or above your limit of %s in one check.", detectemit.Times(tickFreq), detectemit.Times(p.AbsCeiling))
	if !res.Confident {
		return limit
	}
	return fmt.Sprintf("%s That is %s.", limit, seen)
}

// readablePeriod turns two per-second rates into counts per second, minute or
// hour: the shortest period in which the usual one is not a tiny fraction.
func readablePeriod(rate, mean float64) (period string, value, usual float64) {
	level := mean
	if level <= 0 {
		level = rate
	}
	switch {
	case level >= 0.1:
		return "a second", rate, mean
	case level*60 >= 0.1:
		return "a minute", rate * 60, mean * 60
	}
	return "an hour", rate * 3600, mean * 3600
}
