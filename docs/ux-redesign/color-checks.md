# Colour checks

Made by [`check-colors.mjs`](check-colors.mjs) from [`tokens.json`](tokens.json). Don't edit it by hand.

## Light: text on surfaces

WCAG 2.2 AA for text of any size: at least 4.5.

| Text | `background` | `nav` | `panel` | `popover` | `sunk` | `hover` | `accent` | `selected` |
|---|---:|---:|---:|---:|---:|---:|---:|---:|
| `foreground` | 17.61 | 16.88 | 17.61 | 17.61 | 16.26 | 16.26 | 15.46 | 16.23 |
| `muted-foreground` | 6.01 | 5.77 | 6.01 | 6.01 | 5.55 | 5.55 | 5.28 | 5.54 |
| `link` | 5.88 | 5.64 | 5.88 | 5.88 | 5.43 | 5.43 | 5.16 | 5.42 |
| `success` | 7.26 | 6.96 | 7.26 | 7.26 | 6.70 | 6.70 | 6.37 | 6.69 |
| `warning` | 6.69 | 6.41 | 6.69 | 6.69 | 6.18 | 6.18 | 5.87 | 6.17 |
| `danger` | 7.20 | 6.90 | 7.20 | 7.20 | 6.65 | 6.65 | 6.32 | 6.64 |
| `frees` | 7.26 | 6.96 | 7.26 | 7.26 | 6.70 | 6.70 | 6.37 | 6.69 |
| `adds` | 5.15 | 4.94 | 5.15 | 5.15 | 4.76 | 4.76 | 4.52 | 4.75 |

## Light: text on colour

At least 4.5.

| Text | On | Contrast |
|---|---:|---:|
| `primary-foreground` | `primary` | 17.61 |
| `primary-foreground` | `primary-hover` | 11.07 |
| `primary-foreground` | `primary-active` | 20.15 |
| `danger-foreground` | `danger-solid` | 6.55 |
| `danger-foreground` | `danger-solid-hover` | 7.20 |
| `inverse-foreground` | `inverse` | 17.61 |
| `success` | `success-soft` | 6.25 |
| `warning` | `warning-soft` | 5.68 |
| `danger` | `danger-soft` | 6.09 |
| `foreground` | `selected` | 16.23 |
| `muted-foreground` | `selected` | 5.54 |
| `link` | `selected` | 5.42 |
| `foreground` | `success-soft` | 15.16 |
| `muted-foreground` | `success-soft` | 5.18 |
| `link` | `success-soft` | 5.06 |
| `foreground` | `warning-soft` | 14.94 |
| `muted-foreground` | `warning-soft` | 5.10 |
| `link` | `warning-soft` | 4.99 |
| `foreground` | `danger-soft` | 14.89 |
| `muted-foreground` | `danger-soft` | 5.09 |
| `link` | `danger-soft` | 4.97 |

## Light: controls, icons and lines of charts

WCAG 2.2 AA for what isn't text: at least 3.

| Colour | `background` | `panel` | `popover` | `sunk` |
|---|---:|---:|---:|---:|
| `input` | 3.41 | 3.41 | 3.41 | 3.15 |
| `ring` | 3.55 | 3.55 | 3.55 | 3.28 |
| `chart-usage` | 3.55 | 3.55 | 3.55 | 3.28 |
| `chart-requested` | 17.61 | 17.61 | 17.61 | 16.26 |
| `chart-limit` | 3.41 | 3.41 | 3.41 | 3.15 |
| `chart-bar` | 3.41 | 3.41 | 3.41 | 3.15 |
| `chart-frees` | 5.20 | 5.20 | 5.20 | 4.80 |
| `chart-adds` | 3.35 | 3.35 | 3.35 | 3.10 |
| `success-mark` | 5.69 | 5.69 | 5.69 | 5.25 |
| `warning-mark` | 3.46 | 3.46 | 3.46 | 3.19 |
| `danger-mark` | 4.00 | 4.00 | 4.00 | 3.70 |

## Light: without a minimum

Lines and areas that only group things, areas that always have a label on or next to them, the edge of a button whose word says what it is, and the text of controls that are off. Nothing depends on seeing them.

| Colour | `background` | `panel` | `popover` | `sunk` |
|---|---:|---:|---:|---:|
| `border` | 1.22 | 1.22 | 1.22 | 1.13 |
| `line` | 1.51 | 1.51 | 1.51 | 1.40 |
| `chart-grid` | 1.22 | 1.22 | 1.22 | 1.13 |
| `chart-area` | 1.08 | 1.08 | 1.08 | 1.00 |
| `chart-track` | 1.14 | 1.14 | 1.14 | 1.05 |
| `disabled-foreground` | 2.52 | 2.52 | 2.52 | 2.33 |

## Light: colours that have to be told apart

The distance (CIEDE2000) as people with each kind of colour blindness see it, simulated after Machado et al. 2009. At least 11. They also differ in a sign, a label or the kind of line.

| Pair | normal | protanopia | deuteranopia | tritanopia |
|---|---:|---:|---:|---:|
| `chart-frees` and `chart-adds` | 52.96 | 11.05 | 23.55 | 59.74 |
| `frees` and `adds` | 48.51 | 11.09 | 20.69 | 54.54 |
| `chart-usage` and `chart-requested` | 44.43 | 46.60 | 42.49 | 47.40 |
| `chart-usage` and `frees` | 38.89 | 41.00 | 37.61 | 23.02 |
| `chart-usage` and `adds` | 50.61 | 49.51 | 50.60 | 57.31 |
| `chart-requested` and `frees` | 30.13 | 25.01 | 20.88 | 29.57 |
| `chart-requested` and `adds` | 38.51 | 31.95 | 38.86 | 38.09 |
| `chart-bar` and `chart-requested` | 39.56 | 39.49 | 39.61 | 39.55 |
| `chart-bar` and `chart-frees` | 26.29 | 16.60 | 16.31 | 26.69 |
| `chart-bar` and `chart-adds` | 26.65 | 22.83 | 23.90 | 26.26 |
| `chart-usage` and `chart-frees` | 37.20 | 38.67 | 36.17 | 14.23 |
| `chart-usage` and `chart-bar` | 23.39 | 21.31 | 23.96 | 24.57 |

## Light: colours that always come with an icon and a word, or with another kind of line

Some of these look alike to some people, or to everybody. That is why none of them may ever stand alone.

| Pair | normal | protanopia | deuteranopia | tritanopia |
|---|---:|---:|---:|---:|
| `success` and `danger` | 59.80 | 8.32 | 13.60 | 55.30 |
| `success` and `warning` | 34.38 | 10.10 | 15.28 | 44.77 |
| `warning` and `danger` | 27.78 | 10.92 | 2.38 | 13.34 |
| `warning` and `adds` | 15.08 | 3.72 | 8.46 | 11.41 |
| `warning-mark` and `chart-adds` | 14.92 | 2.82 | 2.30 | 7.17 |
| `success-mark` and `danger-mark` | 65.07 | 1.30 | 20.51 | 62.95 |
| `success-mark` and `warning-mark` | 41.07 | 15.43 | 24.98 | 51.65 |
| `warning-mark` and `danger-mark` | 31.76 | 15.73 | 5.87 | 12.33 |
| `link` and `success` | 32.27 | 33.21 | 31.13 | 8.69 |
| `chart-requested` and `chart-limit` | 39.56 | 39.49 | 39.61 | 39.55 |
| `success-soft` and `danger-soft` | 23.54 | 2.87 | 1.32 | 25.16 |
| `success-soft` and `warning-soft` | 16.74 | 4.58 | 7.10 | 24.13 |
| `warning-soft` and `danger-soft` | 10.03 | 6.91 | 5.82 | 1.57 |
| `selected` and `success-soft` | 12.11 | 9.00 | 7.63 | 5.84 |

## Dark: text on surfaces

WCAG 2.2 AA for text of any size: at least 4.5.

| Text | `background` | `nav` | `panel` | `popover` | `sunk` | `hover` | `accent` | `selected` |
|---|---:|---:|---:|---:|---:|---:|---:|---:|
| `foreground` | 15.97 | 16.46 | 15.41 | 14.38 | 14.90 | 14.90 | 12.38 | 13.19 |
| `muted-foreground` | 7.74 | 7.98 | 7.47 | 6.97 | 7.23 | 7.23 | 6.01 | 6.40 |
| `link` | 10.65 | 10.98 | 10.28 | 9.59 | 9.94 | 9.94 | 8.26 | 8.80 |
| `success` | 12.44 | 12.82 | 12.00 | 11.20 | 11.61 | 11.61 | 9.64 | 10.27 |
| `warning` | 10.88 | 11.22 | 10.51 | 9.80 | 10.16 | 10.16 | 8.44 | 8.99 |
| `danger` | 10.58 | 10.90 | 10.21 | 9.52 | 9.87 | 9.87 | 8.20 | 8.73 |
| `frees` | 12.44 | 12.82 | 12.00 | 11.20 | 11.61 | 11.61 | 9.64 | 10.27 |
| `adds` | 9.48 | 9.77 | 9.15 | 8.54 | 8.85 | 8.85 | 7.35 | 7.83 |

## Dark: text on colour

At least 4.5.

| Text | On | Contrast |
|---|---:|---:|
| `primary-foreground` | `primary` | 16.57 |
| `primary-foreground` | `primary-hover` | 18.87 |
| `primary-foreground` | `primary-active` | 12.46 |
| `danger-foreground` | `danger-solid` | 6.55 |
| `danger-foreground` | `danger-solid-hover` | 7.20 |
| `inverse-foreground` | `inverse` | 14.38 |
| `success` | `success-soft` | 10.04 |
| `warning` | `warning-soft` | 8.91 |
| `danger` | `danger-soft` | 8.78 |
| `foreground` | `selected` | 13.19 |
| `muted-foreground` | `selected` | 6.40 |
| `link` | `selected` | 8.80 |
| `foreground` | `success-soft` | 12.90 |
| `muted-foreground` | `success-soft` | 6.25 |
| `link` | `success-soft` | 8.60 |
| `foreground` | `warning-soft` | 13.07 |
| `muted-foreground` | `warning-soft` | 6.34 |
| `link` | `warning-soft` | 8.72 |
| `foreground` | `danger-soft` | 13.26 |
| `muted-foreground` | `danger-soft` | 6.43 |
| `link` | `danger-soft` | 8.85 |

## Dark: controls, icons and lines of charts

WCAG 2.2 AA for what isn't text: at least 3.

| Colour | `background` | `panel` | `popover` | `sunk` |
|---|---:|---:|---:|---:|
| `input` | 4.18 | 4.04 | 3.77 | 3.90 |
| `ring` | 7.73 | 7.47 | 6.97 | 7.22 |
| `chart-usage` | 7.73 | 7.47 | 6.97 | 7.22 |
| `chart-requested` | 17.17 | 16.57 | 15.46 | 16.02 |
| `chart-limit` | 5.73 | 5.53 | 5.16 | 5.35 |
| `chart-bar` | 4.18 | 4.04 | 3.77 | 3.90 |
| `chart-frees` | 12.44 | 12.00 | 11.20 | 11.61 |
| `chart-adds` | 7.53 | 7.26 | 6.78 | 7.02 |
| `success-mark` | 9.66 | 9.33 | 8.70 | 9.02 |
| `warning-mark` | 9.91 | 9.56 | 8.92 | 9.25 |
| `danger-mark` | 6.73 | 6.49 | 6.06 | 6.28 |

## Dark: without a minimum

Lines and areas that only group things, areas that always have a label on or next to them, the edge of a button whose word says what it is, and the text of controls that are off. Nothing depends on seeing them.

| Colour | `background` | `panel` | `popover` | `sunk` |
|---|---:|---:|---:|---:|
| `border` | 1.29 | 1.24 | 1.16 | 1.20 |
| `line` | 1.77 | 1.71 | 1.59 | 1.65 |
| `chart-grid` | 1.20 | 1.16 | 1.08 | 1.12 |
| `chart-area` | 1.21 | 1.17 | 1.09 | 1.13 |
| `chart-track` | 1.20 | 1.16 | 1.08 | 1.12 |
| `disabled-foreground` | 4.18 | 4.04 | 3.77 | 3.90 |

## Dark: colours that have to be told apart

The distance (CIEDE2000) as people with each kind of colour blindness see it, simulated after Machado et al. 2009. At least 11. They also differ in a sign, a label or the kind of line.

| Pair | normal | protanopia | deuteranopia | tritanopia |
|---|---:|---:|---:|---:|
| `chart-frees` and `chart-adds` | 48.45 | 20.17 | 18.01 | 57.82 |
| `frees` and `adds` | 42.89 | 11.59 | 11.97 | 52.26 |
| `chart-usage` and `chart-requested` | 28.69 | 25.03 | 29.71 | 30.66 |
| `chart-usage` and `frees` | 34.30 | 35.24 | 34.08 | 11.96 |
| `chart-usage` and `adds` | 44.48 | 38.03 | 44.56 | 53.61 |
| `chart-requested` and `frees` | 24.14 | 14.29 | 12.18 | 24.81 |
| `chart-requested` and `adds` | 26.27 | 23.83 | 22.74 | 27.68 |
| `chart-bar` and `chart-requested` | 34.82 | 34.86 | 34.79 | 34.83 |
| `chart-bar` and `chart-frees` | 35.67 | 31.39 | 27.91 | 36.48 |
| `chart-bar` and `chart-adds` | 29.55 | 23.22 | 28.64 | 29.49 |
| `chart-usage` and `chart-frees` | 34.30 | 35.24 | 34.08 | 11.96 |
| `chart-usage` and `chart-bar` | 27.50 | 27.19 | 26.48 | 30.72 |

## Dark: colours that always come with an icon and a word, or with another kind of line

Some of these look alike to some people, or to everybody. That is why none of them may ever stand alone.

| Pair | normal | protanopia | deuteranopia | tritanopia |
|---|---:|---:|---:|---:|
| `success` and `danger` | 49.25 | 9.29 | 5.04 | 51.35 |
| `success` and `warning` | 32.98 | 11.53 | 14.24 | 47.33 |
| `warning` and `danger` | 23.27 | 14.09 | 9.69 | 4.84 |
| `warning` and `adds` | 12.89 | 6.78 | 4.26 | 5.49 |
| `warning-mark` and `chart-adds` | 16.37 | 10.58 | 7.03 | 8.40 |
| `success-mark` and `danger-mark` | 66.05 | 17.74 | 10.28 | 67.86 |
| `success-mark` and `warning-mark` | 39.83 | 12.87 | 17.00 | 54.89 |
| `warning-mark` and `danger-mark` | 32.38 | 20.25 | 11.11 | 14.77 |
| `link` and `success` | 29.57 | 30.66 | 28.77 | 6.16 |
| `chart-requested` and `chart-limit` | 26.65 | 26.69 | 26.62 | 26.64 |
| `success-soft` and `danger-soft` | 31.67 | 2.73 | 3.94 | 34.53 |
| `success-soft` and `warning-soft` | 19.99 | 5.05 | 7.67 | 27.86 |
| `warning-soft` and `danger-soft` | 12.83 | 6.33 | 3.79 | 6.17 |
| `selected` and `success-soft` | 14.00 | 12.92 | 12.10 | 2.19 |

No pair misses its minimum.
