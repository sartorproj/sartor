# Design system

Back to the [overview](README.md). Mockups: `70-colours-light`, `71-colours-dark`, `72-components`, `73-components-dark`.

It builds on what the UI has: the tokens in `ui/src/index.css`, and the components on shadcn and Radix. Every mockup uses exactly these tokens, read from [`tokens.json`](tokens.json).

## Colour

### Rules

1. **A colour has one meaning.** Blue is for what you can click or have chosen, and for usage in a chart. Green, amber and red are for states.
2. **A figure gets its colour from what it means, not from its sign.** See below.
3. **Never colour alone.** A state has an icon and a word. A figure has an arrow. An area has a pattern or a label. A line has its own stroke.
4. **The amount of something is its size or its number,** not a shade.

### Tokens

| Token | Use | Light: now | Light: new | Dark: now | Dark: new |
|-|-|-|-|-|-|
| `background` | The page | `#f5f6f8` | same | `#111317` | same |
| `panel` | Cards, tables | `#ffffff` | same | `#191c21` | same |
| `popover` | Menus, dialogs | `#ffffff` | same | `#22262c` | same |
| `sunk` | Menu at the side, code, bars | `#eef0f3` | same | `#22262c` | same |
| `accent` | Hover, selected | `#e3e6eb` | same | `#2d3239` | same |
| `foreground` | Text | `#14171c` | same | `#e9ebee` | same |
| `muted-foreground` | Labels, second lines | `#525a66` | same | `#a7afba` | same |
| `border` | Lines between rows. Decoration | `#dcdfe5` | same | `#2d3239` | same |
| `line` | Edge of a card. Decoration | `#c4c9d2` | same | `#444b55` | same |
| `input` | Edge of fields and buttons | `#868e9b` | **`#77808d`** | `#6d7683` | **`#737c8a`** |
| `primary` | Main button, links, selected | `#1c5bc7` | same | `#86b4ff` | same |
| `primary-foreground` | Text on it | `#ffffff` | same | `#0d1420` | same |
| `primary-soft` | Selected row, step that is next | none | **`#e6eefb`** | none | **`#1f2c44`** |
| `ring` | Keyboard focus | `#1c5bc7` | same | `#86b4ff` | same |
| `good` | State: works, verified | `#10704a` | same | `#62cf9c` | same |
| `good-soft` | Behind it | none | **`#e3f3ec`** | none | **`#17332a`** |
| `warn` | State: needs a look | `#8a5200` | same | `#f0b454` | same |
| `warn-soft` | Behind it | none | **`#fcf0dc`** | none | **`#3a2c14`** |
| `bad` | State: broken, lost | `#b3261e` | same | `#ff938a` | same |
| `bad-soft` | Behind it | none | **`#fbe9e7`** | none | **`#42211f`** |
| `destructive-foreground` | Text on a button that deletes | `#ffffff` | same | `#2a0d0a` | same |
| `info` | A note, waits | `#1c5bc7` | **`#0b628f`** | `#86b4ff` | **`#7cc8f0`** |
| `info-soft` | Behind it | none | **`#e2f0f8`** | none | **`#16303e`** |
| `frees` | Figure: gives something back | none | **`#10704a`** | none | **`#62cf9c`** |
| `adds` | Figure: needs more | none | **`#964309`** | none | **`#ff9351`** |
| `chart-usage` | Usage | `#1c5bc7` | same | `#86b4ff` | **`#7aa2ff`** |
| `chart-now` | Request today, solid | none | **`#14171c`** | none | **`#e9ebee`** |
| `chart-limit` | Limit, dotted | none | **`#6b7380`** | none | **`#8b94a1`** |
| `frees-fill` | Area for it | none | **`#8fd3c4`** | none | **`#1f5f57`** |
| `adds-fill` | Area for it, always striped | none | **`#f7ad74`** | none | **`#8a491f`** |

**These go:**

| Token | Light / dark | Instead |
|-|-|-|
| `card`, `muted`, `secondary`, and the text on them | Copies of others | `panel`, `sunk`, `foreground` |
| `hpa` | `#0b628f` / `#7cc8f0` | `info` has this value now. An autoscaler is a word, not a colour |
| `keda`, `chart-4` | `#6236c4` / `#c3aefb` | The word |
| `vpa` | `#0d6b62` / `#62d3c4` | The word |
| `busiest` | `#9a1fae` / `#e79af5` | `chart-usage`. The average has the same colour, thinner and dashed |
| `chart-1` | `#1c5bc7` / `#86b4ff` | `chart-usage` |
| `destructive` | `#b3261e` / `#ff938a` | `bad` |

`info` was the same blue as `primary`, so a note looked like something to click.

### Figures: freed and added

Today `changeTone()` colours by sign: less is green like "works", more is amber like a warning. [#172](https://github.com/sartorproj/sartor/pull/172) uses it for money, CPU and memory, each by its own sign. That is right where less is better. It goes wrong in one case: a workload that is too small needs more, and the cure looks like a warning.

| | Today | New |
|-|-|-|
| Less is requested, or it costs less | Green, `good` | `frees`, arrow down |
| More is requested, or it costs more | Amber, `warn` | `adds`, arrow up, orange-brown |
| The workload is too small | The same amber as the figure | The **state** has `warn`, an icon and the words *Too small* |
| A change made it worse | | The **state** has `bad` |
| About the same | Grey | Grey, "about the same" |
| Not known | Grey | Grey, a dash |

- **Each figure keeps its own direction,** as in #172. Money can go down while memory goes up.
- **Only changes are coloured.** A price, a request or a total is plain text.
- `frees` has the same value as `good`. It has a name of its own, so that one can change without the other.

### Checks

[`check-colors.mjs`](check-colors.mjs) calculates the contrast of every pair of text and surface, and of every line and icon, in both modes. It also calculates how far colours are apart for three kinds of colour blindness. The result is in [Colour checks](color-checks.md): **no pair misses its minimum.**

| Checked | Minimum | From |
|-|-|-|
| Text | 4.5 to 1 | WCAG 2.2 AA, 1.4.3 |
| Edges of controls, icons, lines in a chart | 3 to 1 | WCAG 2.2 AA, 1.4.11 |
| Two colours in a chart that only colour, stroke and place tell apart | Distance 11 (CIEDE2000) | Our own number. There is no standard for it |

What the script changed:

- **Violet for "adds" was dropped.** With red-green blindness it looked like the blue line for usage.
- **Four shades in the map of savings were dropped.** They failed, and repeated what the size says.
- **Some pairs stay close:** `warn` and `adds`, `warn` and `bad`. The table lists them. That is why rule 3 has no exception.

`border` and `line` are decoration. Nothing depends on seeing them.

## Type

Inter for words, JetBrains Mono for figures that are compared. Both are there today.

| Size / line | Weight | For |
|-|-|-|
| 24 / 32, mono | 600 | The number of a tile |
| 22 / 28 | 600 | Title of a page |
| 16 / 24 | 600 | Title of an empty page, of a panel |
| 14 / 20 | 400, 600 for titles of cards | Text, buttons |
| 13 / 18 | 400 | Tables, second lines |
| 12 / 16 | 500 | Heads of tables, labels, axes |

- Nothing is smaller than 12 px. All sizes are in `rem`, so the browser's setting counts.
- Figures have equal widths (`tabular-nums`) and stand on the right in tables.
- One unit in a row: `4000m → 2100m`, not `4 → 2100m`.

## Space and shape

| | |
|-|-|
| Steps | 4, 8, 12, 16, 20, 24, 32 px |
| Between cards | 16 px |
| In a card | 16 to 20 px |
| Row of a table | At least 44 px |
| Button, field | 32 px. 28 in rows. 44 on touch screens, as today |
| Corners | 8 px cards, 6 px buttons and fields, 4 px bars |
| Width of a page | At most 1,400 px |
| Panel | 480 px, the full width on phones |
| Shadow | Only what lies above something: panel, menu, dialog |

There is one density. About 17 workloads fit on a screen of 1,080 px.

## Icons

Lucide, 16 px, as today. An icon always has a word, except in a button with a known meaning, which then has a label for screen readers and a tooltip. One icon for one meaning:

| Meaning | Icon | Colour |
|-|-|-|
| Broken, out of memory | `OctagonAlert` | `bad` |
| Needs a look, too small | `TriangleAlert` | `warn` |
| Works, right size | `CircleCheck` | `good` |
| Note | `Info` | `info` |
| Set by the deployment | `Lock` | `muted-foreground` |

The shape differs too: an octagon, a triangle, a circle.

## Motion

| | |
|-|-|
| Panel | Slides in, 160 ms |
| Hover, switch | 120 ms |
| A new value in the page | No motion. What changes while you read it is announced, not moved |
| `prefers-reduced-motion` | None of these |

## Components

### Change

| Component today | Change |
|-|-|
| `Pill` | Always icon and word. Tones: neutral, good, warn, bad, info. Autoscalers and GPU become neutral |
| `StatTile`, `StatStrip` | Label, number, unit, one line below. The whole tile is a link if it has one |
| `Page`, `AreaTabs` | Room for one line of explanation, not for a paragraph |
| `DataTable` | No rows that expand. A row can be selected, and opens the panel. On phones a list |
| `FilterBar`, `FilterSelect` | The state filter comes first. The rest is in *More filters* |
| `Banner`, `Urgent` | One component, *Note*: info, warn, bad, with at most one button |
| `State` | Keeps its eight kinds. One sentence and one button each |
| `FormField`, `TextField` | Gets *secret*, *locked*, *tested* |
| `Steps` | Also for the progress of a change, in a row of a table |
| `Timeline` | Its rows become tracks below the chart for usage |
| `NetSavings`, `ValueChange` | Use *Figure* |
| Button | Same variants. `link` and `ghost` only inside of text and toolbars |

### Add

| Component | For | Variants | States |
|-|-|-|-|
| **Panel at the side** | Details beside a list | | Open, loading, failed, not there any more. Focus moves in, Tab stays in, Esc closes, focus goes back |
| **State filter** | One state out of several, with counts | | Chosen, zero (stays visible, can't be chosen), count not known |
| **Figure** | A change of a value | Frees, adds | Same, not known |
| **Now and recommended** | Two bars for one value | In a row, on a page | Same, no recommendation |
| **Chart for usage** | Usage with both requests and events. One measured line at a time, and a switch for the rest | CPU, memory | Loading, no data, gap (striped), nobody recorded (striped, with words) |
| **Event track** | What happened, on the axis of the chart | Single, group | Selected. Arrow keys go through the events |
| **From now to recommended** | Requested, freed, added, recommended | Money, CPU, memory | No prices |
| **Map of savings** | Where the money is | | Chosen. The rest is one tile, *Other*. A table for screen readers |
| **Chain** | How a value was calculated | | A step without effect is grey, and says so |
| **Order** | Defaults, policies, exceptions | | One is highlighted |
| **Secret field** | A value that is only entered | | Empty, saved, replacing, must be entered again |
| **Locked value** | Set by the deployment | Value, secret | With and without the right to move it |
| **Test result** | Connection, sign-in | | Running, worked, one of the fixed reasons, out of date after a change |
| **Bar for a decision** | Approve, save | | Ready, not allowed (says who can), values changed |

### Remove

| Component | Why |
|-|-|
| `ApiCall`, `CodeBlock` on product pages | Commands are in the documentation. `CodeBlock` stays for adding a cluster and for YAML |
| Rows that expand in `WorkloadTable`, `FollowedTable`, `NotFollowedTable`, `GPUTables`, `AuditEvents` | The panel |
| Boxes that open in `PolicyForm`, `PolicyPreview`, `EvidencePanels`, `SignalsPanel`, `ScalingForecastCard` | Shown, or behind a button with its own page or panel |
| `NetSavings` in its long form, `AnalyticsNotes`, `PricingNote`, `RunningTimeNote` | One line with a link to the documentation |
| `TailoringStatusCell` | Nothing uses it today, except its own test |

Two places keep something that opens: the long original text of an error, and a menu. Neither hides what a decision needs.

## Words

- Short sentences, everyday words. Say what happens: "Opens a pull request".
- The button says what it does: *Approve*, *Save and turn on*. Three dots mean that something is asked first.
- The reason why something doesn't work stands on the page, never only in a tooltip.
- One name for one thing:

| Use | Not |
|-|-|
| Workload | Tailoring, target |
| Too small, too large | Underprovisioned, overprovisioned |
| Change | Cut, proposal, write |
| Exception | Override |
| A month | /mo, est. monthly |
