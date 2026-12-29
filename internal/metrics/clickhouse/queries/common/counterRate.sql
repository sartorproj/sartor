-- Columns with the rate per second of a counter, for the samples (t, v) of one
-- series in the rate_window seconds up to ts. rate is NULL with one sample.
argMin(v, t) AS first,
argMax(v, t) AS last,
min(v) AS lowest,
max(v) AS highest,
min(t) AS first_t,
max(t) AS last_t,
toFloat64(last_t - first_t) AS seconds,
-- A counter that went down was reset by a container restart.
multiIf(
    lowest >= first AND highest <= last, last - first,
    highest > last, highest - first + last,
    last
) AS increase,
-- Like PromQL, extend the increase to the ends of the window when the samples
-- come close to them, and else by half a sample interval, but not to before the
-- counter was zero.
seconds / (count() - 1) AS sample_interval,
toFloat64(first_t + rate_window - ts) AS to_start,
toFloat64(ts - last_t) AS to_end,
least(
    if(to_start < 1.1 * sample_interval, to_start, sample_interval / 2),
    if(increase > 0, seconds * first / increase, to_start)
) AS before,
if(to_end < 1.1 * sample_interval, to_end, sample_interval / 2) AS after,
if(
    seconds > 0,
    increase * (seconds + before + after) / seconds / rate_window,
    NULL
) AS rate
