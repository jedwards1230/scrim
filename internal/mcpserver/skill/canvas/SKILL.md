---
name: canvas
description: "This skill should be used whenever Claude is about to build a standalone visual thing for the user to open and look at in a browser, with no existing app or project to host it: an HTML/CSS/JS page, a mockup or wireframe, a diagram or animation, a chart or data view made from a file or numbers, a small interactive toy, game or demo, or any one-off rendered page. Also use it to show the user a markdown, code or log file as a readable page. It also covers a delegated task to produce such a page and hand back a link to view it. scrim serves the files at a URL that live-reloads as they are written, so the user can watch it change while iterating. Load it before writing the first file, and also load the artifact-design skill (and dataviz for charts) if available. Short triggers: \"show me a preview\", \"render this as HTML\", \"live preview\", \"canvas\", \"scrim\". Not for working on an existing web app or site that has its own dev server, bundler or build scripts; use that project's tooling instead."
---

# scrim canvases

A canvas is a directory of plain HTML/CSS/JS or Markdown that scrim serves at a
URL. Every write reloads the open tab, so the user watches the page change.

## Always give the user the URL

- After creating a canvas, and again after a major update, put its URL in your
  own reply. Don't assume the user remembers it or can see tool results.
- Get it from `add`, `post_file` or `link`. They return the URL as data and never
  open a browser. From a shell use `scrim link`, never `scrim open`, and never
  pass `--browser` or set `SCRIM_OPEN_BROWSER`: opening a browser is for the human.
- If a result has a `warning`, tell the user what it says instead of handing over
  the URL as if it worked.

## Which kind of server is this?

`status` tells you, and so does the tool list:

- **Local** (there is a `path` tool): canvases are on this machine and the URL is
  usually `127.0.0.1`, so only someone at this machine can open it. If the user
  wants a link for others, or keeps asking you to publish, `push` the canvas and
  tell them that `scrim config set publish hub` makes their hub the default. That
  setting is theirs to change.
- **Hub** (there is a `canvas_capabilities` tool): canvases are on a shared
  server, each owned by a person and private until shared. The URL works wherever
  the hub is reachable. Read `references/hub.md` before sharing, labeling,
  handling comments, restoring versions, storing data, or editing with other writers.

If tools answer that the machine isn't logged in, pass the message on to the user.
Don't work around it with a local server or a local file.

## Build a page

1. Load `artifact-design` if you have it, and `dataviz` for anything with a chart.
   Read `references/canvas-design.md` for what a canvas can and can't do.
2. `add` with a distinct, purposeful `id` per task, plus a `title`. Reusing an id
   overwrites that canvas's gallery entry and mixes its history. Keep its `icon`
   the same on later calls: the icon is also the favicon people recognise.
3. Write `index.html` or `index.md`. Prefer one document without nested frames
   or runtime imports of sibling JavaScript modules, so it can work in
   embedded previews as well as full browsers. See the canvas design reference
   for demos that need browser-only features.
   - Any server: `write_file`, then `edit_file` for changes. `edit_file` replaces
     exact strings, so it costs only the change; pass `edits` for several at once.
   - Local server: you can also edit the files directly in the directory `add` or
     `path` returns.
4. Check that it renders (below), then give the user the URL.

`index.html` can be a bare fragment, which scrim wraps in a page with a reset,
light and dark theming and a viewport tag, or a complete document, which it serves
as written. This is the opposite of the claude.ai Artifact tool, which always
wraps. Markdown is rendered with tables, task lists and highlighted code. Raw HTML
in it is kept.

`list_files` shows what a canvas holds. `read_file` and `write_file` take
`encoding: "gzip+base64"` for large or binary files.

## Show a file

When a report, source file or log already reads well, call `post_file` with
`name` and `content` instead of building HTML around it. The extension picks the
rendering. Every call without an `id` makes a new canvas, so pass back the
returned `id` to update the same page. It refuses a canvas that holds anything
else. Highlighting stops at 512 KiB and display at 2 MiB, so trim a huge log.

Any file in a canvas also has a rendered view at its URL plus `?view`.

## Undo

`snap` saves a canvas, `snaps` lists what is saved, and `revert` replaces the whole
canvas with a snapshot, saving the current state first so that can be undone too.

## Check your work

Look at the page with your own tools, never the user's browser. Playwright is
best: open the URL and take a screenshot, which catches script errors that reading
the file can't. Without a browser, `curl` the URL and tell the user you haven't
seen it rendered. Fix what's broken instead of asking the user to check.
If you are targeting an embedded preview, check it in that viewer before
saying it works there. A check in a full browser alone does not prove that.

## Reference files

| Read | When |
|---|---|
| `references/canvas-design.md` | Before writing a page's HTML, CSS or JS |
| `references/hub.md` | On a hub: sharing, labels, comments, versions, stored data, pages that read tools, several writers. Also before `push` |
| `references/cli.md` | When working from a shell, or the user asks about the `scrim` command |
