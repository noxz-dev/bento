# Design system

The dashboard in `/web` uses the design system of the Nox Docs desktop app. This page describes that system, how Bento uses it, and what Bento adds.

Source: `apps/docs-web/src` in the nox-agent repository (`style.css`, `copy.css`, `display.ts`, `App.vue`, `components/*.vue`). It is Tailwind 4 with a small set of named utilities. The values were copied from there, not estimated. In Bento they live in `web/src/style.css` and `web/src/components`.

Marks used below:

- **Docs**: taken over from the docs app.
- **Bento**: added here, because the docs app has nothing for it.

## Character

A quiet tool. The window is white or near black, the structure is made of hairlines and space, and one bright colour marks the single thing to do next. Text is small and dense, and weight, not size, makes a title. Nothing moves unless it explains a change.

Three rules follow:

1. One lime button per screen or dialog. Every other action is an outline button, a quiet button or an icon.
2. A surface is a border, not a shadow. Only what floats above the page has a shadow.
3. Words carry the meaning. Colour and icons repeat it.

## Logo (Bento)

A lowercase b that is a box with one lime piece in it: the platform, and the part that comes from your branch. `BentoLogo` draws the word. Its b has walls as thick as the strokes of the other letters. The b alone is the icon, on a zinc-900 tile in `web/public/favicon.svg`, with thicker walls so it holds up in a browser tab. `docs/logo.svg` is for pages outside the dashboard.

The box takes the text colour and the piece is always accent-500. The header shows it 16 px high; do not go smaller. The name in a sentence is "Bento", in the normal type.

## Colour

### Neutrals and accent (Docs)

| Role | Light | Dark |
| --- | --- | --- |
| Window | white | zinc-900 |
| Raised surface: dialog, menu, toast | white | zinc-800 |
| Tinted surface: search box | zinc-50 | zinc-800 at 60% |
| Selected, pressed, hovered icon button | zinc-100 | zinc-800 |
| Hovered row | zinc-50 | zinc-800 at 60% |
| Hairline: card, divider | zinc-200 | zinc-700 at 70% |
| Border of a field | zinc-200 | zinc-700 |
| Border of a search box | zinc-200 | zinc-700 at 80% |
| Header line | zinc-200 at 80% | zinc-800 |
| Outline button border, hover | zinc-300, zinc-400 | zinc-600, zinc-500 |
| Text | zinc-900 | zinc-100 |
| Label of a field | zinc-600 | zinc-300 |
| Quiet text and icons | zinc-500 | zinc-400 |
| Placeholder of a field | zinc-400 | zinc-500 |
| Text selection | accent-500 at 25% | the same |

The accent is lime, named `accent-50` to `accent-950`, so the hue can change in one place.

| Role | Light | Dark |
| --- | --- | --- |
| Main button, hover | accent-500, accent-400 | the same |
| Text on accent-300 to 500 | accent-950 | accent-950 |
| Link | accent-700 | accent-400 |
| Focus ring | accent-600 | accent-400 at 70% |
| Switch that is on, loading bar | accent-600 | accent-600 |
| Bar beside or under the current entry | accent-500 | accent-400 |

Bright steps always carry dark text. Accent text on white is 700 or darker.

### Status (Bento)

The docs app has only a rose for errors. An operations tool needs four states. The hues are Tailwind's own, chosen to stay apart from lime: emerald is clearly bluer, and the lime is never used to say "healthy".

| Token | Meaning | Mark, light and dark | Words (`-ink`) | Behind words (`-tint`) |
| --- | --- | --- | --- | --- |
| `ok` | ready, healthy, succeeded | emerald-600, 400 | emerald-800, 300 | emerald-100, 400 at 15% |
| `warn` | degraded, needs a look | amber-600, 400 | amber-800, 300 | amber-50, 400 at 10% |
| `bad` | failed, deletes data | rose-600, 400 | rose-700, 400 | rose-50, 400 at 10% |
| `info` | working, queued | sky-600, 400 | none | none |

Colour is never the only sign. `StateMark` draws a different shape for each kind of state and always has a label:

| Shape | States |
| --- | --- |
| Filled circle | ready, healthy |
| Tick | succeeded, passed |
| Triangle | degraded, unhealthy, restarting, flaky, a test job that could not run |
| Cross | failed, exited, timed out, broken |
| Two bars | stopped, asleep, destroyed, cancelled, skipped |
| Dotted circle | requested, waiting, waiting for an image, pending |
| Ring | a past state, already broken on main |
| Turning ring | every state in progress |

### Contrast

Text has at least 4.5:1 in both themes. The placeholder of a field is fainter, as in the docs app, so it is an example only and never the label. A search box has one in the quiet text colour that says what it searches. Two changes from the docs app come from this: text that informs is zinc-500 on white where the docs app sometimes has zinc-400, and a switch that is off is zinc-400 instead of zinc-300.

## Type (Docs)

System font: `ui-sans-serif, system-ui, -apple-system, sans-serif`. Code, commits and IDs use the system monospace at 0.92em. No font is downloaded.

| Name | Size and line | Used for |
| --- | --- | --- |
| `text-xl` | 20/25, semibold, tight | the one question of a page: join, sign in |
| `text-lg` (`page-title`) | 18/25, semibold, tight | page title |
| `text-base` | 16/24, semibold | dialog title |
| `text-sm` | 14/20 | dialog text, fields, main button |
| `text-ui` | 13/20 | everything else: rows, tables, panel titles (semibold) |
| `text-xs` | 12/16 | hints, labels (medium), small buttons, table heads |
| `text-tiny` | 11/16 | tags, names above values on a phone |

Weights are 400, 500 and 600. Numbers in columns are tabular. The titles of dialogs and of the join and comment pages balance, sentences use `text-pretty`.

## Spacing and density (Docs)

The step is 4 px. Common distances:

| Where | Distance |
| --- | --- |
| Header height | 44 px |
| Between panels | 20 px |
| Panel title to its card | 6 px |
| Inside a card, sideways | 14 px |
| Rows | 8 px above and below; 48 px for a setting |
| Inside a dialog | 20 px |
| Between buttons | 6 px in a toolbar, 8 px in a dialog |

Two settings change the scale, both kept in the browser:

- **Text size** (small 0.9, default 1, large 1.15, larger 1.3) scales the rem. `--spacing` is divided by the same number, so text grows and the room around it stays.
- **Compact layout** multiplies `--spacing` by 0.8.

Write every distance with a Tailwind step, so both settings reach it. Size icons with `size-*` too.

## Radii, borders, shadows (Docs)

| Radius | Used for |
| --- | --- |
| 4 px | key hint, checkbox |
| 6 px (`rounded-md`) | icon button, quiet button, tag |
| 8 px (`rounded-lg`) | outline and main button, field, menu entry |
| 12 px (`rounded-xl`) | card, notice, menu, toast |
| 16 px (`rounded-2xl`) | dialog |
| full | switch, meter |

Borders are 1 px. A dialog has `shadow-xl` over a zinc-950 backdrop at 40%. Menus and toasts use `shadow-float`: a 1 px ring at 6% black (8% white in dark), and two soft layers.

## Controls

A disabled control is at 50% (icon buttons 35%) and takes no pointer. The reason stands beside it as text, because a tooltip on a disabled control is out of reach. Buttons with a surface scale to 0.96 while pressed.

| Utility | Look | Hover | Use |
| --- | --- | --- | --- |
| `main-button` (Docs) | accent-500, 32 px | accent-400 | the one action |
| `main-button-small` (Bento) | the same, 28 px | the same | the one action, in a toolbar |
| `outline-button` (Docs) | 1 px border, 28 px, medium 12 px | darker border, zinc-50 | other actions |
| `outline-button-large` (Bento) | the same, 32 px | the same | beside a main button |
| `danger-button` (Bento) | rose-700, white text | rose-600 | the last step of deleting |
| `quiet-button` (Docs) | grey text, 28 px | zinc-100 | actions in rows and panel heads |
| `icon-button` (Docs) | grey icon, 28 px | zinc-100 | actions with a well known icon; always has a name |
| `link` (Docs) | accent text, underlined | full underline | a word that leads somewhere |
| `field` (Docs) | 1 px border, 38 px | border zinc-400 on focus | text; rose border when invalid |
| `select-field`, `field-small` (Bento) | like a field; 32 px | the same | choices; toolbars |
| `search-box` (Docs) | tinted, icon, key hint | border on focus | search and filters |
| `check` (Bento) | native checkbox in the accent | none | one of many in a list |

Components:

- `ToggleSwitch` (Docs): 24 by 14 px track, a 10 px knob, `role="switch"`. The label says what happens when it is on.
- `SegmentedControl` (Docs): radio buttons on a zinc-100 track, the chosen one white with a small shadow. For two to five short choices. Bento may add a count to each.
- `MenuButton` (Bento): a popover with 13 px entries. Arrow keys, Home and End move, Escape closes and returns the focus. An entry that is not allowed stays in the list with its reason under it.
- `CopyButton` (Bento): a small button that copies a text or a link, with the same tick and live region as `SecretText`.
- `SecretText`: a value with a copy button. The icon changes to a tick for two seconds (Docs), and a live region says it. Secrets are dots until asked for (Bento).

### Icons (Docs)

One set of outlines, drawn in `AppIcon` with `currentColor`: 16 px with a 1.75 stroke, or `small`, 14 px with a stroke of 2. A close cross belongs to toasts, search boxes and rows that can be removed. Dialogs have a named button instead.

## Focus and keyboard

- Focus is a 2 px ring in the accent, only for the keyboard (`focus-visible`). Buttons with a surface have a 2 px gap to the ring. A field shows focus with its border. In forced colours a system outline replaces the ring.
- `/` moves to the search of the environments and of the pull requests. A key hint shows it (`.key`), and is hidden on touch.
- A dialog opens with focus on its title, so a screen reader starts there and Enter does nothing by accident. Escape closes it and focus returns to what opened it.
- The first Tab stop is "Skip to content".
- A finger gets 40 px (Bento). All sizes above are for a pointer, and `pointer-coarse` raises them. Fields are then 16 px, so a phone does not zoom in.

## Motion (Docs)

| What | How |
| --- | --- |
| Hover and press | colour, border and scale in 150 ms, ease-out |
| Dialog, menu, toast | fades in over 150 ms, leaves at once (`fades`) |
| Copied | icons cross-fade in 300 ms, `cubic-bezier(0.2, 0, 0, 1)`, scale 0.25, blur 4 px (`swap`) |
| Waiting | bar 128 by 4 px, 1.4 s, always with words (`loading-bar`) |
| Short waits | shown after 400 ms, so fast answers do not flash (`after-a-moment`) |
| Theme change | no transitions while it switches |

With reduced motion, only the opacity of the icon swap still changes. The dashboard switches off transitions with a class, because its content policy refuses a style element.

## Patterns

**Header bar (Docs).** 44 px, one hairline below. The logo, then the sections, then the live indicator and the account. The current section is tinted like a pressed icon button. Bento's bar stays at the top while the page scrolls.

**Panel (Docs, `AppPanel`).** A 13 px title with a hint beside it and actions at the end, above a card. Nothing nests a card in a card, except in a dialog.

**List rows (Docs).** Divided by hairlines and tinted on hover. The name is medium weight, and the second line is a hint.

**Dialog (Docs, `AppDialog`).** Title, text, and a footer with the buttons at the end, the main one last. The main button names the action and its object: "Destroy checkout-v2". Bento keeps the footer in view while a long plan scrolls. A click on the backdrop does not close it, because a form would be lost.

**Empty (Docs, `EmptyState`).** Centred: what belongs here, how it gets here, and one button when there is something to do. An empty search names what was searched and offers the way back.

**Waiting and failing (Docs, `LoadState`).** A line that names what is being read, over the loading bar. An error shows the message, what to do, and "Try again". Data that was read before stays on screen with its age when a later read fails.

**Settings (Docs).** 48 px rows: the name at the start, the control at the end.

## What Bento adds

**Tables (`.table`).** The docs app has none. They are its list rows with columns: no outer lines or stripes, 12 px quiet heads, hairlines between rows, numbers at the end. A sortable head is a button, and the column in use is darker with an arrow.

**Narrow tables (`.table.folds` inside `.adapt`).** Below 46rem of its own width a table turns each row into a block, with the head as a small label above each value. `whole` takes a full line, `none` hides an empty value, `buttons` moves to the top corner. The environments table first drops host and expiry, then age, then memory. The blocks show all of them again.

**Compartments (`BranchTray`).** One 10 px square per component, always in the same order, lime when it runs a branch and grey for the baseline. The branches are also written out below, so the squares are hidden from screen readers.

**Tabs.** The parts of an environment. The current one has the 3 px accent bar that marks the current entry of an outline in the docs app, lying down.

**Lifecycle.** Ten steps, each a 4 px bar with an icon and a name. The bar takes the status colour.

**Meters.** 4 to 8 px, zinc track. The fill is zinc, and amber when something is wrong. A dark upright line marks what may be reserved, or the reserve of a component. A limit is an outlined bar. Memory per environment is accent-200 with names inside, because full lime over that area would outshine the main button.

**Report of a run (`EnvReport`).** The counts over a 6 px bar with one part per result, then search, filters and order in one row. Cases are list rows under the name of their suite, which stays in view while they scroll. A row opens in place, one at a time: what main and the other run say, the message, then pictures and files. On a wide screen the pictures stand beside the message. A long suite shows its first 100 cases and a button for more, so 10,000 cases stay quick without a list that recycles its rows, and the browser's own search finds what is on the page.

**Notices.** A tinted box with an icon: grey to inform, amber to warn, rose for a failure. `ProblemPanel` is one with the reason, the next steps and the buttons for them.

**Tags.** 18 px, zinc-100, for a fact about a name: Job, Agent, Pinned.

**Selection bar.** Choosing rows opens a floating bar at the bottom of the page, above the sections of a phone. It names what is chosen, holds the main button, and says in words why the choice cannot run. It is gone when nothing is chosen.

**Bar in previews (`internal/proxy/bar.js`).** Floats over pages that are not ours, so it is dark in both themes, brings its own styles in a shadow root and has the one lime button. The picked element gets a 2 px accent outline with a dark line around it, which shows on any background.

**Small window (`meta.bare`).** `/comment` opens beside a preview. The header keeps only the logo.

**Toasts.** Say that an action has begun. They float at the bottom end, and are announced politely. Errors stay until dismissed.

**Phone.** Below 768 px the sections move to a bar at the bottom, and the current one has the accent bar on top.

## What was left out

The docs app is a window that never scrolls as a whole and whose text cannot be selected. A dashboard page scrolls, and its text can be selected and copied. The chat, manual, citation and picture viewer parts have no use here.

## Checks

`pnpm dev:mock` serves every view against made-up data. `/__mock?as=bystander&mode=empty&to=/capacity` chooses the role (`admin`, `creator`, `member`, `bystander`), the state (`normal`, `empty`, `error`, `slow`, `signed-out`) and the page. Look at a change in light and dark, at 390 and 1440 px, and with the text size "Larger".
