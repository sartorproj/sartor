# Colour checks

Made by [`check-colors.mjs`](check-colors.mjs) from [`tokens.json`](tokens.json). Don't edit it by hand.

## Light: text on surfaces

WCAG 2.2 AA for text of any size: at least 4.5.

| Text | `background` | `nav` | `panel` | `popover` | `sunk` | `hover` | `accent` | `primary-soft` |
|---|---:|---:|---:|---:|---:|---:|---:|---:|
| `foreground` | 14.90 | 14.25 | 16.11 | 16.11 | 14.25 | 14.90 | 13.62 | 14.85 |
| `muted-foreground` | 5.57 | 5.33 | 6.02 | 6.02 | 5.33 | 5.57 | 5.09 | 5.56 |
| `link` | 5.01 | 4.79 | 5.41 | 5.41 | 4.79 | 5.01 | 4.58 | 4.99 |
| `success` | 6.35 | 6.07 | 6.87 | 6.87 | 6.07 | 6.35 | 5.80 | 6.33 |
| `warning` | 6.26 | 5.99 | 6.77 | 6.77 | 5.99 | 6.26 | 5.72 | 6.24 |
| `danger` | 6.88 | 6.59 | 7.44 | 7.44 | 6.59 | 6.88 | 6.29 | 6.86 |
| `info` | 6.47 | 6.19 | 7.00 | 7.00 | 6.19 | 6.47 | 5.92 | 6.45 |
| `frees` | 6.35 | 6.07 | 6.87 | 6.87 | 6.07 | 6.35 | 5.80 | 6.33 |
| `adds` | 6.47 | 6.19 | 7.00 | 7.00 | 6.19 | 6.47 | 5.91 | 6.45 |

## Light: text on colour

At least 4.5.

| Text | On | Contrast |
|---|---:|---:|
| `primary-foreground` | `primary` | 5.41 |
| `primary-foreground` | `primary-hover` | 7.43 |
| `primary-foreground` | `primary-active` | 9.93 |
| `danger-foreground` | `danger-solid` | 5.46 |
| `danger-foreground` | `danger-solid-hover` | 7.44 |
| `inverse-foreground` | `inverse` | 16.11 |
| `foreground` | `frees-fill` | 11.75 |
| `foreground` | `adds-fill` | 8.83 |
| `success` | `success-soft` | 5.90 |
| `warning` | `warning-soft` | 5.74 |
| `danger` | `danger-soft` | 6.30 |
| `info` | `info-soft` | 6.00 |
| `foreground` | `primary-soft` | 14.85 |
| `muted-foreground` | `primary-soft` | 5.56 |
| `link` | `primary-soft` | 4.99 |
| `foreground` | `success-soft` | 13.83 |
| `muted-foreground` | `success-soft` | 5.17 |
| `link` | `success-soft` | 4.65 |
| `foreground` | `warning-soft` | 13.66 |
| `muted-foreground` | `warning-soft` | 5.11 |
| `link` | `warning-soft` | 4.59 |
| `foreground` | `danger-soft` | 13.63 |
| `muted-foreground` | `danger-soft` | 5.10 |
| `link` | `danger-soft` | 4.58 |
| `foreground` | `info-soft` | 13.81 |
| `muted-foreground` | `info-soft` | 5.16 |
| `link` | `info-soft` | 4.64 |

## Light: controls, icons and lines of charts

WCAG 2.2 AA for what isn't text: at least 3.

| Colour | `background` | `panel` | `popover` | `sunk` |
|---|---:|---:|---:|---:|
| `input` | 3.20 | 3.46 | 3.46 | 3.06 |
| `ring` | 5.01 | 5.41 | 5.41 | 4.79 |
| `chart-usage` | 5.01 | 5.41 | 5.41 | 4.79 |
| `chart-now` | 8.49 | 9.18 | 9.18 | 8.12 |
| `chart-limit` | 3.20 | 3.46 | 3.46 | 3.06 |
| `chart-bar` | 3.20 | 3.46 | 3.46 | 3.06 |
| `chart-frees` | 3.17 | 3.43 | 3.43 | 3.03 |
| `chart-adds` | 3.38 | 3.65 | 3.65 | 3.23 |
| `success` | 6.35 | 6.87 | 6.87 | 6.07 |
| `warning` | 6.26 | 6.77 | 6.77 | 5.99 |
| `danger` | 6.88 | 7.44 | 7.44 | 6.59 |
| `info` | 6.47 | 7.00 | 7.00 | 6.19 |

## Light: without a minimum

Lines and areas that only group things, areas that always have a label on or next to them, the edge of a button whose word says what it is, and the text of controls that are off. Nothing depends on seeing them.

| Colour | `background` | `panel` | `popover` | `sunk` |
|---|---:|---:|---:|---:|
| `border` | 1.09 | 1.18 | 1.18 | 1.05 |
| `line` | 1.43 | 1.54 | 1.54 | 1.37 |
| `chart-grid` | 1.09 | 1.18 | 1.18 | 1.05 |
| `chart-area` | 1.09 | 1.18 | 1.18 | 1.04 |
| `frees-fill` | 1.27 | 1.37 | 1.37 | 1.21 |
| `adds-fill` | 1.69 | 1.82 | 1.82 | 1.61 |
| `disabled-foreground` | 2.18 | 2.35 | 2.35 | 2.08 |

## Light: colours that have to be told apart

The distance (CIEDE2000) as people with each kind of colour blindness see it, simulated after Machado et al. 2009. At least 11. They also differ in a sign, a label or the kind of line.

| Pair | normal | protanopia | deuteranopia | tritanopia |
|---|---:|---:|---:|---:|
| `chart-frees` and `chart-adds` | 52.76 | 14.82 | 17.27 | 61.60 |
| `frees` and `adds` | 45.47 | 11.23 | 15.83 | 51.99 |
| `frees-fill` and `adds-fill` | 35.82 | 14.56 | 16.25 | 43.27 |
| `chart-usage` and `chart-now` | 25.14 | 28.86 | 26.62 | 24.12 |
| `chart-usage` and `frees` | 44.98 | 45.50 | 41.29 | 16.55 |
| `chart-usage` and `adds` | 49.70 | 56.94 | 59.75 | 57.87 |
| `chart-now` and `frees` | 25.44 | 18.88 | 14.10 | 19.80 |
| `chart-now` and `adds` | 28.74 | 25.43 | 28.56 | 23.29 |
| `chart-bar` and `chart-now` | 25.09 | 25.15 | 25.05 | 25.11 |
| `chart-bar` and `chart-frees` | 26.56 | 20.06 | 15.25 | 21.37 |
| `chart-bar` and `chart-adds` | 30.29 | 29.82 | 30.09 | 24.35 |
| `chart-usage` and `chart-frees` | 48.95 | 49.05 | 44.90 | 17.18 |
| `chart-usage` and `chart-bar` | 25.65 | 24.84 | 26.99 | 19.27 |

## Light: colours that always come with an icon and a word, or with another kind of line

Some of these look alike to some people, or to everybody. That is why none of them may ever stand alone.

| Pair | normal | protanopia | deuteranopia | tritanopia |
|---|---:|---:|---:|---:|
| `success` and `danger` | 59.31 | 9.96 | 12.87 | 55.59 |
| `success` and `warning` | 31.05 | 10.90 | 15.10 | 42.40 |
| `warning` and `danger` | 31.27 | 11.76 | 2.63 | 15.09 |
| `warning` and `adds` | 15.65 | 3.18 | 0.91 | 10.11 |
| `link` and `success` | 44.98 | 45.50 | 41.29 | 16.55 |
| `link` and `info` | 14.55 | 15.26 | 12.62 | 11.90 |
| `chart-now` and `chart-limit` | 25.09 | 25.15 | 25.05 | 25.11 |
| `success-soft` and `danger-soft` | 22.20 | 2.24 | 1.79 | 23.88 |
| `success-soft` and `warning-soft` | 14.02 | 5.65 | 7.76 | 22.25 |
| `warning-soft` and `danger-soft` | 11.97 | 7.37 | 6.01 | 2.07 |
| `primary-soft` and `info-soft` | 6.64 | 2.26 | 3.31 | 8.23 |

## Dark: text on surfaces

WCAG 2.2 AA for text of any size: at least 4.5.

| Text | `background` | `nav` | `panel` | `popover` | `sunk` | `hover` | `accent` | `primary-soft` |
|---|---:|---:|---:|---:|---:|---:|---:|---:|
| `foreground` | 16.72 | 15.42 | 15.42 | 14.25 | 16.72 | 14.25 | 12.71 | 14.20 |
| `muted-foreground` | 8.03 | 7.40 | 7.40 | 6.84 | 8.03 | 6.84 | 6.10 | 6.82 |
| `link` | 10.57 | 9.75 | 9.75 | 9.01 | 10.57 | 9.01 | 8.03 | 8.98 |
| `success` | 11.03 | 10.17 | 10.17 | 9.40 | 11.03 | 9.40 | 8.38 | 9.37 |
| `warning` | 10.61 | 9.79 | 9.79 | 9.05 | 10.61 | 9.05 | 8.06 | 9.01 |
| `danger` | 10.23 | 9.43 | 9.43 | 8.72 | 10.23 | 8.72 | 7.77 | 8.69 |
| `info` | 10.85 | 10.00 | 10.00 | 9.25 | 10.85 | 9.25 | 8.24 | 9.21 |
| `frees` | 11.03 | 10.17 | 10.17 | 9.40 | 11.03 | 9.40 | 8.38 | 9.37 |
| `adds` | 7.54 | 6.95 | 6.95 | 6.43 | 7.54 | 6.43 | 5.73 | 6.40 |

## Dark: text on colour

At least 4.5.

| Text | On | Contrast |
|---|---:|---:|
| `primary-foreground` | `primary` | 5.41 |
| `primary-foreground` | `primary-hover` | 7.43 |
| `primary-foreground` | `primary-active` | 9.93 |
| `danger-foreground` | `danger-solid` | 5.46 |
| `danger-foreground` | `danger-solid-hover` | 7.44 |
| `inverse-foreground` | `inverse` | 14.25 |
| `foreground` | `frees-fill` | 8.31 |
| `foreground` | `adds-fill` | 6.19 |
| `success` | `success-soft` | 9.28 |
| `warning` | `warning-soft` | 9.01 |
| `danger` | `danger-soft` | 8.82 |
| `info` | `info-soft` | 9.15 |
| `foreground` | `primary-soft` | 14.20 |
| `muted-foreground` | `primary-soft` | 6.82 |
| `link` | `primary-soft` | 8.98 |
| `foreground` | `success-soft` | 14.06 |
| `muted-foreground` | `success-soft` | 6.75 |
| `link` | `success-soft` | 8.89 |
| `foreground` | `warning-soft` | 14.19 |
| `muted-foreground` | `warning-soft` | 6.81 |
| `link` | `warning-soft` | 8.97 |
| `foreground` | `danger-soft` | 14.42 |
| `muted-foreground` | `danger-soft` | 6.93 |
| `link` | `danger-soft` | 9.12 |
| `foreground` | `info-soft` | 14.10 |
| `muted-foreground` | `info-soft` | 6.77 |
| `link` | `info-soft` | 8.92 |

## Dark: controls, icons and lines of charts

WCAG 2.2 AA for what isn't text: at least 3.

| Colour | `background` | `panel` | `popover` | `sunk` |
|---|---:|---:|---:|---:|
| `input` | 5.46 | 5.03 | 4.65 | 5.46 |
| `ring` | 7.80 | 7.19 | 6.65 | 7.80 |
| `chart-usage` | 7.80 | 7.19 | 6.65 | 7.80 |
| `chart-now` | 12.24 | 11.28 | 10.43 | 12.24 |
| `chart-limit` | 5.46 | 5.03 | 4.65 | 5.46 |
| `chart-bar` | 5.46 | 5.03 | 4.65 | 5.46 |
| `chart-frees` | 10.11 | 9.32 | 8.62 | 10.11 |
| `chart-adds` | 7.54 | 6.95 | 6.43 | 7.54 |
| `success` | 11.03 | 10.17 | 9.40 | 11.03 |
| `warning` | 10.61 | 9.79 | 9.05 | 10.61 |
| `danger` | 10.23 | 9.43 | 8.72 | 10.23 |
| `info` | 10.85 | 10.00 | 9.25 | 10.85 |

## Dark: without a minimum

Lines and areas that only group things, areas that always have a label on or next to them, the edge of a button whose word says what it is, and the text of controls that are off. Nothing depends on seeing them.

| Colour | `background` | `panel` | `popover` | `sunk` |
|---|---:|---:|---:|---:|
| `border` | 1.32 | 1.21 | 1.12 | 1.32 |
| `line` | 2.06 | 1.90 | 1.75 | 2.06 |
| `chart-grid` | 1.32 | 1.21 | 1.12 | 1.32 |
| `chart-area` | 1.18 | 1.09 | 1.00 | 1.18 |
| `frees-fill` | 2.01 | 1.85 | 1.71 | 2.01 |
| `adds-fill` | 2.70 | 2.49 | 2.30 | 2.70 |
| `disabled-foreground` | 3.14 | 2.89 | 2.67 | 3.14 |

## Dark: colours that have to be told apart

The distance (CIEDE2000) as people with each kind of colour blindness see it, simulated after Machado et al. 2009. At least 11. They also differ in a sign, a label or the kind of line.

| Pair | normal | protanopia | deuteranopia | tritanopia |
|---|---:|---:|---:|---:|
| `chart-frees` and `chart-adds` | 49.38 | 15.74 | 15.90 | 60.44 |
| `frees` and `adds` | 45.64 | 18.72 | 18.39 | 55.24 |
| `frees-fill` and `adds-fill` | 41.73 | 12.59 | 20.09 | 49.20 |
| `chart-usage` and `chart-now` | 22.67 | 21.77 | 24.13 | 22.31 |
| `chart-usage` and `frees` | 39.39 | 38.46 | 35.59 | 11.80 |
| `chart-usage` and `adds` | 45.90 | 50.16 | 54.14 | 66.12 |
| `chart-now` and `frees` | 23.97 | 16.30 | 12.64 | 19.25 |
| `chart-now` and `adds` | 30.79 | 31.00 | 29.90 | 26.31 |
| `chart-bar` and `chart-now` | 20.04 | 19.99 | 20.07 | 20.03 |
| `chart-bar` and `chart-frees` | 30.06 | 25.32 | 20.26 | 26.44 |
| `chart-bar` and `chart-adds` | 29.54 | 26.45 | 30.17 | 23.96 |
| `chart-usage` and `chart-frees` | 41.89 | 41.35 | 37.61 | 11.32 |
| `chart-usage` and `chart-bar` | 21.76 | 22.72 | 22.45 | 21.98 |

## Dark: colours that always come with an icon and a word, or with another kind of line

Some of these look alike to some people, or to everybody. That is why none of them may ever stand alone.

| Pair | normal | protanopia | deuteranopia | tritanopia |
|---|---:|---:|---:|---:|
| `success` and `danger` | 47.64 | 6.75 | 6.26 | 49.83 |
| `success` and `warning` | 28.59 | 12.86 | 16.10 | 43.31 |
| `warning` and `danger` | 27.99 | 15.52 | 10.40 | 7.13 |
| `warning` and `adds` | 20.16 | 11.14 | 7.13 | 13.85 |
| `link` and `success` | 33.97 | 32.95 | 29.61 | 8.10 |
| `link` and `info` | 11.54 | 4.65 | 3.16 | 6.85 |
| `chart-now` and `chart-limit` | 20.04 | 19.99 | 20.07 | 20.03 |
| `success-soft` and `danger-soft` | 29.84 | 2.26 | 4.51 | 32.95 |
| `success-soft` and `warning-soft` | 16.35 | 6.31 | 8.44 | 23.87 |
| `warning-soft` and `danger-soft` | 15.48 | 6.87 | 4.01 | 8.04 |
| `primary-soft` and `info-soft` | 9.89 | 5.66 | 5.21 | 1.89 |

No pair misses its minimum.
