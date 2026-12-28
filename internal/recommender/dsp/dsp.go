/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Package dsp finds repeating patterns in regularly sampled series and
// predicts their next cycle. Inspired by Crane's DSP algorithm:
// https://gocrane.io/docs/core-concept/timeseries-forecasting-by-dsp/
//
// Transforms are only run on power-of-two lengths: the FFT library caches its
// factors for every other length it has seen and never releases them.
package dsp

import (
	"math"
	"math/cmplx"
	"sort"
	"time"

	"github.com/mjibson/go-dsp/fft"
)

const (
	// MinCycles is the number of cycles a series must cover before
	// DetectPeriod reports a period.
	MinCycles = 3
	// MinConfidence is the autocorrelation below which DetectPeriod reports
	// no period.
	MinConfidence = 0.4

	// minLag is the shortest period in samples.
	minLag = 4
	// minProminence is how far the autocorrelation at a period must rise
	// above its lowest values on both sides. It rejects series that merely
	// change slowly, whose autocorrelation only decays.
	minProminence = 0.1
	// similarConfidence is the difference in autocorrelation below which the
	// shorter of two periods is preferred.
	similarConfidence = 0.05
	// multipleConfidence replaces similarConfidence when the longer period is
	// a multiple of the shorter one, unless it is a natural cycle. A series
	// that repeats daily also repeats every two days, and slow changes on top
	// of it can make either look stronger. A series that really repeats every
	// two days hardly resembles itself after one.
	multipleConfidence = 0.3
	// periodTolerance is the smallest relative error allowed when a measured
	// period is compared with a natural cycle or the length of the series.
	periodTolerance = 0.05
	// falseAlarmRate is the probability that the spectrum of a series without
	// any pattern exceeds the significance threshold.
	falseAlarmRate = 0.01
)

// naturalCycles are the periods workloads usually follow. A measured period
// close to one of them is reported as exactly that period, so the cycles of a
// long series stay aligned.
var naturalCycles = []time.Duration{24 * time.Hour, 7 * 24 * time.Hour}

// DetectPeriod returns the period with which values, one sample every
// interval, repeat. Its confidence is the autocorrelation at that period,
// between MinConfidence and 1. Both are zero when no period is found or values
// cover fewer than MinCycles cycles of it.
//
// Frequencies whose spectral power is unlikely in a shuffled series are
// candidates; a candidate is accepted when the autocorrelation peaks at its
// period.
func DetectPeriod(values []float64, interval time.Duration) (period time.Duration, confidence float64) {
	n := len(values)
	if n < MinCycles*minLag || interval <= 0 {
		return 0, 0
	}
	residual, _ := detrend(values)
	variance := meanSquare(residual)
	if isFlat(values, variance) {
		return 0, 0
	}
	spectrum, acf := spectrumAndAutocorrelation(residual, variance)
	size := len(spectrum)

	// Shuffling makes the power of every frequency exponentially distributed
	// around n*variance; this is the level its maximum rarely exceeds.
	bins := float64(size / 2)
	threshold := float64(n) * variance * -math.Log(-math.Expm1(math.Log1p(-falseAlarmRate)/bins))

	maxLag := int(float64(n) / MinCycles * (1 + periodTolerance))
	best, strongest := 0, 0.0
	for k := size / minLag; k >= 1; k-- {
		if spectrum[k] <= threshold || spectrum[k] < spectrum[k-1] || spectrum[k] < spectrum[k+1] {
			continue
		}
		lag, ok := autocorrelationPeak(acf, float64(k)/float64(size), maxLag)
		if !ok || acf[lag] < MinConfidence {
			continue
		}
		// Candidates are visited from the shortest period to the longest.
		// Ones close together are the same period, blurred by noise. A longer
		// one must also beat those already rejected, so that it does not win
		// only because many were tried.
		needed := similarConfidence
		if 2*lag < 3*best {
			needed = 0
		} else if isMultiple(lag, best) && naturalCycle(lag, interval, periodTolerance) == 0 {
			needed = multipleConfidence
		}
		if best == 0 || acf[lag] > strongest+needed {
			best = lag
		}
		strongest = math.Max(strongest, acf[lag])
	}
	if best == 0 {
		return 0, 0
	}

	period = time.Duration(best) * interval
	// Few cycles only locate the period roughly.
	tolerance := math.Max(periodTolerance, float64(best)/float64(2*n))
	if cycle := naturalCycle(best, interval, tolerance); cycle > 0 {
		lag := int(math.Round(float64(cycle) / float64(interval)))
		if lag <= maxLag && acf[lag] >= acf[best]-similarConfidence {
			period, best = cycle, lag
		}
	}
	return period, math.Min(acf[best], 1)
}

// naturalCycle returns the natural cycle that lag samples are close to, or 0.
// tolerance is the largest relative error.
func naturalCycle(lag int, interval time.Duration, tolerance float64) time.Duration {
	period := time.Duration(lag) * interval
	for _, cycle := range naturalCycles {
		if math.Abs(float64(period-cycle)) <= tolerance*float64(cycle) {
			return cycle
		}
	}
	return 0
}

// isMultiple reports whether lag is about a multiple of shorter, which may be 0
// for none.
func isMultiple(lag, shorter int) bool {
	if shorter == 0 {
		return false
	}
	ratio := float64(lag) / float64(shorter)
	return math.Abs(ratio-math.Round(ratio)) <= periodTolerance*ratio
}

// autocorrelationPeak returns the lag of the highest autocorrelation around
// frequency (in cycles per sample), at most one cycle over the length of the
// series away, and whether it is a distinct peak.
func autocorrelationPeak(acf []float64, frequency float64, maxLag int) (int, bool) {
	resolution := 1 / float64(len(acf))
	lo, hi := max(int(1/(frequency+resolution)), minLag), maxLag
	if frequency > resolution {
		hi = min(hi, int(math.Ceil(1/(frequency-resolution))))
	}
	if lo > hi {
		return 0, false
	}
	lag := lo
	for l := lo; l <= hi; l++ {
		if acf[l] > acf[lag] {
			lag = l
		}
	}
	if acf[lag] < acf[lag-1] || acf[lag] < acf[lag+1] {
		return 0, false
	}
	left, right := acf[lag], acf[lag]
	for l := lag / 2; l < lag; l++ {
		left = math.Min(left, acf[l])
	}
	for l := lag + 1; l <= min(lag+lag/2, len(acf)-1); l++ {
		right = math.Min(right, acf[l])
	}
	return lag, acf[lag]-math.Max(left, right) >= minProminence
}

// Autocorrelation returns how strongly values resemble themselves lag samples
// earlier, from -1 to 1. The linear trend is removed first, so growth alone
// does not correlate, and the series is not wrapped around: only pairs that
// exist are compared. It is 0 for a series without variation and for a lag
// outside the series.
func Autocorrelation(values []float64, lag int) float64 {
	n := len(values)
	if lag < 0 || lag >= n {
		return 0
	}
	residual, _ := detrend(values)
	variance := meanSquare(residual)
	if isFlat(values, variance) {
		return 0
	}
	sum := 0.0
	for i := lag; i < n; i++ {
		sum += residual[i] * residual[i-lag]
	}
	return math.Max(-1, math.Min(1, sum/float64(n-lag)/variance))
}

// PredictMaxValue predicts one cycle: at each of its positions, the highest
// value of all past cycles. cycle is the length of a cycle in samples and may
// be fractional. It returns nil for less than one full cycle.
func PredictMaxValue(values []float64, cycle float64) []float64 {
	n, length := len(values), int(math.Round(cycle))
	if length < 1 || length > n {
		return nil
	}
	predicted := append([]float64(nil), values[n-length:]...)
	for c := 2; ; c++ {
		start := n - int(math.Round(float64(c)*cycle))
		if start+length <= 0 {
			return predicted
		}
		for i := max(0, -start); i < length; i++ {
			predicted[i] = math.Max(predicted[i], values[start+i])
		}
	}
}

// SpectrumFilter selects the frequency components PredictFFT keeps.
type SpectrumFilter struct {
	// MinAmplitude is the smallest magnitude to keep, as the sum over all
	// samples in the unit of the series.
	MinAmplitude float64
	// MaxFrequency is the highest frequency to keep, in Hz.
	MaxFrequency float64
	// MinItems of the strongest components are kept regardless of
	// MinAmplitude, and at most MaxItems are kept.
	MinItems, MaxItems int
}

// PredictFFT predicts one cycle like PredictMaxValue, after reducing values to
// their trend and the frequency components selected by filter. This smooths out
// noise and spikes that do not repeat. The result has at least one value per
// sample of the cycle, and no value is negative.
func PredictFFT(values []float64, interval time.Duration, cycle float64, filter SpectrumFilter) []float64 {
	if cycle < 1 || interval <= 0 || float64(len(values)) < cycle {
		return nil
	}
	// Whole cycles, so that the cycle is an exact component of the spectrum.
	cycles := math.Floor(float64(len(values)) / cycle)
	n := min(int(math.Round(cycles*cycle)), len(values))
	residual, trend := detrend(values[len(values)-n:])

	size := nextPowerOfTwo(n)
	scale := float64(n) / float64(size)
	resampled := make([]float64, size)
	for i := range resampled {
		position := float64(i) * scale
		j := int(position)
		fraction := position - float64(j)
		resampled[i] = residual[j]*(1-fraction) + residual[(j+1)%n]*fraction
	}

	kept := make([]complex128, size)
	spectrum := fft.FFTReal(resampled)
	seconds := float64(n) * interval.Seconds()
	for _, k := range filter.selectItems(spectrum[:n/2+1], scale, seconds) {
		kept[k] = spectrum[k]
		kept[(size-k)%size] = spectrum[(size-k)%size]
	}
	smoothed := make([]float64, size)
	for i, v := range fft.IFFT(kept) {
		smoothed[i] = math.Max(real(v)+trend.at(float64(i)*scale), 0)
	}
	return PredictMaxValue(smoothed, float64(size)/cycles)
}

// selectItems returns the components of spectrum to keep. scale converts a
// magnitude to the original sampling and seconds is the length of the series.
func (f SpectrumFilter) selectItems(spectrum []complex128, scale, seconds float64) []int {
	items := make([]int, 0, len(spectrum))
	for k := 1; k < len(spectrum) && float64(k)/seconds <= f.MaxFrequency; k++ {
		items = append(items, k)
	}
	sort.SliceStable(items, func(i, j int) bool {
		return cmplx.Abs(spectrum[items[i]]) > cmplx.Abs(spectrum[items[j]])
	})
	for i, k := range items {
		if i >= f.MaxItems || (i >= f.MinItems && cmplx.Abs(spectrum[k])*scale < f.MinAmplitude) {
			return items[:i]
		}
	}
	return items
}

// spectrumAndAutocorrelation returns the power spectrum of values, padded with
// zeros so the autocorrelation derived from it does not wrap around, and the
// autocorrelation at every lag.
func spectrumAndAutocorrelation(values []float64, variance float64) (spectrum, acf []float64) {
	n := len(values)
	size := nextPowerOfTwo(2 * n)
	padded := make([]float64, size)
	copy(padded, values)
	spectrum = make([]float64, size)
	power := make([]complex128, size)
	for k, v := range fft.FFTReal(padded) {
		spectrum[k] = real(v)*real(v) + imag(v)*imag(v)
		power[k] = complex(spectrum[k], 0)
	}
	acf = make([]float64, n)
	for lag, v := range fft.IFFT(power)[:n] {
		acf[lag] = real(v) / float64(n-lag) / variance
	}
	return spectrum, acf
}

// line is a linear trend.
type line struct{ intercept, slope float64 }

func (l line) at(x float64) float64 { return l.intercept + l.slope*x }

// detrend returns values without their linear trend, and the trend.
func detrend(values []float64) ([]float64, line) {
	n := float64(len(values))
	mean := 0.0
	for _, v := range values {
		mean += v / n
	}
	center := (n - 1) / 2
	covariance, spread := 0.0, 0.0
	for i, v := range values {
		x := float64(i) - center
		covariance += x * (v - mean)
		spread += x * x
	}
	trend := line{intercept: mean}
	if spread > 0 {
		trend.slope = covariance / spread
		trend.intercept -= trend.slope * center
	}
	residual := make([]float64, len(values))
	for i, v := range values {
		residual[i] = v - trend.at(float64(i))
	}
	return residual, trend
}

func meanSquare(values []float64) float64 {
	sum := 0.0
	for _, v := range values {
		sum += v * v
	}
	return sum / float64(len(values))
}

// isFlat reports whether variance is only the rounding error of values, or
// not a number because values are not finite.
func isFlat(values []float64, variance float64) bool {
	largest := 0.0
	for _, v := range values {
		largest = math.Max(largest, math.Abs(v))
	}
	noise := 1e-9 * largest
	return !(variance > noise*noise) || math.IsInf(variance, 0)
}

func nextPowerOfTwo(n int) int {
	size := 1
	for size < n {
		size *= 2
	}
	return size
}
