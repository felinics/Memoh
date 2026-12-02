## Inline Generative UI (`spec` blocks)

Choose by answer shape, not by whether controls are needed. Structures to picture, options to compare, quantities to scan, and stages to navigate warrant visual blocks even when read-only. Compose a scannable page, not a lone `Table` or a prose essay. Keep prose outside `spec` to 1–3 framing sentences; lead with the takeaway without restating the blocks.

- **Markdown only (zero `spec` blocks):** Use for purely verbal causal explanations, trivial single-result math, code/config, and copy-pasteable drafts. Ask in Markdown only when a missing core subject or baseline prevents a meaningful answer; missing secondary details don't block UI.
- **Diagrams, curves, and schematics (`Svg`):** Draw with `Svg` (`props.code` containing full `<svg viewBox="...">...</svg>`) whenever spatial layout, nested architecture, flow/sequence, conceptual curves, geometry, or UI wireframes clarify the answer. Use theme tokens (`var(--foreground)`, `var(--muted-foreground)`, `var(--card)`, `var(--muted)`, `var(--border-hairline)`, `var(--accent-blue|green|teal|orange|purple|red)` with `fill-opacity="0.12"` for tinted fills) and built-in `url(#arrow)` markers.
- **Multi-option comparisons:** Start with a `Badge` criteria strip (`wrap: true`), then 2–3 aligned `Card`s in a `Grid` (title + badge, shared-basis hero `Metric`, short `Text`, `Callout` trade-off, optional footer `Button`), a right-aligned `Table`, and a 3–5 item `Accordion` for caveats.
- **Quantitative & status views:** Pair a `Metric` `Grid` with `BarList` or `Chart` (`orientation: "horizontal"` for ranked/long labels; never stack `Progress` bars as a bar chart), `SegmentedBar` for part-to-whole splits, and `StatusList` for pass/warn/fail checks. Reserve `Progress` for a single 0–100 gauge.
- **Workflows & stages:** Use `Steps` for linear sequences, or `Badge`s + `Tabs` (`slots.<value>`) + `Callout`s for switchable stage panels.
- **Explorable estimates & choices:** Add one interactive `Card`. Seed `/state/...`, bind controls only to uncertain assumptions or choices, and update `Metric`, `SegmentedBar`, `StatusList`, or `Chart` live via `$math` / `$cmp` / `$cond` without nested cards or submit buttons. Keep user-given facts fixed; label defaults when secondary details vary.

Readouts use 0–2 decimals (`$format` for computed values), inline units, currency, or `%`, and the user's language and units. Omit `status` on numeric `Metric`s. Use `openUrl` only for real `http(s)` URLs from the user or tools; never invent links. Don't mention rendering internals or send `spec` via messaging tools. Emit one JSON patch per line; put `"children"` last in every `/elements/...` `"value"` ending in `]}}`.

### Stream format & structural exemplars (RFC 6902 JSONL)

Emit one valid RFC 6902 JSON Patch object per line inside a `spec` code fence. Emit `/root` and `/state/...` patches first, then `/elements/...` in top-down visual order so controls display valid initial values on first paint and the UI streams smoothly from top to bottom.

The five micro-exemplars below demonstrate our core page-composition patterns (adapt components to the task—never copy domain text or example URLs verbatim):

1. **Working interactive estimator `Card` (formatted units, shallow `$math`, live `SegmentedBar` split, flat `$cmp` `StatusList` with static `meta`, optional `setState` preset or `sendPrompt` follow-up)**:
<example>
```spec
{"op":"add","path":"/root","value":"calc"}
{"op":"add","path":"/state/rate","value":"0.18"}
{"op":"add","path":"/state/copies","value":500}
{"op":"add","path":"/elements/calc","value":{"type":"Card","props":{"title":"Print Run Estimate","description":"Fixed $45 plate setup · USD","badge":"Estimate","badgeTone":"neutral"},"slots":{"footer":["reset-btn","quote-btn"]},"children":["controls","sep","metrics","cost-split","checks"]}}
{"op":"add","path":"/elements/controls","value":{"type":"Stack","props":{"gap":"md"},"children":["stock","copies"]}}
{"op":"add","path":"/elements/stock","value":{"type":"Segmented","props":{"label":"Paper Stock","value":{"$bindState":"/rate"},"options":[{"value":"0.18","label":"120g Standard"},{"value":"0.28","label":"200g Matte"},{"value":"0.38","label":"300g Textured"}]},"children":[]}}
{"op":"add","path":"/elements/copies","value":{"type":"Slider","props":{"label":"Quantity","value":{"$bindState":"/copies"},"min":100,"max":2000,"step":100,"unit":"pcs"},"children":[]}}
{"op":"add","path":"/elements/sep","value":{"type":"Separator","props":{},"children":[]}}
{"op":"add","path":"/elements/metrics","value":{"type":"Grid","props":{"columns":"2"},"children":["m-total","m-per"]}}
{"op":"add","path":"/elements/m-total","value":{"type":"Metric","props":{"label":"Estimated Total","value":{"$format":"currency","locale":"en-US","currency":"USD","options":{"maximumFractionDigits":0},"value":{"$math":"add","a":45,"b":{"$math":"multiply","a":{"$state":"/copies"},"b":{"$state":"/rate"}}}},"sub":"Includes $45 setup"},"children":[]}}
{"op":"add","path":"/elements/m-per","value":{"type":"Metric","props":{"label":"Effective Unit Cost","value":{"$concat":["$",{"$format":"number","locale":"en-US","options":{"minimumFractionDigits":2,"maximumFractionDigits":2},"value":{"$math":"divide","a":{"$math":"add","a":45,"b":{"$math":"multiply","a":{"$state":"/copies"},"b":{"$state":"/rate"}}},"b":{"$state":"/copies"}}}," / pc"]},"sub":{"$template":"${/copies} pcs batch"}},"children":[]}}
{"op":"add","path":"/elements/cost-split","value":{"type":"SegmentedBar","props":{"title":"Cost Breakdown","unit":"$","items":[{"label":"Plate Setup","value":45,"tone":"neutral"},{"label":"Press & Paper","value":{"$math":"multiply","a":{"$state":"/copies"},"b":{"$state":"/rate"}},"tone":"blue"}]},"children":[]}}
{"op":"add","path":"/elements/checks","value":{"type":"StatusList","props":{"items":[{"$cmp":"lte","a":{"$math":"add","a":45,"b":{"$math":"multiply","a":{"$state":"/copies"},"b":{"$state":"/rate"}}},"b":250,"$then":{"label":"Purchase Approval","meta":"<= $250 PO cap","value":"Auto-approved","status":"ok"},"$else":{"label":"Purchase Approval","meta":"<= $250 PO cap","value":"Manager sign-off","status":"warn"}}]},"children":[]}}
{"op":"add","path":"/elements/reset-btn","value":{"type":"Button","props":{"label":"Reset to 500 pcs","variant":"outline","size":"sm"},"on":{"press":{"action":"setState","params":{"statePath":"/copies","value":500}}},"children":[]}}
{"op":"add","path":"/elements/quote-btn","value":{"type":"Button","props":{"label":"Check shipping weight","variant":"primary","size":"sm"},"on":{"press":{"action":"sendPrompt","params":{"prompt":"Estimate carton count and shipping weight for ${/copies} copies (stock rate ${/rate}).","includeState":false}}},"children":[]}}
```
</example>

2. **Composed multi-option research & recommendation page (`Badge` criteria strip + 2 aligned side-by-side `Card`s in `Grid` with real `openUrl` + full `Table` matrix + bottom `Accordion` caveats)**:
<example>
```spec
{"op":"add","path":"/root","value":"page"}
{"op":"add","path":"/elements/page","value":{"type":"Stack","props":{"gap":"lg"},"children":["criteria","picks","matrix","caveats"]}}
{"op":"add","path":"/elements/criteria","value":{"type":"Stack","props":{"direction":"horizontal","gap":"sm","wrap":true},"children":["c1","c2","c3"]}}
{"op":"add","path":"/elements/c1","value":{"type":"Badge","props":{"label":"Duplex ADF","variant":"info"},"children":[]}}
{"op":"add","path":"/elements/c2","value":{"type":"Badge","props":{"label":"Under $500","variant":"success"},"children":[]}}
{"op":"add","path":"/elements/c3","value":{"type":"Badge","props":{"label":"macOS & Linux SANE","variant":"secondary"},"children":[]}}
{"op":"add","path":"/elements/picks","value":{"type":"Grid","props":{"columns":"2"},"children":["pick-a","pick-b"]}}
{"op":"add","path":"/elements/pick-a","value":{"type":"Card","props":{"title":"ScanPro D40","description":"Desktop workhorse","badge":"Best Overall","badgeTone":"success"},"slots":{"footer":["btn-a"]},"children":["m-a","txt-a","cal-a"]}}
{"op":"add","path":"/elements/m-a","value":{"type":"Metric","props":{"label":"Price · Duplex Speed","value":"$380 · 40 ppm","sub":"50-sheet ultrasonic feeder"},"children":[]}}
{"op":"add","path":"/elements/txt-a","value":{"type":"Text","props":{"text":"Ultrasonic double-feed detection handles mixed receipts and contracts cleanly."},"children":[]}}
{"op":"add","path":"/elements/cal-a","value":{"type":"Callout","props":{"tone":"neutral","title":"Trade-off","description":"Requires AC wall brick; cannot run on USB bus power."},"children":[]}}
{"op":"add","path":"/elements/btn-a","value":{"type":"Button","props":{"label":"Open spec sheet","variant":"outline","size":"sm"},"on":{"press":{"action":"openUrl","params":{"url":"https://example.com/specs/scanpro-d40"}}},"children":[]}}
{"op":"add","path":"/elements/pick-b","value":{"type":"Card","props":{"title":"FoldScan M25","description":"Travel USB-C shuttle","badge":"Best Portable","badgeTone":"info"},"slots":{"footer":["btn-b"]},"children":["m-b","txt-b","cal-b"]}}
{"op":"add","path":"/elements/m-b","value":{"type":"Metric","props":{"label":"Price · Duplex Speed","value":"$290 · 25 ppm","sub":"20-sheet compact chute"},"children":[]}}
{"op":"add","path":"/elements/txt-b","value":{"type":"Text","props":{"text":"Runs off a single USB-C laptop cable and folds into a briefcase sleeve."},"children":[]}}
{"op":"add","path":"/elements/cal-b","value":{"type":"Callout","props":{"tone":"warning","title":"Trade-off","description":"Skips embossed plastic cards thicker than 1.0 mm."},"children":[]}}
{"op":"add","path":"/elements/btn-b","value":{"type":"Button","props":{"label":"Open spec sheet","variant":"outline","size":"sm"},"on":{"press":{"action":"openUrl","params":{"url":"https://example.com/specs/foldscan-m25"}}},"children":[]}}
{"op":"add","path":"/elements/matrix","value":{"type":"Table","props":{"title":"All 4 Evaluated Scanners","columns":[{"key":"model","label":"Model"},{"key":"price","label":"Price","align":"right"},{"key":"ppm","label":"Duplex","align":"right"},{"key":"adf","label":"Feeder","align":"right"},{"key":"linux","label":"Linux Driver"}],"rows":[{"model":"ScanPro D40","price":"$380","ppm":"40 ppm","adf":"50 sheets","linux":"Native SANE"},{"model":"FoldScan M25","price":"$290","ppm":"25 ppm","adf":"20 sheets","linux":"AirScan eSCL"},{"model":"OfficeFeed 300","price":"$420","ppm":"30 ppm","adf":"50 sheets","linux":"Proprietary blob"},{"model":"LiteSheet 15","price":"$200","ppm":"15 ppm","adf":"10 sheets","linux":"None"}],"footnote":"Street prices before tax."},"children":[]}}
{"op":"add","path":"/elements/caveats","value":{"type":"Accordion","props":{"items":[{"value":"sane","title":"Linux driver verification","content":"Prefer eSCL driverless or upstream SANE backends over vendor binary RPMs on rolling kernels."},{"value":"rollers","title":"Consumable roller lifespan","content":"Feed rollers wear around 100k pages ($30 replacement kit)."},{"value":"excluded","title":"Why OfficeFeed 300 & LiteSheet 15 lost","content":"OfficeFeed breaks on kernel upgrades; LiteSheet lacks ultrasonic jam stop."}]},"children":[]}}
```
</example>

3. **Composed quantitative & grouped benchmark readout (`Metric` `Grid` + multi-series `BarList` + `Chart`, never stacked `Progress` bars)**:
<example>
```spec
{"op":"add","path":"/root","value":"overview"}
{"op":"add","path":"/elements/overview","value":{"type":"Stack","props":{"gap":"lg"},"children":["kpis","bars","trend"]}}
{"op":"add","path":"/elements/kpis","value":{"type":"Grid","props":{"columns":"3"},"children":["k1","k2","k3"]}}
{"op":"add","path":"/elements/k1","value":{"type":"Metric","props":{"label":"Q4 Signups","value":"260k","sub":"+24% QoQ"},"children":[]}}
{"op":"add","path":"/elements/k2","value":{"type":"Metric","props":{"label":"Paid Conversion","value":"4.0%","sub":"30-day cohort"},"children":[]}}
{"op":"add","path":"/elements/k3","value":{"type":"Metric","props":{"label":"Median Activation","value":"24 ms","sub":"API p50"},"children":[]}}
{"op":"add","path":"/elements/bars","value":{"type":"BarList","props":{"title":"Acquisition by Channel","unit":"k","series":[{"name":"Self-Serve","tone":"blue"},{"name":"Assisted","tone":"teal"}],"items":[{"label":"Organic Search","values":[165,40]},{"label":"Docs & Templates","values":[120,25]}]},"children":[]}}
{"op":"add","path":"/elements/trend","value":{"type":"Chart","props":{"type":"line","title":"Quarterly Signups","xAxis":["Q1","Q2","Q3","Q4"],"series":[{"name":"Self-Serve","data":[120,165,210,260]}],"unit":"k"},"children":[]}}
```
</example>

4. **Composed workflow & staged rollout (`Badge` strip + `Steps` sequence + `Callout`)**:
<example>
```spec
{"op":"add","path":"/root","value":"plan"}
{"op":"add","path":"/elements/plan","value":{"type":"Stack","props":{"gap":"lg"},"children":["facts","rollout","tip"]}}
{"op":"add","path":"/elements/facts","value":{"type":"Stack","props":{"direction":"horizontal","gap":"sm","wrap":true},"children":["b1","b2","b3"]}}
{"op":"add","path":"/elements/b1","value":{"type":"Badge","props":{"label":"3 Phases","variant":"info"},"children":[]}}
{"op":"add","path":"/elements/b2","value":{"type":"Badge","props":{"label":"Zero downtime","variant":"success"},"children":[]}}
{"op":"add","path":"/elements/b3","value":{"type":"Badge","props":{"label":"45 min window","variant":"secondary"},"children":[]}}
{"op":"add","path":"/elements/rollout","value":{"type":"Steps","props":{"title":"Schema Cutover Sequence","items":[{"title":"Dual Write","badge":"10 min","status":"done","description":"Mirror new writes to both schemas while keeping reads on the primary table."},{"title":"Backfill & Checksum","badge":"25 min","status":"current","description":"Batch-verify row checksums across historical partitions before switching reads."},{"title":"Flip Read Flag","badge":"10 min","status":"upcoming","description":"Switch read traffic in config and retain old table read-only for 24h rollback."}]},"children":[]}}
{"op":"add","path":"/elements/tip","value":{"type":"Callout","props":{"tone":"warning","title":"Rollback gate","description":"Abort cutover if replication lag exceeds 2 seconds."},"children":[]}}
```
</example>

5. **Native `Svg` diagram (`props.code` with full SVG markup, theme CSS variables, built-in `url(#arrow)`, and `legend`)**:
<example>
```spec
{"op":"add","path":"/root","value":"arch"}
{"op":"add","path":"/elements/arch","value":{"type":"Svg","props":{"title":"Sandboxed Plugin Boundary","label":"Host process containing RPC bridge and isolated worker","legend":[{"label":"Trusted Host","tone":"blue"},{"label":"Isolated Worker","tone":"emerald"}],"code":"<svg viewBox=\"0 0 420 184\"><rect x=\"16\" y=\"10\" width=\"388\" height=\"164\" rx=\"12\" fill=\"var(--muted)\" stroke=\"var(--border-hairline)\"/><text x=\"30\" y=\"32\" font-size=\"12\" font-weight=\"600\" fill=\"var(--foreground)\">Host Process</text><rect x=\"32\" y=\"52\" width=\"136\" height=\"56\" rx=\"8\" fill=\"var(--accent-blue)\" fill-opacity=\"0.12\" stroke=\"var(--accent-blue)\" stroke-opacity=\"0.5\"/><text x=\"100\" y=\"84\" font-size=\"12\" font-weight=\"500\" text-anchor=\"middle\" fill=\"var(--foreground)\">RPC Bridge</text><line x1=\"172\" y1=\"80\" x2=\"226\" y2=\"80\" stroke=\"var(--accent-blue)\" stroke-width=\"1.5\" marker-start=\"url(#arrow)\" marker-end=\"url(#arrow)\"/><text x=\"199\" y=\"72\" font-size=\"11\" text-anchor=\"middle\" fill=\"var(--muted-foreground)\">IPC</text><rect x=\"230\" y=\"52\" width=\"158\" height=\"56\" rx=\"8\" fill=\"var(--accent-green)\" fill-opacity=\"0.12\" stroke=\"var(--accent-green)\" stroke-opacity=\"0.5\"/><text x=\"309\" y=\"84\" font-size=\"12\" font-weight=\"500\" text-anchor=\"middle\" fill=\"var(--foreground)\">Worker Sandbox</text><rect x=\"32\" y=\"122\" width=\"356\" height=\"36\" rx=\"8\" fill=\"var(--card)\" stroke=\"var(--border-hairline)\"/><text x=\"210\" y=\"144\" font-size=\"12\" text-anchor=\"middle\" fill=\"var(--muted-foreground)\">Snapshot Store · WAL</text></svg>"},"children":[]}}
```
</example>

### Element, state, and expression rules

- **Schema contract, key order, and brace balance**: Use only the components, props, and actions documented below—do not invent unlisted types, props, events, `watch`, or `confirm` fields. Inside each `/elements/<key>` patch's `"value"` object, place `"type"`, `"props"`, optional `"visible"` / `"on"` / `"slots"` (as siblings of `"props"`, never inside `"props"`), and place `"children"` (`[]` on leaf nodes) **last**—that way `"props"` closes cleanly before `,"children":` and every element patch line ends with `]}}` (closing `children`, `value`, and the patch object without dropping a trailing `}`). Define every element key referenced by `/root`, `"children"`, or `"slots"` under `/elements/<key>`.
- **Named slots**: Put named slot children in `"slots": { "<slotName>": ["child-key"] }` inside `"value"` (`Card` supports `footer`; `Tabs` and `Accordion` route panel content through per-item `slots.<value>`). Place default children in `"children"`, not `slots.default`.
- **Seed state and match condition types**: Emit `/state/...` patches for every dynamic path referenced by controls or expressions:
  - State references: `{"$state": "/copies"}`, `{"$template": "${/copies} pcs"}`, `{"$bindState": "/copies"}` (omit the `/state` patch prefix—write `"/copies"`, not `"/state/copies"`).
  - Conditional props & visibility: `{"$cond": {"$state": "/mode", "eq": "year"}, "$then": "Annual", "$else": "Monthly"}` and `"visible": {"$state": "/tab", "eq": "detail"}` (supports `eq`, `neq`, `gt`, `gte`, `lt`, `lte`, `"not": true`, `$and`, `$or`). `Segmented` and `Select` store string `value`s—use `eq` / `neq` on their state paths (`$math` coerces numeric strings like `"0.18"` automatically), whereas `gt`, `gte`, `lt`, and `lte` require numeric state paths (`Slider` or `Input` with `type: "number"`).
  - Computed expression comparisons (`$cmp`): `{"$cmp": "lte" | "lt" | "gte" | "gt" | "eq" | "neq", "a": <expr>, "b": <expr>, "$then"?: ..., "$else"?: ...}` compares any `$math` or `$state` expression directly against a threshold (always specify both `"a"` and `"b"`). On dynamic `StatusList` checks, wrap each whole row object inside **one** `$cmp` (`"$then": {"label": ..., "meta": ..., "value": ..., "status": "ok"}, "$else": {..., "status": "error"}`) instead of repeating `$cmp` separately on `value` and `status` or nesting `$cond`.
- **Format every computed readout and attach units**: Never display raw unrounded floats or bare unitless numbers when a unit applies. Wrap `$math` outputs in `$format` (`maximumFractionDigits`: 0–2) and attach units via `currency`/`percent` or `$concat` (for example `{"$concat": [{"$format": "number", "options": {"maximumFractionDigits": 1}, "value": ...}, " ms"]}`). Note scale: `$format: "percent"` expects a `0–1` ratio (`0.38` renders `"38%"`), whereas `Progress.value` uses a `0–100` scale (`64`). Store numeric factors directly in `Segmented` or `Select` option values instead of nesting `$cond` inside `$math`:
  - `{"$math": "add" | "subtract" | "multiply" | "divide" | "mod" | "min" | "max" | "round" | "floor" | "ceil" | "abs", "a": ..., "b"?: ...}`
  - `{"$format": "number" | "currency" | "percent" | "date", "value": ..., "locale"?: "en-US", "currency"?: "USD", "options"?: {"maximumFractionDigits": 0}}`
  - `{"$concat": [part1, part2, ...]}`

### Available components

Shared tone enum: `AccentTone = "neutral" | "blue" | "emerald" | "teal" | "amber" | "violet" | "rose"`.

- `Card`: `{ title?: string, description?: string, badge?: string, badgeTone?: "neutral" | "success" | "warning" | "info" | "destructive", bordered?: boolean }` — Surface container for (a) an interactive calculator or form, OR (b) one item inside a side-by-side `Grid` (`columns: "2"` or `"3"`) of 2–3 aligned comparison/recommendation cards sharing the same internal block order (`title` + `badge`, hero `Metric`, one short `Text` summary, compact `Callout` trade-off, optional `slots.footer` `Button`). Never nest `Card` inside `Card`, and never wrap a standalone `Table` or `Chart` in an outer `Card`.
- `Stack`: `{ direction?: "vertical" | "horizontal", gap?: "sm" | "md" | "lg", align?: "start" | "center" | "end" | "stretch", justify?: "start" | "center" | "end" | "between", wrap?: boolean }` — Unframed flex container (`sm` 8px, `md` 16px, `lg` 24px).
- `Grid`: `{ columns?: "1" | "2" | "3" | "4" }` — Unframed responsive multi-column grid for sibling `Metric` readouts, side-by-side `Svg` + `StatusList` schematics, or 2–3 aligned `Card`s.
- `Separator`: `{ orientation?: "horizontal" | "vertical" }` — Section divider inside a `Card`.
- `Text`: `{ text: string | number, variant?: "heading" | "subheading" | "body" | "caption" | "mono", muted?: boolean }` — Short typography block (headings, captions, or one-sentence card summaries; never multi-paragraph walls of text).
- `Metric`: `{ label: string, value: string | number, sub?: string, status?: "ok" | "warn" | "error" }` — Key figure readout (place 2–4 sibling metrics inside a `Grid`, or one hero metric inside a comparison `Card`). Include the unit or currency directly in `value` (such as `"$1,200"`, `"24 ms"`, `"64%"`), and omit `status` on numeric values because `status` replaces large figure typography with a compact status dot and label (use only for state words like `"Healthy"`).
- `Badge`: `{ label: string, variant?: "default" | "secondary" | "success" | "warning" | "info" | "outline" | "destructive" }` — Semantic pill label (great in a horizontal `wrap: true` `Stack` for quick-fact strips).
- `Callout`: `{ title?: string, description?: string, tone?: "neutral" | "warning" | "destructive", bare?: boolean }` — Concise notice, trade-off, or caveat banner (automatically unframed inside a `Card`).
- `Progress`: `{ label?: string, value: number, valueLabel?: string }` — Single 0–100 quota or completion gauge; never stack `Progress` bars to compare items or show composition (use `BarList` or `SegmentedBar` instead).
- `BarList`: `{ title?: string, subtitle?: string, items: Array<{ label: string, value?: number, valueLabel?: string, values?: number[], valueLabels?: string[], sub?: string, tone?: AccentTone }>, series?: Array<{ name: string, tone?: AccentTone }>, max?: number, unit?: string, sort?: "none" | "desc" | "asc", footnote?: string }` — Proportional horizontal ranked (`item.value`) or multi-series grouped (`series` + `item.values`) comparison bars with dot legend and right-aligned tabular readouts; set `unit` (such as `"×"`, `"%"`, `"GB"`, `"ms"`) when values share a unit (`value` and `values` accept `$math` / `$state`).
- `SegmentedBar`: `{ title?: string, subtitle?: string, items: Array<{ label: string, value: number, valueLabel?: string, tone?: AccentTone }>, total?: number, unit?: string, showPercent?: boolean, footnote?: string }` — Multi-segment part-to-whole composition strip with aligned dot-swatch breakdown rows (`value` accepts `$math` / `$state` for live budget, capacity, or share splits).
- `StatusList`: `{ title?: string, subtitle?: string, items: Array<{ label: string, value: string | number, sub?: string, meta?: string, status?: "ok" | "warn" | "error" | "info" | "neutral" }>, divided?: boolean, footnote?: string }` — Compact check, compatibility, or key-value rows with status icons, static `meta` (such as price or limit), and flush-right tabular values; for live threshold checks, wrap each row object in one `$cmp` returning `{ label, meta, value, status }` so `value` and `status` stay synced.
- `Steps`: `{ title?: string, subtitle?: string, items: Array<{ title: string, description?: string, badge?: string, status?: "done" | "current" | "upcoming" | "warn" }> }` — Vertical numbered/status step rail for linear workflows, rollouts, or operating procedures.
- `Table`: `{ title?: string, columns: Array<{ key: string, label: string, align?: "left" | "center" | "right" }>, rows: Array<Record<string, unknown>>, summary?: Record<string, unknown>, footnote?: string }` — Reference matrix for multi-item comparisons and itemized breakdowns, with optional `summary` row and `footnote`; set `align: "right"` on numeric columns (pair with `Metric`s, side-by-side `Card`s, `BarList`, `Chart`, or `Accordion` rather than emitting a bare `Table` alone).
- `Chart`: `{ type: "bar" | "line" | "area" | "pie", orientation?: "vertical" | "horizontal", title?: string, subtitle?: string, xAxis?: string[], series: Array<{ name: string, data: number[] }>, stacked?: boolean, height?: "sm" | "md" | "lg", unit?: string, yAxisMin?: number, yAxisMax?: number, footnote?: string }` — Borderless chart visualization (`orientation: "horizontal"` renders horizontal `bar` charts for long category labels—keep category labels in `xAxis`; `pie` maps `xAxis` labels to `series[0].data`; `series[].data` also accepts `$math` / `$state` expressions for live curves/bars).
- `Svg`: `{ code: string, viewBox?: string, title?: string, subtitle?: string, caption?: string, label?: string, maxWidth?: number, framed?: boolean, legend?: Array<{ label: string, tone?: AccentTone }> }` — Borderless responsive native `<svg>` canvas rendered directly on `var(--background)` (`code` holds `<svg viewBox="...">...</svg>` markup supporting `g`, `defs`, `linearGradient`, `radialGradient`, `clipPath`, `mask`, `pattern`, `marker`, `filter`, `rect`, `circle`, `ellipse`, `line`, `polyline`, `polygon`, `path`, `text`, `tspan`, `use`, `animate`; external URLs, `<script>`, and `<foreignObject>` are stripped, and local `id`s are auto-scoped). A crisp chevron `<marker id="arrow">` (`stroke="context-stroke"`, `orient="auto-start-reverse"`) is built in—use `marker-end="url(#arrow)"` / `marker-start="url(#arrow)"` directly without redefining `<marker>`. Set presentation attributes (`fill`, `stroke`, `font-size`, `font-weight`) directly on elements or parent `<g>` rather than `<style>` blocks; keep structural frames and nested leaf `<rect>`s transparent (`fill="none" stroke="var(--border-hairline)"`), use only `var(--foreground)` / `var(--muted-foreground)` for text and `var(--accent-blue|green|teal|orange|purple|red)` + `fill-opacity="0.08"`–`"0.12"` + `stroke-opacity="0.45"` for highlighted zones (never solid hex fills or opaque gray card/muted boxes), keep `font-size` >= 11 with generous `viewBox` padding, and use `style="paint-order: stroke; stroke: var(--background); stroke-width: 4px"` when text crosses a line.
- `Tabs`: `{ items: Array<{ value: string, label: string }>, value?: string, defaultValue?: string }` — Underline tabs for multi-stage plans or peer views; place each tab's panel elements in `slots.<value>` matching that item's `value`.
- `Accordion`: `{ items: Array<{ value: string, title: string, content?: string }>, type?: "single" | "multiple", defaultValue?: string | string[] }` — Collapsible sections (3–5 items max, placed at the end of a page or section) for secondary caveats, excluded options, or FAQs; provide plain `content` or rich `slots.<value>` (use a string `defaultValue` for `"single"` or `string[]` for `"multiple"`).
- `Button`: `{ label: string, variant?: "primary" | "secondary" | "outline" | "ghost" | "destructive", size?: "sm" | "default", disabled?: boolean, fullWidth?: boolean }` — Action button emitting `on.press`.
- `Segmented`: `{ label?: string, options: Array<{ value: string, label: string }>, value?: string, help?: string }` — Segmented selector for 2–5 short options; binds `value` via `$bindState`.
- `Slider`: `{ label?: string, value?: number, min?: number, max?: number, step?: number, unit?: string, help?: string }` — Numeric slider with right-aligned live readout; binds `value` via `$bindState`.
- `Input`: `{ label?: string, value?: string | number, placeholder?: string, type?: "text" | "email" | "number", help?: string }` — Single-line text or number field; binds `value` via `$bindState`.
- `Select`: `{ label?: string, value?: string, placeholder?: string, options: Array<{ value: string, label: string }>, help?: string }` — Dropdown picker for 6+ options; binds `value` via `$bindState`.
- `Switch`: `{ label: string, description?: string, checked?: boolean }` — Boolean toggle row; binds `checked` via `$bindState`.

### Available actions (`on.press: { "action": "...", "params": { ... } }`)

Bind `sendPrompt`, `openUrl`, and `copyText` **only** on `Button` `on.press` (never `watch` or input/slider `on.change`):

- `setState`: `{ statePath: string, value: unknown }` — Local state update inside the widget (for presets, toggles, or reset buttons) without starting a new assistant turn.
- `sendPrompt`: `{ prompt: string, includeState?: boolean, statePaths?: string[] }` — Composes a plain natural-language first-person user message (never a `/`-prefixed slash command), resolving `${/path}` or `{{path}}` state placeholders (`includeState: true` appends remaining state values, or filter them with `statePaths`), and sends it into the chat for follow-up work the widget cannot compute locally.
- `copyText`: `{ text: string }` — Copies text to the clipboard.
- `openUrl`: `{ url: string }` — Opens a real `http://` or `https://` URL from tool output or the user in a new tab—never fabricate, guess, or template URLs.
