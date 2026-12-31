# DSP Strategy Deep Dive

The DSP (Digital Signal Processing) strategy finds usage that repeats, for example every day or every week, predicts the next cycle from the usage history and sizes each container for it. Workloads whose usage does not repeat get the same recommendation as with the percentile strategy.

## How It Works

### 1. Usage History

When a Tailoring's FitProfile uses `strategy: dsp`, the controller runs two extra range queries per analysis (CPU and memory for all containers of the workload), like for the [ARIMA strategy](arima-strategy.md#1-usage-history). The history covers the analysis window at a 5m resolution. For windows longer than about 34 days the step is coarsened, which keeps each series below 10,000 samples. If the history query fails, the analysis still succeeds with the percentile values.

### 2. Preparation

- Samples that are negative, NaN or infinite are dropped
- Samples are put on a regular time grid, keeping the maximum of each interval
- Short gaps are filled by linear interpolation; a history with more than 20% missing samples or fewer than 48 samples is not used

### 3. Period Detection

1. **Remove the trend**: The mean and the linear trend are subtracted, so neither the level nor the growth of the usage hides or imitates a pattern.
2. **Find candidates**: A Fast Fourier Transform (FFT) gives the strength of every frequency. Those that are stronger than chance would explain (1% false alarm rate for a series in random order) are candidates.
3. **Verify**: The autocorrelation says how closely the usage resembles itself one period earlier. It must have a distinct peak of at least 0.4 near a candidate. The series is not wrapped around, so only samples that exist are compared.
4. **Choose**: The shortest period is used unless a longer one correlates clearly better. Usage that repeats daily also repeats every two or three days, so a multiple of a shorter period must correlate better by 0.3; for a day or a week, 0.05 is enough. A period close to a day or a week is set to exactly 24h or 168h.

The history must contain **at least 3 cycles**: 3 days for a daily pattern, 21 days for a weekly one. With the default analysis window of 7 days, only the daily cycle of a workload with quiet weekends can be found. Use a longer analysis window on the Tailoring (or the Atelier's `defaultAnalysisWindow`) for weekly patterns.

Set `period` to skip the detection. The history must then cover at least 2 cycles of it.

### 4. Prediction

Both methods predict one cycle, and take for each time position the **highest value of all past cycles**. A weekday peak therefore still counts when the window ends on a weekend.

- **`fft`** (default) first smooths the history: it keeps the trend and the strongest frequencies and drops the others. Noise and spikes that do not repeat have less influence.
- **`maxValue`** uses the measured samples, so every spike counts. It is the more conservative method.

**Example** (`maxValue` with `marginFraction: 0.1`):

```
Past cycles at 6 PM:
  Day 1: 200m
  Day 2: 180m
  Day 3: 220m
  Day 4: 190m

Predicted: 220m, with margin: 220m * 1.1 = 242m
```

### 5. Requests and Limits

- **Request**: the P95 of the predicted cycle, times `1 + marginFraction`
- **Limit**: the maximum of the predicted cycle, times `1 + marginFraction`

If the measured P95 (request) or P99 (limit) is higher than the predicted value, the measured value is used with the same margin. A prediction never sizes a container below what it already uses.

The change limit (`maxChangePercent`), safety rails and ResourceQuota are then applied exactly like for the percentile strategy.

### 6. Fallback

CPU and memory are handled separately. A resource falls back to the percentile calculation (P95 for requests and P99 for limits, with the **requests and limits buffers** instead of `marginFraction`) when:

- no usage history is available (for example, the history query failed)
- the history is too short or has too many gaps
- no pattern repeats at least 3 times, which includes constant usage, a mere trend and noise
- the history covers less than 2 cycles of a configured `period`
- the predicted cycle has no usage or is out of range
- the parameters are invalid

The reason is part of the first calculation step in `status.lastAnalysis.explanation`, for example:

> P95 CPU usage of the busiest pod over the analysis window, because the dsp strategy cannot predict from the usage history: no pattern repeats at least 3 times in 168h0m0s of usage

A Go caller also finds it in the recommendation metadata (`cpu_fallback`, `memory_fallback`). When a prediction is used, the metadata contains `cpu_period`, `cpu_sample_interval` and `cpu_samples` (and the same keys for memory).

## Parameters

| Parameter | Type | Default | Description |
|-----------|------|---------|-------------|
| `method` | string | "fft" | "fft" or "maxValue" |
| `marginFraction` | float64 | 0.2 | Margin on predicted values, 0 to 2 |
| `period` | float64 | detected | Length of a cycle in seconds, 600 to 2592000 (30 days) |
| `lowAmplitudeThreshold` | float64 | 1.0 | `fft` only: weakest frequency to keep, as the magnitude of the FFT over all samples in cores or bytes |
| `highFrequencyThreshold` | float64 | 0.05 | `fft` only: highest frequency to keep in Hz, 0 to 1 |
| `minNumOfSpectrumItems` | int | 10 | `fft` only: number of strongest frequencies kept even below `lowAmplitudeThreshold`, 0 to 100 |
| `maxNumOfSpectrumItems` | int | 20 | `fft` only: maximum number of frequencies to keep, 0 to 100 |
| `requestsBufferPercent` | float64 | by intent (20) | Buffer on requests when falling back to percentiles |
| `limitsBufferPercent` | float64 | by intent (30) | Buffer on limits when falling back to percentiles |
| `maxChangePercent` | float64 | by intent (50) | Maximum change per recommendation, predicted or not, up and down; [100 or more is no limit](configuration.md#how-far-one-change-goes) |
| `enablePeakDetection` | bool | false | Counts the peaks of the history in the metadata (`cpu_peaks`); does not change the recommendation |
| `enableNormalization` | bool | false | Accepted but has no effect: normalized usage has no unit, so it cannot be recommended |

`highFrequencyThreshold` is the inverse of the shortest cycle to keep in seconds. At a 5m resolution no frequency is above 0.0017 Hz, so the default keeps all of them. To drop cycles shorter than an hour, use `0.00028` (1 / 3600).

Unknown parameters are ignored. Invalid values are rejected when the FitProfile is validated.

## Configuration Examples

The snippets below are `FitProfile` specs; reference the FitProfile from a Tailoring with `spec.fitProfileRef`. A complete example is in `config/samples/fitprofile-dsp-fft.yaml`.

### Basic DSP with FFT

```yaml
spec:
  strategy: "dsp"
  parameters:
    method: "fft"
    marginFraction: 0.2
```

### DSP with maxValue Method

```yaml
spec:
  strategy: "dsp"
  parameters:
    method: "maxValue"
    marginFraction: 0.15
```

### Known Weekly Cycle

```yaml
spec:
  strategy: "dsp"
  parameters:
    period: 604800  # 7 days; needs an analysis window of at least 14 days
```

## Upgrading

Earlier versions did not read the usage history: they predicted from a synthetic series built from the P95 and P99, and the `maxValue` method could recommend a request of zero. After an upgrade, recommendations of FitProfiles with `strategy: dsp` change:

- They follow the measured usage history. Expect higher requests for workloads with pronounced peaks.
- Usage that does not repeat gets the percentile result **with** the requests and limits buffers, which were not applied before.
- `maxChangePercent` applies, by default 50% per recommendation, so large corrections take several analyses.
- The minimum and the maximum safety rails apply to both requests and limits. Before, the minimum applied to requests and the maximum to limits only.
- `highFrequencyThreshold` is in Hz as documented. It was compared with cycles per day before, which dropped the daily cycle at the default value.
- `period` replaces the detected period. It was ignored before.
- `enableNormalization` has no effect.

## When to Use the DSP Strategy

**Use DSP when:**
- Usage repeats daily or weekly
- Requests should cover the recurring peak, not only the P95 of the whole window

**Use another strategy when:**
- Usage grows or shrinks: the DSP strategy does not extrapolate a trend, the [ARIMA strategy](arima-strategy.md) does
- Usage is stable or history is short: the percentile strategy gives the same result with fewer queries

## Performance Considerations

An analysis takes two extra range queries. The prediction costs O(N log N) for N samples; detecting the period of 10,000 samples takes about 3 ms on one core (`go test -bench DetectPeriod ./internal/recommender/dsp/`). The same input always gives the same result.

## References

- [Crane DSP Documentation](https://gocrane.io/docs/core-concept/timeseries-forecasting-by-dsp/)
- [FFT Algorithm](https://en.wikipedia.org/wiki/Fast_Fourier_transform)
- [Autocorrelation](https://en.wikipedia.org/wiki/Autocorrelation)
