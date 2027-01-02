# Design system

Back to the [overview](README.md). Mockups: `70-colours-light`, `71-colours-dark`, `72-components`, `73-components-dark`.

It can be built with what the UI has: Tailwind and its tokens in `ui/src/index.css`, and components on shadcn and Radix. Every mockup uses only these tokens, read from [`tokens.json`](tokens.json).

## Where the design comes from

People do three things in Sartor: **judge a number, decide about a change, and trust something that runs by itself.** The design gives each of them one answer.

| To | The design has |
|-|-|
| Judge | The **fit gauge**. One drawing for "does the size fit", the same in a row, in a panel and on a page |
| Decide | A **workbench**. The list stays, the evidence is beside it, and the button is always at the same place below the evidence |
| Trust | The reason, the risk and what happens next stand where the decision is. Nothing is behind a tooltip |

Two directions were drawn for Home and Workloads. The other one read like a report: no menu at the side, a statement on top, sections below, and details in a sheet from the bottom. It is calmer, and good for somebody who looks once a month. It lost, because the work came after the statement, the sheet covered the list, and a third as many workloads fitted on a screen. Its map of how well sizes fit was taken over, for Savings.

## The choices and their reasons

| Choice | The problem | What was rejected, and why |
|-|-|-|
| **Home is a queue with the case beside it** | Home listed problems, and every one of them needed another page to decide | A page of tiles with totals: it looks full, and nobody can act on it. A feed: the important things scroll away |
| **The fit gauge** | "2 → 0.63 cores" says what changes, but not whether it is safe. The use was missing | Two bars with percentages: the reader has to compare them. A small line chart in each row: thousands of queries, and no answer |
| **Frame is requested, fill is used, a dark mark is recommended** | Three values need three looks that also work without colour | Three colours: they can't be told apart by everybody, and the table gets loud |
| **Rows of 36 px with one line** | Rows with two lines and a tint showed about 13 workloads. Comparing needs many | Rows of 28 px: too small to hit. A switch for density: one more thing to maintain |
| **The unit stands in the head of the column** | `4000m → 2100m` in every row repeats the unit 40 times, and the figures don't line up | Units in each cell. `m` and `Gi` for some figures and cores and GiB for others: people have to convert |
| **The panel has its place beside the list** | A panel on top of the list hides what it should be compared with | A panel that lies on top, a sheet from the bottom, a new page |
| **The button that decides is black, or white in the dark theme** | A coloured button competes with states and with charts, where colour has a meaning | A blue button: blue then means usage, a link and an action |
| **The frame of the page has no colour** | Everything was a bit blue, so nothing was | A tinted menu, a coloured logo tile |
| **One petrol blue, for usage and for what is chosen** | It has to differ from green, amber and red for people with colour blindness too | Violet, which looks like every other product. Green as the main colour: it means *freed* |
| **The shape of a mark says the state** | A tinted tile on every row made all rows equally important | Badges with a tint for each state |
| **Edges of fields stay clearly visible** | Many products draw them so pale that people can't see where to type. WCAG asks for 3 to 1 | Pale edges, which look lighter |
| **Lines instead of cards** | Cards in a grey page need an edge, a shadow and two paddings each. That was the empty space | A grid of cards |
| **One shadow, only for what floats** | Four levels of shadow made the page look soft and slow | Shadows for cards |
| **Settings replace the menu** | Settings have nine pages of their own, and a second menu beside the first takes 200 px from a form | A second column. Tabs: nine don't fit |
| **Forms in one column of 680 px, in the middle, without a card** | A card with wide fields on the left left half of the screen empty | Two columns: the order to fill them in is unclear |
| **Verified savings as steps** | Each step is one change that was verified. Bars for each month hid that, and were the loudest thing on the page | Bars, a smooth curve that suggests values between changes |
| **Ranked lists and a map of fit** | A map of tiles showed sizes that nobody can compare, in pale green over half of the page | The map of tiles, a ring |
| **One small tank for each node** | "4 of 13" is a count, so it is shown as things to count. How full each one is says why it could go | A bar with parts. Plain squares, which say nothing more than the figure |
| **The dark theme has its own surfaces** | Turning light into dark made grey boxes on grey | Turning it around by a rule |

## What is measurably different

Targets, taken from measuring well-made tools for technical teams, and what this design has.

| | Target | Before this pass | Now |
|-|-|-|-|
| Entry of the menu | 28 px high, text 13, gap to the icon 6 to 8 | 32 px, 14 | 28 px, 13 |
| Buttons, tabs and filters | 28 px | 32 px | 28 px |
| Row of a table | 32 to 40 px, one line | 44 to 57 px, two lines | 36 px, one line |
| Workloads on a screen of 900 px | At least 18 | 13 | 20 |
| Text in lists | 13 px, 400 | 14 px, 500 | 13 px, 400. Names have 500 |
| Shadows on a page at rest | None | One for each card | None |
| Coloured areas in the frame of the page | None | Menu, icons, buttons | None |
| Line in a chart | 1.5 px | 2 px, thick bars | 1.5 px |
| Lines of the grid | At most 4 | 5 | 3 or 4 |
| Lines between rows, contrast to the page | 1.15 to 1.3 | 1.18, and an edge around each card | 1.22, and nothing around |
| Kinds of corners | At most 3 | 5 | 3: 4, 6 and 8 px |
| Sizes of text | At most 6 | 7 | 6 |

## Colour

### Rules

1. **A colour has one meaning.** Petrol blue is usage in a chart, a link, and what is chosen. Green, amber and red are states. Orange-brown is *needs more*.
2. **Black is for deciding.** One black button in a view.
3. **A figure gets its colour from what it means, not from its sign.** See [below](#figures-freed-and-added).
4. **Never colour alone.** A state has a mark with its own shape, and a word. A figure has an arrow. A line has its own stroke.
5. **Tints are only for messages and the chosen row.**

### Palette

There are two layers. The palette has ramps from light to dark with even steps (OKLCH). Components never use it directly.

| Ramp | Steps | For |
|-|-|-|
| `neutral` | 0, 25, 50, 100, 150, 200, 300, 400, 500, 550, 600, 700, 750, 800, 825, 850, 875, 900, 925, 950, 975 | Surfaces, text, lines. Very slightly warm |
| `tape` | 50, 100, 200, 300, 400, 500, 600, 700, 800, 900, 950 | Petrol blue: usage, links, what is chosen |
| `green` | 50, 100, 200, 300, 400, 500, 600, 700, 800, 900, 950 | Works, freed |
| `amber` | 50, 100, 200, 300, 400, 500, 600, 700, 800, 900, 950 | Needs a look |
| `red` | 50, 100, 200, 300, 400, 500, 600, 700, 800, 900, 950 | Broken |
| `orange` | 50, 100, 200, 300, 400, 500, 600, 700, 800, 900, 950 | Added |

### Tokens

Components use only these. A theme is a list of references into the palette, so a new theme changes one list.

**Surfaces**

| Token | For | Light | Dark |
|-|-|-|-|
| `background` | The page | `neutral.0` `#ffffff` | `neutral.950` `#0d0c0a` |
| `nav` | Menu | `neutral.25` `#fbfaf8` | `neutral.975` `#070706` |
| `panel` | Panel beside a list, lists on the page | `neutral.0` `#ffffff` | `neutral.925` `#12110f` |
| `popover` | Menus, dialogs, search | `neutral.0` `#ffffff` | `neutral.875` `#191917` |
| `sunk` | Code, a locked field, a neutral message | `neutral.50` `#f6f6f3` | `neutral.900` `#161513` |
| `hover` | Row or button under the pointer | `neutral.50` `#f6f6f3` | `neutral.900` `#161513` |
| `accent` | Chosen in the menu, in tabs and in a switch, pressed | `neutral.100` `#f1f0ee` | `neutral.825` `#262624` |
| `selected` | Chosen row, next step | `tape.50` `#eef7fd` | `tape.950` `#11232c` |
| `inverse` | Tooltip | `neutral.875` `#191917` | `neutral.150` `#e9e8e6` |
| `veil` | Over the page while a dialog is open | `neutral.975` `#070706` | `neutral.975` `#070706` |

**Text**

| Token | For | Light | Dark |
|-|-|-|-|
| `foreground` | Text, and the recommended line in a chart | `neutral.875` `#191917` | `neutral.150` `#e9e8e6` |
| `muted-foreground` | Labels, second lines | `neutral.600` `#64635f` | `neutral.400` `#a4a39f` |
| `disabled-foreground` | A control that is off | `neutral.400` `#a4a39f` | `neutral.550` `#757471` |
| `inverse-foreground` | Text on `inverse` | `neutral.0` `#ffffff` | `neutral.875` `#191917` |
| `link` | Links | `tape.600` `#046c93` | `tape.300` `#84c8eb` |

**Lines**

| Token | For | Light | Dark |
|-|-|-|-|
| `border` | Between rows and areas | `neutral.150` `#e9e8e6` | `neutral.825` `#262624` |
| `line` | Edge of a button | `neutral.300` `#d3d2cd` | `neutral.750` `#3c3c39` |
| `input` | Edge of a field, a checkbox, a switch | `neutral.500` `#8c8b87` | `neutral.550` `#757471` |
| `ring` | Keyboard focus | `tape.500` `#0892c4` | `tape.400` `#4caddb` |

**The button that decides**

| Token | For | Light | Dark |
|-|-|-|-|
| `primary` | The button | `neutral.875` `#191917` | `neutral.100` `#f1f0ee` |
| `primary-hover` | Under the pointer | `neutral.750` `#3c3c39` | `neutral.0` `#ffffff` |
| `primary-active` | Pressed | `neutral.975` `#070706` | `neutral.300` `#d3d2cd` |
| `primary-foreground` | Text on it | `neutral.0` `#ffffff` | `neutral.925` `#12110f` |

**States**

| Token | For | Light | Dark |
|-|-|-|-|
| `success` | Text: works, verified | `green.700` `#03643d` | `green.300` `#8fdfb1` |
| `success-mark` | Its mark | `green.600` `#037649` | `green.400` `#5acb90` |
| `success-soft` | Behind a message | `green.100` `#dbf4e5` | `green.950` `#11271b` |
| `warning` | Text: needs a look | `amber.700` `#7f5300` | `amber.300` `#edb870` |
| `warning-mark` | Its mark | `amber.500` `#bc7d00` | `amber.400` `#f1ab40` |
| `warning-soft` | Behind a message | `amber.100` `#fbead4` | `amber.950` `#2d1f0b` |
| `danger` | Text: broken, lost | `red.700` `#ac1922` | `red.300` `#ffa8a0` |
| `danger-mark` | Its mark | `red.500` `#e64343` | `red.400` `#fa6863` |
| `danger-soft` | Behind a message | `red.100` `#fee7e4` | `red.950` `#351816` |
| `danger-solid` | Button that deletes | `red.600` `#bc0b20` | `red.600` `#bc0b20` |
| `danger-solid-hover` | Under the pointer, pressed | `red.700` `#ac1922` | `red.700` `#ac1922` |
| `danger-foreground` | Text on them | `neutral.0` `#ffffff` | `neutral.0` `#ffffff` |

**Meaning of a change**

| Token | For | Light | Dark |
|-|-|-|-|
| `frees` | Figure: gives something back | `green.700` `#03643d` | `green.300` `#8fdfb1` |
| `adds` | Figure: needs more | `orange.700` `#b2510e` | `orange.300` `#f1a279` |

**Charts**

| Token | For | Light | Dark |
|-|-|-|-|
| `chart-usage` | Usage | `tape.500` `#0892c4` | `tape.400` `#4caddb` |
| `chart-area` | Below its line | `tape.50` `#eef7fd` | `tape.950` `#11232c` |
| `chart-strong` | Labels of lines, the total of a bar chart, and events in charts | `neutral.875` `#191917` | `neutral.100` `#f1f0ee` |
| `chart-limit` | Limit, dotted | `neutral.500` `#8c8b87` | `neutral.500` `#8c8b87` |
| `chart-bar` | What is requested | `neutral.500` `#8c8b87` | `neutral.550` `#757471` |
| `chart-frees` | What can be freed | `green.500` `#007d4d` | `green.300` `#8fdfb1` |
| `chart-adds` | What has to be added | `orange.500` `#dc6d27` | `orange.400` `#ec864d` |
| `chart-track` | Free room in a bar | `neutral.100` `#f1f0ee` | `neutral.850` `#21201e` |
| `chart-grid` | Grid | `neutral.150` `#e9e8e6` | `neutral.850` `#21201e` |

### The dark theme

It is not the light theme turned around:

- The page is nearly black, and the menu is darker than the page. In the light theme the page is the brightest surface.
- What floats is lighter than the page and has a light edge, because a shadow can't be seen there.
- Text is not pure white, and tints are dark and have little colour. So marks and lines of charts are the brightest colours.
- The button that decides turns white. It stays the strongest thing in the view.

### From today's tokens

| Today | New |
|-|-|
| `good`, `warn`, `bad` | `success`, `warning`, `danger`, each with a `-mark` for its icon and a `-soft` for a message |
| `primary`, blue | `primary` is black or white. `link` is blue text, `ring` is focus, `selected` is a chosen row |
| `destructive`, `destructive-foreground` | `danger-solid`, `danger-foreground` |
| `card`, `muted`, `secondary`, and the text on them | `panel`, `sunk`, `foreground`. They are copies today |
| `info` | It goes. A note has no colour |
| `hpa`, `vpa`, `keda`, `chart-4` | They go. An autoscaler is a word, not a colour |
| `busiest`, `chart-1` | `chart-usage` |
| `sunk` for the menu at the side | `nav` |
| None | `hover`, `primary-hover`, `primary-active`, `disabled-foreground`, `frees`, `adds`, the rest of the charts |

### Figures: freed and added

Today `changeTone()` colours by sign: less is green like "works", more is amber like a warning. [#172](https://github.com/sartorproj/sartor/pull/172) uses it for money, CPU and memory, each by its own sign. That is right where less is better. It goes wrong in one case: a workload that is too small needs more, and the cure looks like a warning.

| | Today | New |
|-|-|-|
| Less is requested, or it costs less | Green, `good` | `frees`, arrow down |
| More is requested, or it costs more | Amber, `warn` | `adds`, arrow up, orange-brown |
| The workload is too small | The same amber as the figure | The **state** has a triangle in `warning-mark` and the words *Too small* |
| A change made it worse | | The **state** has `danger` |
| About the same | Grey | Grey, "about 0" |
| Not known | Grey | Grey, a dash |

- **Each figure keeps its own direction,** as in #172. Money can go down while memory goes up.
- **Only changes are coloured.** A price, a request or a total is plain text.
- `frees` has the same value as `success`. It has a name of its own, so that one can change without the other.

### Checks

[`check-colors.mjs`](check-colors.mjs) calculates the contrast of every pair that the components use, in both themes, and how far colours are apart for three kinds of colour blindness. The result is in [Colour checks](color-checks.md): **no pair misses its minimum.**

| Checked | Minimum | From |
|-|-|-|
| Text | 4.5 to 1 | WCAG 2.2 AA, 1.4.3 |
| Edges of fields, focus, marks, lines and bars in a chart | 3 to 1 | WCAG 2.2 AA, 1.4.11 |
| Two colours that only colour, stroke and place tell apart | Distance 11 (CIEDE2000) | Our own number. There is no standard for it |

- **Without a minimum:** `border`, `line`, `chart-grid`, `chart-area`, `chart-track`, and the text of controls that are off. WCAG asks for none there: they group things, or their word says what they are.
- **Some pairs stay close,** for example `warning-mark` and `chart-adds`. The result lists them. That is why rule 4 has no exception.
- The script runs by itself, so it can become a test when the tokens are in the UI.

## Type

**Instrument Sans** for everything, JetBrains Mono for code.

- **Why:** the UI has Inter today, as many products do. Instrument Sans is as easy to read at 13 px, is a little narrower, so more fits in a column, and its figures have a shape of their own at large sizes, where Savings needs it. It has figures of equal width.
- **Rejected:** Inter, which was good but looked like everything else. A wide or geometric font, which needs more room in tables. A monospace font for figures, which is a third wider.
- **Licence:** SIL Open Font License 1.1. It may be shipped with Sartor. The package is `@fontsource-variable/instrument-sans`. Sartor serves the file itself, 400 to 700 in one file, and loads nothing from elsewhere.

| Token | Size / line | Weight | For |
|-|-|-|-|
| `caption` | 12 / 16 | 400 | Heads of tables, axes, second lines |
| `body` | 13 / 20 | 400, 500 | Everything else |
| `heading` | 15 / 20 | 600 | Title of a bar, of a case, of a panel |
| `title` | 20 / 28 | 600 | Title of a page of one thing |
| `figure` | 28 / 32 | 600 | The figures of a page |
| `display` | 40 / 44 | 600 | The one figure of Savings and Nodes |

- Three weights: 400 for text, 500 for names, labels and buttons, 600 for titles and the one figure that counts.
- Nothing is smaller than 12 px. In the UI all sizes are in `rem`, so the browser's setting counts.
- Figures have equal widths (`tabular-nums`) where they are compared.
- The unit stands in the head of a column, or behind a single figure. CPU is in cores and memory in GiB. `m` and `Gi` are only in code and diffs.
- In a column, the decimal points stand below each other.

## Space, size, corners

| | |
|-|-|
| `space` | 2, 4, 6, 8, 12, 16, 20, 24, 32, 40, 64 px. Each is named after its size |
| Between sections | 32 to 40. In a section 12 to 16 |
| `size.control` | 28 for buttons, tabs and filters |
| `size.field` | 32 for fields of a form |
| `size.row` | 36 for a row of a table |
| `size.bar` | 48 for the bar on top and the row of tabs |
| `size.touch` | 44 for everything that can be tapped on a touch screen, as today |
| `size.nav`, `nav-small`, `panel`, `form`, `page` | 232, 52, 480, 680, 1,200 at most |
| `size.mark`, `icon` | 14 for a state, 16 for everything else |
| `radius` | `bar` 2 for bars, `sm` 4 checkbox, `md` 6 button, field, entry of the menu, `lg` 8 message, menu, dialog, `full` badge |

There is one density. Lists fill the width of the window. Text and forms don't.

**Elevation:** one token, `float`, for menus, dialogs and the search. Everything else lies on the page and is separated by a line.

## Marks and icons

A mark says the state. Its shape is enough to know it, in black and white too:

| State | Mark | Colour |
|-|-|-|
| Out of memory, broken | Filled circle with `!` | `danger-mark` |
| Too small, needs a look | Filled triangle | `warning-mark` |
| Too large | Circle, half filled | `muted-foreground` |
| Right size, works, verified | Filled circle with a tick | `success-mark` |
| Not followed | Dashed circle | `muted-foreground` |
| No recommendation | Circle with a dash | `muted-foreground` |
| Waits for you | Ring with a dot | `link` |
| In progress | Ring that fills | `link` |
| Made it worse | Filled circle with a cross | `danger-mark` |
| Offline | Circle with a stroke through it | `warning-mark` |

Other icons are Lucide, as today: in the menu, and in front of a word where it helps to find something. A button with only an icon has a label for screen readers and a tooltip.

**Logos of other products:** the list of integrations uses neutral icons. Real logos are easier to find, but each has rules of its own about use. That has to be checked first, for every one.

## Motion

| | |
|-|-|
| `fast`, 100 ms | Hover, switch |
| `panel`, 180 ms | The panel comes in, the menu gets narrow |
| A new value in the page | No motion. What changes while you read it is announced, not moved |
| `prefers-reduced-motion` | None of these |

## Keyboard

| Key | Does |
|-|-|
| `⌘ K`, `Ctrl K` | Search for workloads, pages and things to do |
| `J`, `K` | Next and previous in the queue on Home |
| `[` | Menu narrow or wide |
| `Esc` | Closes what is on top, then the panel. The focus goes back |
| `Tab`, `Enter` | Everything else. The focus is always visible |

Single letters do nothing while somebody types, and can be turned off in *Account* (WCAG 2.1.4). Each of them also has a button.

## States of every component

| State | Looks like |
|-|-|
| Hover | `hover`, or `primary-hover`. Actions of a row don't appear only then |
| Focus by keyboard | A ring of 2 px in `ring`. A field has it directly on its edge |
| Pressed | `accent`, `primary-active` |
| Chosen | In the menu and in tabs `accent` and weight 500. In a list `selected` |
| Not possible | `sunk` and `disabled-foreground`. The reason stands next to it |
| Working | A spinner before the word. The word and the width stay |
| Error | Edge in `danger`, and a sentence below |
| Loading | Grey bars with the shape of what comes, `77-loading` |
| Empty | A small drawing, one title, one sentence, one button, `78-nothing-found` |
| Failed | The same form as empty, with *Try again* |

## Components

### Change

| Component today | Change of its look | Change of what it does |
|-|-|-|
| Button (`ui/button`) | 28 high, corners 6, weight 500. The main one is black | Five kinds: decision, second, quiet, risky, deletes. One decision in a view |
| `Layout` | Menu of 232 or 52 px, entries of 28, the chosen one on `accent` | Groups with names. Can be made narrow. The cluster is chosen at the top, and counts on every page |
| `Page` | A bar of 48 with the title, the search and the buttons of the page. It stays when the page scrolls | The path stands there on a page below another |
| `AreaTabs`, `ui/tabs`, state filter | One component, *Views*: words with a count, the chosen one on `accent` | |
| `NavBadge` | A figure without a badge | |
| `DataTable`, `ui/table` | From edge to edge, head of 12 px that stays, rows of 36 | No rows that expand. A row can be selected, and opens the panel. On phones a list |
| `FilterBar`, `FilterSelect`, `SearchField` | In the row of the views | The state comes first. The rest is in *Filter* |
| `Pill`, `ui/badge` | For a state a mark and a word. A badge only for what is set or chosen | Autoscalers and GPU become words |
| `StatTile`, `StatStrip` | A label and a figure on the page, no tile | At most one large figure on a page |
| `Banner`, `Urgent` | One component, *Message*: one line with a tint, at most one button | Good, check, failed, and neutral |
| `State` | A small drawing, one title, one sentence, one button | Keeps its eight kinds |
| `FormField`, `TextField`, `ui/input`, `ui/select` | 32 high, corners 6, label above, help below | Gets *secret*, *locked*, *tested*, *unit* |
| `Choice`, `SettingRow` | One group with lines between. The whole row can be clicked | One sentence each |
| `Steps` | A ring that fills, and the words | Also for the progress of a change |
| `Timeline` | Its rows become tracks below the chart for usage | |
| `NetSavings`, `ValueChange` | Use *Figure* | |
| `ui/dialog`, `ui/dropdown-menu`, `ui/popover`, `ui/tooltip` | `float`, corners 8 | A tooltip never has anything that is needed for a decision |
| `SearchDialog` | Opens over the page, the results in groups | Finds pages and actions too |

### Add

| Component | For | Variants | States |
|-|-|-|-|
| **Fit gauge** | Requested, used, recommended | In a row, with a scale | Too large, fits, too small, out of memory, nothing to change, no figures |
| **Queue and case** | Home | | Nothing to do, not allowed, a decision is being sent. On phones the case is a page |
| **Bar for a decision** | Approve, save | | Ready, not allowed (says who can), values changed |
| **Panel** | Details beside a list | Full width on phones | Open, loading, failed, not there any more. Focus moves in, Esc closes, focus goes back. The list stays usable, so Tab is not kept inside, except on phones |
| **Choice of clusters** | One cluster or all | | Search from eight clusters on, offline |
| **Switch of parts** | CPU or memory, 7 or 30 days | 2 to 4 parts | Hover, chosen, focus |
| **Figure** | A change of a value | Frees, adds | Same, not known |
| **Chart for usage** | Usage with both requests and events | CPU, memory | Loading, no data, gap (striped) |
| **Event track** | What happened, on the axis of the chart | Single, group | Selected. Arrow keys go through the events |
| **Steps of savings** | What was verified, and when | | Made it worse, no data |
| **From now to recommended** | Requested, freed, added, recommended | Money, CPU, memory | No prices |
| **Map of fit** | Every workload by how well its size fits | CPU, memory | Hover, focus. Above 300 workloads, areas with a count. A table for screen readers |
| **Ranked list** | Where the money is | | The last row is *Other* |
| **Tanks** | Nodes, and how much of each is requested. Up to 20. Above that a bar with counts | | Not reported |
| **Chain** | How a value was calculated | | Steps without effect are one line below |
| **Order** | Defaults, policies, exceptions | | |
| **Secret field** | A value that is only entered | | Empty, saved, replacing, must be entered again |
| **Locked value** | Set by the deployment | Value, secret | With and without the right to move it |
| **Test result** | Connection, sign-in | | Running, worked, one of the fixed reasons, out of date after a change |
| **Placeholder while loading** | Rows, figures, text | | |

### Remove

| Component | Why |
|-|-|
| `ApiCall`, `CodeBlock` on product pages | Commands are in the documentation. `CodeBlock` stays for adding a cluster and for YAML |
| Rows that expand in `WorkloadTable`, `FollowedTable`, `NotFollowedTable`, `GPUTables`, `AuditEvents` | The panel |
| Boxes that open in `PolicyForm`, `PolicyPreview`, `EvidencePanels`, `SignalsPanel`, `ScalingForecastCard` | Shown, or behind a button with its own page or panel |
| `NetSavings` in its long form, `AnalyticsNotes`, `PricingNote`, `RunningTimeNote` | One line with a link to the documentation |
| `ui/card` around lists, charts and forms | Lines and space do it |
| `TailoringStatusCell` | Nothing uses it today, except its own test |

From the version of this proposal before: icon tiles, the map of tiles, four levels of shadow, and `info`, `primary-soft`, `frees-fill` and `adds-fill`.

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
