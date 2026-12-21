# Canvas design checklist

Terse reference for authoring a scrim canvas's HTML/CSS/JS. Load
`artifact-design` (and `dataviz` for any chart/graph) before writing content
if those skills are available — this is a supplement, not a replacement.

- **Name the posture first**: is this canvas a one-off document/report
  (optimize for readability, article-like) or an interactive UI/dashboard
  (optimize for information density, live updates)? Pick one explicitly
  before styling — it drives every other decision below.
- **Theme via tokens, not hardcoded colors**: use `prefers-color-scheme` for
  light/dark rather than baking in one palette.
- **Self-contained by default**: no CDN/external fetches for anything that
  could be inlined. Exception: a canvas that's deliberately a dashboard for a
  live LAN/local service (e.g. visualizing homelab data) legitimately fetches
  from that service — that's the canvas's actual purpose, not a violation.
- **The canvas runs in a sandboxed frame** (opaque origin, no
  `allow-same-origin`). Load the canvas's own files by **relative** URL
  (`fetch('data.json')`, `<img src="chart.png">`): those carry the frame's
  credential, an absolute `/c/<id>/...` path does not. `localStorage`,
  `sessionStorage`, IndexedDB and `document.cookie` throw. A fetch to an
  outside service arrives with `Origin: null`, so it needs that service to
  answer CORS with `*`.
- **Persist state with `scrim.storage`, hub only.** On a hub the frame has
  `scrim.storage.get(key)` / `.set(key, value)` / `.delete(key)` / `.list()`,
  all promises; values are any JSON, up to 64 KiB. Default scope is private to
  the signed-in viewer; pass `{scope: "shared"}` for one copy everyone who can
  view reads (writing it needs write access). `get` of an unset key resolves
  `null`; failures reject with an `Error` whose `.code` says why
  (`login_required` for a share-link visitor or an Open hub). The local daemon
  has none of it: feature-detect `window.scrim?.storage` and fall back to
  memory or the URL hash. Never assume it, and never put secrets in it.
- **`overflow-x: auto`** on tables, code blocks, and wide diagrams — never let
  the page itself scroll horizontally.
- **`font-variant-numeric: tabular-nums`** (or equivalent) on aligned numeric
  columns.
