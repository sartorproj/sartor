# Design system

Back to the [overview](README.md). Mockups: `70-colours-light`, `71-colours-dark`, `72-components`, `73-components-dark`.

It builds on what the UI has: Tailwind and its tokens in `ui/src/index.css`, and the components on shadcn and Radix. Every mockup uses only these tokens, read from [`tokens.json`](tokens.json).

## The look

Calm, dense and easy to read. What does that:

1. **Weight shows what matters.** One filled button on a page. Other actions have a light edge, or are links in a row that line up on the right.
2. **Space and surfaces group things, not boxes.** The page is light grey, a card is white with a hairline and a small shadow. No line below the title of a card, and no box inside a box: a block inside a card is `sunk`.
3. **Tints are small, and mean that somebody should look.** *Out of memory* and *Too small* have one. *Too large* and *Right size* are an icon and a word. So a table with 20 rows shows its three problems at once.
4. **Things that belong together are in one place.** Search and filters of a table are in the card of the table. The figures of a panel are in one block.
5. **Columns line up.** Figures stand on the right, or on the same arrow. Icons of states stand below each other, with and without a tint.
6. **A field is as wide as its value needs.** A form is at most 720 px wide.
7. **Figures are in the font of the text.** Inter has figures of equal width. A monospace font is only for code.

## Colour

### Rules

1. **A colour has one meaning.** Blue is for what you can click or have chosen, and for usage in a chart. Green, amber and red are for states.
2. **A figure gets its colour from what it means, not from its sign.** See [below](#figures-freed-and-added).
3. **Never colour alone.** A state has an icon and a word. A figure has an arrow. An area has a pattern or a label. A line has its own stroke.
4. **The amount of something is its size or its number,** not a shade.

### Palette

There are two layers. The palette has ramps from light to dark with even steps (OKLCH). Components never use it directly.

| Ramp | Steps | For |
|-|-|-|
| `neutral` | 0, 25, 50, 100, 150, 200, 300, 400, 500, 600, 700, 800, 850, 900, 925, 950 | Surfaces, text, lines. Very slightly blue |
| `blue` | 50, 100, 200, 300, 400, 500, 600, 700, 800, 900, 950 | What can be clicked or is chosen, and usage in charts |
| `green` | 50, 100, 200, 300, 400, 500, 600, 700, 800, 900, 950 | Success, freed |
| `amber` | 50, 100, 200, 300, 400, 500, 600, 700, 800, 900, 950 | Warning |
| `red` | 50, 100, 200, 300, 400, 500, 600, 700, 800, 900, 950 | Danger |
| `sky` | 50, 100, 200, 300, 400, 500, 600, 700, 800, 900, 950 | Info |
| `orange` | 50, 100, 200, 300, 400, 500, 600, 700, 800, 900, 950 | Added |

### Tokens

Components use only these. A theme is a list of references into the palette, so a new theme changes one list.

**Surfaces**

| Token | For | Light | Dark |
|-|-|-|-|
| `background` | The page | `neutral.50` `#f5f6f8` | `neutral.950` `#0f1115` |
| `nav` | Menu at the side | `neutral.100` `#f0f1f3` | `neutral.925` `#181a1e` |
| `panel` | Cards, tables, fields | `neutral.0` `#ffffff` | `neutral.925` `#181a1e` |
| `popover` | Panel at the side, menus, dialogs | `neutral.0` `#ffffff` | `neutral.900` `#1f2126` |
| `sunk` | A block inside a card, code, a locked field, track of a bar | `neutral.100` `#f0f1f3` | `neutral.950` `#0f1115` |
| `hover` | Row or button under the pointer | `neutral.50` `#f5f6f8` | `neutral.900` `#1f2126` |
| `accent` | Pressed, chosen in a menu, search, track of a switch, neutral badge and icon tile | `neutral.150` `#ebeced` | `neutral.850` `#282a2f` |
| `inverse` | Tooltip | `neutral.900` `#1f2126` | `neutral.100` `#f0f1f3` |

**Text**

| Token | For | Light | Dark |
|-|-|-|-|
| `foreground` | Text | `neutral.900` `#1f2126` | `neutral.100` `#f0f1f3` |
| `muted-foreground` | Labels, second lines | `neutral.600` `#606369` | `neutral.400` `#a6a9b0` |
| `disabled-foreground` | A control that is off | `neutral.400` `#a6a9b0` | `neutral.600` `#606369` |
| `inverse-foreground` | Text on `inverse` | `neutral.0` `#ffffff` | `neutral.900` `#1f2126` |
| `link` | Links, actions in a row, chosen filter | `blue.600` `#2c60e2` | `blue.300` `#a5c2fe` |

**Lines**

| Token | For | Light | Dark |
|-|-|-|-|
| `border` | Between rows and groups | `neutral.150` `#ebeced` | `neutral.850` `#282a2f` |
| `line` | Edge of a button and of a choice | `neutral.300` `#cdd0d7` | `neutral.700` `#45484d` |
| `input` | Edge of a field, a checkbox, a switch | `neutral.500` `#878a90` | `neutral.500` `#878a90` |
| `ring` | Keyboard focus | `blue.600` `#2c60e2` | `blue.400` `#7ba5ff` |

**Main action and selection**

| Token | For | Light | Dark |
|-|-|-|-|
| `primary` | Filled button, chosen step | `blue.600` `#2c60e2` | `blue.600` `#2c60e2` |
| `primary-hover` | Under the pointer | `blue.700` `#1f4cbd` | `blue.700` `#1f4cbd` |
| `primary-active` | Pressed | `blue.800` `#24407f` | `blue.800` `#24407f` |
| `primary-foreground` | Text on them | `neutral.0` `#ffffff` | `neutral.0` `#ffffff` |
| `primary-soft` | Selected row, next step, chosen filter | `blue.50` `#f1f6ff` | `blue.950` `#152139` |

**States**

| Token | For | Light | Dark |
|-|-|-|-|
| `success` | Works, verified | `green.700` `#006842` | `green.300` `#8dd5ae` |
| `success-soft` | Behind it | `green.100` `#ddf3e6` | `green.950` `#13261c` |
| `warning` | Needs a look | `amber.700` `#765600` | `amber.300` `#e4bd6c` |
| `warning-soft` | Behind it | `amber.100` `#f8ebd3` | `amber.950` `#2a200a` |
| `danger` | Broken, lost | `red.700` `#a61d23` | `red.300` `#ffa8a1` |
| `danger-soft` | Behind it | `red.100` `#fee7e4` | `red.950` `#341816` |
| `info` | A note, waits | `sky.700` `#046082` | `sky.300` `#89cdf0` |
| `info-soft` | Behind it | `sky.100` `#dbf1fc` | `sky.950` `#12242e` |
| `danger-solid` | Button that deletes | `red.600` `#c72d31` | `red.600` `#c72d31` |
| `danger-solid-hover` | Under the pointer, pressed | `red.700` `#a61d23` | `red.700` `#a61d23` |
| `danger-foreground` | Text on them | `neutral.0` `#ffffff` | `neutral.0` `#ffffff` |

**Meaning of a change**

| Token | For | Light | Dark |
|-|-|-|-|
| `frees` | Figure: gives something back | `green.700` `#006842` | `green.300` `#8dd5ae` |
| `adds` | Figure: needs more | `orange.700` `#924200` | `orange.400` `#ee8a4d` |
| `frees-fill` | Area for it | `green.200` `#bbe6cd` | `green.800` `#165036` |
| `adds-fill` | Area for it, always striped | `orange.300` `#fcae82` | `orange.700` `#924200` |

**Charts**

| Token | For | Light | Dark |
|-|-|-|-|
| `chart-usage` | Usage, solid line | `blue.600` `#2c60e2` | `blue.400` `#7ba5ff` |
| `chart-area` | Below that line | `blue.100` `#e4edfe` | `blue.950` `#152139` |
| `chart-now` | Request today, solid. Recommended total | `neutral.700` `#45484d` | `neutral.300` `#cdd0d7` |
| `chart-limit` | Limit, dotted | `neutral.500` `#878a90` | `neutral.500` `#878a90` |
| `chart-bar` | Bar for what is requested or needed | `neutral.500` `#878a90` | `neutral.500` `#878a90` |
| `chart-frees` | Bar for what can be freed | `green.500` `#159e69` | `green.400` `#6bd19e` |
| `chart-adds` | Bar for what has to be added, always striped | `orange.500` `#d46717` | `orange.400` `#ee8a4d` |
| `chart-grid` | Grid | `neutral.150` `#ebeced` | `neutral.850` `#282a2f` |

In the dark theme a surface gets lighter the higher it lies, because a shadow is hard to see there. Filled buttons keep the same blue in both themes. Text and lines get a lighter one.

### From today's tokens

| Today | New |
|-|-|
| `good`, `warn`, `bad` | `success`, `warning`, `danger`, each with a `-soft` |
| `primary` for buttons and links | `primary` for buttons, `link` for text. In the dark theme they need different blues |
| `destructive`, `destructive-foreground` | `danger-solid`, `danger-foreground` |
| `card`, `muted`, `secondary`, and the text on them | `panel`, `sunk`, `foreground`. They are copies today |
| `info`, the same blue as `primary` | A blue-green of its own. A note looked like something to click |
| `hpa`, `vpa`, `keda`, `chart-4` | They go. An autoscaler is a word, not a colour |
| `busiest`, `chart-1` | `chart-usage`. The average has the same colour, thinner and dashed |
| `sunk` for the menu at the side | `nav` |
| None | `hover`, `primary-hover`, `primary-active`, `primary-soft`, `disabled-foreground`, `frees`, `adds`, the rest of the charts |

### Figures: freed and added

Today `changeTone()` colours by sign: less is green like "works", more is amber like a warning. [#172](https://github.com/sartorproj/sartor/pull/172) uses it for money, CPU and memory, each by its own sign. That is right where less is better. It goes wrong in one case: a workload that is too small needs more, and the cure looks like a warning.

| | Today | New |
|-|-|-|
| Less is requested, or it costs less | Green, `good` | `frees`, arrow down |
| More is requested, or it costs more | Amber, `warn` | `adds`, arrow up, orange-brown |
| The workload is too small | The same amber as the figure | The **state** has `warning`, an icon and the words *Too small* |
| A change made it worse | | The **state** has `danger` |
| About the same | Grey | Grey, "about the same" |
| Not known | Grey | Grey, a dash |

- **Each figure keeps its own direction,** as in #172. Money can go down while memory goes up.
- **Only changes are coloured.** A price, a request or a total is plain text. In a row of tiles, at most the one that counts most has a colour.
- `frees` has the same value as `success`. It has a name of its own, so that one can change without the other.

### Checks

[`check-colors.mjs`](check-colors.mjs) calculates the contrast of every pair that the components use, in both themes: text on each surface and each tint, the states of buttons, edges of fields, icons, lines and bars of charts. It also calculates how far colours are apart for three kinds of colour blindness. The result is in [Colour checks](color-checks.md): **no pair misses its minimum.**

| Checked | Minimum | From |
|-|-|-|
| Text | 4.5 to 1 | WCAG 2.2 AA, 1.4.3 |
| Edges of fields, focus, icons, lines and bars in a chart | 3 to 1 | WCAG 2.2 AA, 1.4.11 |
| Two colours that only colour, stroke and place tell apart | Distance 11 (CIEDE2000) | Our own number. There is no standard for it |

- **Without a minimum:** `border`, `line`, `chart-grid`, `chart-area`, and the text of controls that are off. WCAG asks for none there: they group things, or their word says what they are. `frees-fill` and `adds-fill` always have a label on or next to them.
- **Some pairs stay close,** for example `warning` and `adds`, or the tints of success and danger with red-green blindness. The result lists them. That is why rule 3 has no exception.
- The script runs by itself, so it can become a test when the tokens are in the UI.

## Type

Inter for everything, JetBrains Mono for code. Both are in the UI today, are served by Sartor itself, and may be shipped (SIL Open Font License 1.1). Inter needs its version with optical sizes (`@fontsource-variable/inter/opsz.css`, in the same package), which makes titles tighter and small text wider.

| Token | Size / line | Weight | For |
|-|-|-|-|
| `caption` | 12 / 16 | 500 | Heads of tables, labels, axes, badges |
| `small` | 13 / 20 | 400, 500 | Tables, buttons, fields, second lines |
| `body` | 14 / 20 | 400, 500 | Text, names in lists |
| `heading` | 15 / 24 | 600 | Title of a card |
| `subtitle` | 17 / 24 | 600 | Title of the panel at the side |
| `title` | 22 / 28 | 600 | Title of a page |
| `figure` | 26 / 32 | 600 | The number of a tile |

- Three weights: 400 for text, 500 for names, labels and buttons, 600 for titles and the one figure that counts.
- Nothing is smaller than 12 px. In the UI all sizes are in `rem`, so the browser's setting counts.
- Figures have equal widths (`tabular-nums`) where they are compared. Names don't, because it makes their hyphens wide.
- One unit in a row: `4000m → 2100m`, not `4 → 2100m`.

## Space, size, corners

| | |
|-|-|
| `space` | 2, 4, 6, 8, 12, 16, 20, 24, 32, 40, 48 px. Each is named after its size |
| Between cards | 16 |
| In a card | 20 at the sides, 16 above and below. 16 on phones |
| `size.control` | 32 for buttons and filters, 28 (`control-sm`) in rows |
| `size.field` | 36 for fields of a form |
| `size.row` | A row of a table, at least 44 |
| `size.touch` | 44 for everything that can be tapped on a touch screen, as today |
| `size.nav`, `drawer`, `form`, `page` | 232, 480, 720, 1,240 at most |
| `radius` | `sm` 4 checkbox, `md` 6 small button, `lg` 8 button, field, message, `xl` 12 card, panel, dialog, `full` badge |

There is one density. About 17 workloads fit on a screen of 1,080 px.

## Elevation

Each level is a hairline and a shadow in one token, so nothing needs a border as well.

| Level | For | Light | Dark |
|-|-|-|-|
| 0 | The page, a block inside a card | No shadow | No shadow |
| `1` | Card | Almost none | Hairline |
| `2` | The chosen part of a switch | Small | Small |
| `3` | Menu, bar for a decision | Soft | Darker |
| `4` | Panel at the side, dialog | Wide | Darkest |

## Icons

Lucide, 16 px, as today. An icon always has a word, except in a button with a known meaning, which then has a label for screen readers and a tooltip. One icon for one meaning:

| Meaning | Icon | Colour |
|-|-|-|
| Broken, out of memory | `OctagonAlert` | `danger` |
| Needs a look, too small | `TriangleAlert` | `warning` |
| Works, right size | `CircleCheck` | `success` |
| Note | `Info` | `info` |
| Set by the deployment | `Lock` | `muted-foreground` |

The shape differs too: an octagon, a triangle, a circle. In a list each row may start with an icon on a tile of 32 px. The tile has a tint only if somebody should act.

Going somewhere is a link with an arrow (*See them*). Doing something is a button (*Connect*).

## Motion

| | |
|-|-|
| `fast`, 120 ms | Hover, switch |
| `panel`, 180 ms | Panel slides in |
| A new value in the page | No motion. What changes while you read it is announced, not moved |
| `prefers-reduced-motion` | None of these |

## States of every component

| State | Looks like |
|-|-|
| Hover | One step darker: `hover`, `accent`, or `primary-hover`. An edge gets darker too |
| Focus by keyboard | A ring of 2 px in `ring`, 2 px away. A field has it directly on its edge |
| Pressed | `accent`, `primary-active` |
| Chosen | `primary-soft` and `link`, and an edge, a tick or a bar at the side. Never the colour alone |
| Not possible | `sunk` and `disabled-foreground`. The reason stands next to it |
| Working | A spinner before the word. The word and the width stay |
| Error | Edge in `danger`, and a sentence with an icon below |
| Loading | Grey bars with the shape of what comes |
| Empty | Icon, one title, one sentence, one button |
| Failed | The same form as empty, with *Try again* |

## Components

### Change

| Component today | Change of its look | Change of what it does |
|-|-|-|
| Button (`ui/button`) | 32 high, corners 8, weight 500. Light edge instead of a dark one. Hover, pressed and working for each kind | Six kinds: main, second, quiet, link, risky, deletes. One main button on a page |
| `Page`, `AreaTabs`, `ui/tabs` | Title 22. Tabs with a line of 2 px, counts in a soft badge | Room for one line of explanation, not for a paragraph |
| `Layout` | Menu on `nav`, over the whole height. The chosen entry is a white tile (a lighter one in the dark theme) with a blue icon. Counts are soft | Groups with names |
| `NavBadge` | Blue on `primary-soft` | |
| `DataTable`, `ui/table` | No line around. Head 12 px. Rows of 44 with two lines, tint for hover and selected | No rows that expand. A row can be selected, and opens the panel. On phones a list |
| `FilterBar`, `FilterSelect`, `SearchField` | In the card of the table, one row | The state filter comes first. The rest is in *More filters* |
| `Pill`, `ui/badge` | 12 px, round. Tint only when somebody should act | Always icon and word. Neutral, success, warning, danger, info. Autoscalers and GPU become neutral |
| `StatTile`, `StatStrip` | One card with thin lines between the figures, instead of one card each | Label, number, unit, one line below |
| `Banner`, `Urgent` | One component, *Message*: a white card with the icon on a tinted tile, and a small button on the right. Inside of a card it has an edge instead of a shadow | Four tones and neutral, at most one button, except in a summary |
| `State` | Icon on a tile, one title, one sentence, one button | Keeps its eight kinds |
| `FormField`, `TextField`, `ui/input`, `ui/select` | 36 high, corners 8, label above, help below | Gets *secret*, *locked*, *tested*, *unit* |
| `Choice`, `SettingRow` | The whole card can be clicked. Chosen: blue edge and tint | One sentence each |
| `ui/switch`, checkbox, radio | 16 px boxes, switch of 32 by 20, tick and dot | |
| `Steps` | Four short bars with words | Also for the progress of a change, in a row of a table |
| `Timeline` | Its rows become tracks below the chart for usage | |
| `NetSavings`, `ValueChange` | Use *Figure* | |
| `ui/dialog`, `ui/dropdown-menu`, `ui/popover`, `ui/tooltip` | `elevation` instead of borders, corners 12, 8 and 6 | A tooltip never has anything that is needed for a decision |
| `SearchDialog` | Its button is a quiet field at the top left | |

### Add

| Component | For | Variants | States |
|-|-|-|-|
| **Panel at the side** | Details beside a list | Full width on phones | Open, loading, failed, not there any more. Focus moves in, Tab stays in, Esc closes, focus goes back |
| **Icon tile** | Start of a row in a list, of an empty page | 32, 44. Neutral and five tints | |
| **State filter** | One state out of several, with counts | | Chosen, zero (stays visible, can't be chosen), count not known |
| **Switch of parts** | CPU or memory, 7 or 30 days | 2 to 4 parts | Hover, chosen, focus |
| **Figure** | A change of a value | Frees, adds | Same, not known |
| **Now and recommended** | Two values with an arrow and a bar | In a row, in a panel | Same, no recommendation |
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
| **Placeholder while loading** | Rows, tiles, text | | |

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
