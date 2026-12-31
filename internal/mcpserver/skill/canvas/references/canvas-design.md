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
- **Keep embedded previews useful.** Some viewers block nested iframes or
  cannot resolve JavaScript imports of sibling files, even if the entry script
  loads. Use sections, tabs, or dialogs in one document, and bundle JavaScript
  into one entry script with no runtime imports of canvas modules. If the full
  demo needs nested frames or other browser-only features, put a useful summary
  or static preview in the outer document. In your reply, give the canvas URL
  and tell the reader to open it in a full browser for the interactive version.
- **The canvas runs in a sandboxed frame** (opaque origin, no
  `allow-same-origin`). Load the canvas's own files by **relative** URL
  (`fetch('data.json')`, `<img src="chart.png">`): those carry the frame's
  credential, an absolute `/c/<id>/...` path does not. `sessionStorage`,
  IndexedDB and `document.cookie` throw, and so does `localStorage` outside a
  hub. A fetch to an
  outside service arrives with `Origin: null`, so it needs that service to
  answer CORS with `*`.
- **On a hub, `localStorage` just works** (hub 0.54.0 or newer): synchronous,
  saved per signed-in viewer, on all their devices, up to 64 Mi characters per
  canvas. Use it for one person's settings, drafts and progress. All of it loads
  with every page, so keep large files as canvas files. A share-link visitor's or
  an Open hub visitor's items last until they reload. On the local daemon it
  throws: wrap the first read in `try` and fall back to memory.
- **Share state, or let an agent read it, with `scrim.storage`, hub only.** The
  frame has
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
