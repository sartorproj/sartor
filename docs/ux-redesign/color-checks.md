# Colour checks

Made by [`check-colors.mjs`](check-colors.mjs) from [`tokens.json`](tokens.json). Don't edit it by hand.

## Light: text on surfaces

WCAG 2.2 AA for text of any size: at least 4.5.

| Text | `background` | `panel` | `popover` | `sunk` | `accent` |
|---|---:|---:|---:|---:|---:|
| `foreground` | 16.61 | 17.96 | 17.96 | 15.73 | 14.36 |
| `muted-foreground` | 6.45 | 6.97 | 6.97 | 6.10 | 5.57 |
| `primary` | 5.76 | 6.23 | 6.23 | 5.46 | 4.98 |
| `good` | 5.65 | 6.11 | 6.11 | 5.35 | 4.88 |
| `warn` | 5.91 | 6.39 | 6.39 | 5.59 | 5.11 |
| `bad` | 6.04 | 6.54 | 6.54 | 5.73 | 5.22 |
| `info` | 6.15 | 6.65 | 6.65 | 5.82 | 5.32 |
| `frees` | 5.65 | 6.11 | 6.11 | 5.35 | 4.88 |
| `adds` | 6.26 | 6.77 | 6.77 | 5.93 | 5.41 |

## Light: text on colour

At least 4.5.

| Text | On | Contrast |
|---|---:|---:|
| `primary-foreground` | `primary` | 6.23 |
| `destructive-foreground` | `bad` | 6.54 |
| `primary` | `primary-soft` | 5.34 |
| `foreground` | `primary-soft` | 15.39 |
| `good` | `good-soft` | 5.32 |
| `foreground` | `good-soft` | 15.65 |
| `warn` | `warn-soft` | 5.67 |
| `foreground` | `warn-soft` | 15.94 |
| `bad` | `bad-soft` | 5.58 |
| `foreground` | `bad-soft` | 15.32 |
| `info` | `info-soft` | 5.72 |
| `foreground` | `info-soft` | 15.44 |
| `foreground` | `frees-fill` | 10.51 |
| `foreground` | `adds-fill` | 9.57 |

## Light: controls, icons and lines of charts

WCAG 2.2 AA for what isn't text: at least 3.

| Colour | `background` | `panel` | `popover` | `sunk` | `accent` |
|---|---:|---:|---:|---:|---:|
| `input` | 3.69 | 3.99 | 3.99 | 3.50 | 3.19 |
| `ring` | 5.76 | 6.23 | 6.23 | 5.46 | 4.98 |
| `chart-usage` | 5.76 | 6.23 | 6.23 | 5.46 | 4.98 |
| `chart-now` | 16.61 | 17.96 | 17.96 | 15.73 | 14.36 |
| `chart-limit` | 4.42 | 4.78 | 4.78 | 4.19 | 3.82 |
| `frees` | 5.65 | 6.11 | 6.11 | 5.35 | 4.88 |
| `adds` | 6.26 | 6.77 | 6.77 | 5.93 | 5.41 |
| `good` | 5.65 | 6.11 | 6.11 | 5.35 | 4.88 |
| `warn` | 5.91 | 6.39 | 6.39 | 5.59 | 5.11 |
| `bad` | 6.04 | 6.54 | 6.54 | 5.73 | 5.22 |
| `info` | 6.15 | 6.65 | 6.65 | 5.82 | 5.32 |

## Light: decoration

They only group things. Nothing depends on seeing them, so they have no minimum.

| Colour | `background` | `panel` | `popover` | `sunk` | `accent` |
|---|---:|---:|---:|---:|---:|
| `border` | 1.23 | 1.34 | 1.34 | 1.17 | 1.07 |
| `line` | 1.54 | 1.66 | 1.66 | 1.46 | 1.33 |

## Light: colours that have to be told apart

The distance (CIEDE2000) as people with each kind of colour blindness see it, simulated after Machado et al. 2009. At least 11. They also differ in a sign, a label or the kind of line.

| Pair | normal | protanopia | deuteranopia | tritanopia |
|---|---:|---:|---:|---:|
| `frees` and `adds` | 46.41 | 12.91 | 15.69 | 53.31 |
| `frees-fill` and `adds-fill` | 37.41 | 18.12 | 23.66 | 48.54 |
| `chart-usage` and `chart-now` | 31.78 | 35.15 | 32.25 | 32.43 |
| `chart-usage` and `frees` | 42.78 | 42.50 | 38.79 | 12.34 |
| `chart-usage` and `adds` | 47.24 | 53.92 | 57.43 | 56.79 |
| `chart-now` and `frees` | 34.98 | 31.48 | 27.05 | 31.20 |
| `chart-now` and `adds` | 36.01 | 31.79 | 37.25 | 32.18 |

## Light: colours that always come with an icon and a word, or with another kind of line

Some of these look alike to some people, or to everybody. That is why none of them may ever stand alone.

| Pair | normal | protanopia | deuteranopia | tritanopia |
|---|---:|---:|---:|---:|
| `good` and `bad` | 58.66 | 11.36 | 15.31 | 57.34 |
| `good` and `warn` | 38.29 | 12.16 | 16.12 | 48.20 |
| `warn` and `bad` | 22.18 | 7.63 | 2.07 | 11.07 |
| `warn` and `adds` | 9.26 | 2.82 | 0.77 | 5.03 |
| `good` and `frees` | 0.00 | 0.00 | 0.00 | 0.00 |
| `primary` and `good` | 42.78 | 42.50 | 38.79 | 12.34 |
| `primary` and `info` | 9.65 | 9.40 | 7.13 | 6.52 |
| `chart-usage` and `chart-limit` | 17.97 | 19.74 | 20.41 | 13.88 |

## Dark: text on surfaces

WCAG 2.2 AA for text of any size: at least 4.5.

| Text | `background` | `panel` | `popover` | `sunk` | `accent` |
|---|---:|---:|---:|---:|---:|
| `foreground` | 15.57 | 14.30 | 12.73 | 12.73 | 10.81 |
| `muted-foreground` | 8.40 | 7.71 | 6.86 | 6.86 | 5.83 |
| `primary` | 8.84 | 8.12 | 7.23 | 7.23 | 6.14 |
| `good` | 9.67 | 8.89 | 7.91 | 7.91 | 6.71 |
| `warn` | 10.06 | 9.24 | 8.22 | 8.22 | 6.98 |
| `bad` | 8.67 | 7.97 | 7.09 | 7.09 | 6.02 |
| `info` | 10.07 | 9.25 | 8.23 | 8.23 | 6.99 |
| `frees` | 9.67 | 8.89 | 7.91 | 7.91 | 6.71 |
| `adds` | 8.45 | 7.76 | 6.91 | 6.91 | 5.87 |

## Dark: text on colour

At least 4.5.

| Text | On | Contrast |
|---|---:|---:|
| `primary-foreground` | `primary` | 8.77 |
| `destructive-foreground` | `bad` | 8.44 |
| `primary` | `primary-soft` | 6.65 |
| `foreground` | `primary-soft` | 11.71 |
| `good` | `good-soft` | 7.08 |
| `foreground` | `good-soft` | 11.39 |
| `warn` | `warn-soft` | 7.33 |
| `foreground` | `warn-soft` | 11.34 |
| `bad` | `bad-soft` | 6.67 |
| `foreground` | `bad-soft` | 11.97 |
| `info` | `info-soft` | 7.45 |
| `foreground` | `info-soft` | 11.52 |
| `foreground` | `frees-fill` | 6.21 |
| `foreground` | `adds-fill` | 5.76 |

## Dark: controls, icons and lines of charts

WCAG 2.2 AA for what isn't text: at least 3.

| Colour | `background` | `panel` | `popover` | `sunk` | `accent` |
|---|---:|---:|---:|---:|---:|
| `input` | 4.41 | 4.05 | 3.60 | 3.60 | 3.06 |
| `ring` | 8.84 | 8.12 | 7.23 | 7.23 | 6.14 |
| `chart-usage` | 7.47 | 6.86 | 6.11 | 6.11 | 5.19 |
| `chart-now` | 15.57 | 14.30 | 12.73 | 12.73 | 10.81 |
| `chart-limit` | 6.06 | 5.57 | 4.96 | 4.96 | 4.21 |
| `frees` | 9.67 | 8.89 | 7.91 | 7.91 | 6.71 |
| `adds` | 8.45 | 7.76 | 6.91 | 6.91 | 5.87 |
| `good` | 9.67 | 8.89 | 7.91 | 7.91 | 6.71 |
| `warn` | 10.06 | 9.24 | 8.22 | 8.22 | 6.98 |
| `bad` | 8.67 | 7.97 | 7.09 | 7.09 | 6.02 |
| `info` | 10.07 | 9.25 | 8.23 | 8.23 | 6.99 |

## Dark: decoration

They only group things. Nothing depends on seeing them, so they have no minimum.

| Colour | `background` | `panel` | `popover` | `sunk` | `accent` |
|---|---:|---:|---:|---:|---:|
| `border` | 1.44 | 1.32 | 1.18 | 1.18 | 1.00 |
| `line` | 2.11 | 1.94 | 1.73 | 1.73 | 1.46 |

## Dark: colours that have to be told apart

The distance (CIEDE2000) as people with each kind of colour blindness see it, simulated after Machado et al. 2009. At least 11. They also differ in a sign, a label or the kind of line.

| Pair | normal | protanopia | deuteranopia | tritanopia |
|---|---:|---:|---:|---:|
| `frees` and `adds` | 50.57 | 13.50 | 16.62 | 60.49 |
| `frees-fill` and `adds-fill` | 38.10 | 17.86 | 24.93 | 47.48 |
| `chart-usage` and `chart-now` | 27.53 | 26.78 | 29.54 | 26.77 |
| `chart-usage` and `frees` | 42.24 | 41.67 | 37.57 | 11.77 |
| `chart-usage` and `adds` | 46.84 | 51.11 | 55.80 | 64.76 |
| `chart-now` and `frees` | 27.46 | 19.31 | 17.32 | 25.57 |
| `chart-now` and `adds` | 31.27 | 31.22 | 29.32 | 26.98 |

## Dark: colours that always come with an icon and a word, or with another kind of line

Some of these look alike to some people, or to everybody. That is why none of them may ever stand alone.

| Pair | normal | protanopia | deuteranopia | tritanopia |
|---|---:|---:|---:|---:|
| `good` and `bad` | 57.44 | 9.15 | 7.53 | 60.27 |
| `good` and `warn` | 37.14 | 12.85 | 17.54 | 52.33 |
| `warn` and `bad` | 28.42 | 16.71 | 10.74 | 8.07 |
| `warn` and `adds` | 15.70 | 6.94 | 3.28 | 8.74 |
| `good` and `frees` | 0.00 | 0.00 | 0.00 | 0.00 |
| `primary` and `good` | 39.22 | 38.70 | 34.86 | 9.29 |
| `primary` and `info` | 10.70 | 6.93 | 5.92 | 5.10 |
| `chart-usage` and `chart-limit` | 16.15 | 18.78 | 18.69 | 17.00 |

No pair misses its minimum.
