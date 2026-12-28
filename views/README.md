# MCP Apps and the markdown editor

Pages that a chat app shows for one of scrim's MCP tools. What each does for
the person using it is in the [MCP reference](../docs/mcp.md#mcp-apps). The hub's
[markdown editor](#the-markdown-editor) is built here too.

Each `<app>.html` here becomes one self-contained file in
`internal/mcpserver/views/`, which is committed and embedded in the binary. The
editor becomes `internal/server/assets/editor.html.gz`. Run `make views` after a
change and commit the result; CI compares the two. A
Dependabot bump that changes the output needs the same on its branch.

| Path | |
|---|---|
| `<app>.html`, `src/<app>/` | One app: `main.ts` draws it, the modules without a DOM have `*.test.ts` files |
| `src/shared/host.ts` | `startApp`: connection, theme, tool calls, opening links, passing text to the chat, and the loading, error and cancelled states |
| `src/shared/words.ts`, `agents.ts` | How people, times and agents are named |
| `src/shared/dom.ts`, `base.css` | Building and repainting the page, and the shared look |

## Try a change

```bash
npm ci
VIEWS_OUT=/tmp/views npm run watch
SCRIM_VIEWS_DIR=/tmp/views scrim mcp --hub http://127.0.0.1:PORT --http 127.0.0.1:PORT
```

Use a hub with throwaway data and any MCP Apps host, such as `basic-host` in
[ext-apps](https://github.com/modelcontextprotocol/ext-apps). `SCRIM_VIEWS_DIR`
is read on every request, so calling the tool again shows the new build.

## The markdown editor

`editor.html` and `src/editor/` are the page behind the hub's **Edit** button
([PRD §7.11](../docs/PRD.md#711-editing-markdown-in-the-browser)). It is not an MCP
App: it talks to the canvas shell (`internal/server/templates/edit.html.tmpl`)
over a `MessageChannel` and can't call the hub itself.

| File | |
|---|---|
| `main.ts` | The page: [Milkdown](https://milkdown.dev) with only the parts markdown needs, and the clash notice |
| `sync.ts` | When to save, retry, merge or ask. No DOM; `sync.test.ts` |
| `merge.ts` | Merging two changes to one text. `merge.test.ts` |
| `carry.ts` | Making a change from elsewhere on screen without moving the cursor or what is being typed. `carry.test.ts` |
| `restore.ts` | Putting the file's own spelling back where the editor would write the same thing differently. `restore.test.ts` |
| `write.ts` | Writing out only the blocks that changed, so that a long file saves as fast as a short one. `write.test.ts` |
| `file.ts` | Bytes to text and back, front matter, line endings. `file.test.ts` |

Its size is a contract too: import single Milkdown features, not the full
`Crepe` editor, which adds a code editor and math.

## Add an app

1. Add `<app>.html` and `src/<app>/main.ts`, which calls `startApp`.
2. In `internal/mcpserver`, call `registerApp` and give one tool
   `Meta: appMeta("<app>")`. A chat app opens the page on every call of that
   tool, so don't link one that agents call for their own work. Add the pair to
   `appTools` in `apps_test.go`, and the tool to `toolScopes` in `oauth.go`.
3. Cover what needs a browser in `test/browser` with `openApp` (`lib/chat.js`).

Rules the shared code can't enforce:

- Text from a canvas or a person goes in as text, never as HTML. `el` does that.
- Don't use a `<form>`. A chat app may block forms, and then a submit does
  nothing at all.
- A chat opened again later replays the old result. If it may be out of date,
  read it again on open, and date it if that fails.
- Show errors in plain words (`whyNot`), without ids or tool names.
- Color comes from the chat app: `--main` for the main button, `--accent` for
  small accents. Don't give scrim a color of its own.
- No heights in `vh` or similar: the frame takes its height from the page.
- Hide what the chat app can't do (`host.canCall`, `host.canOpen`, `host.chat`).
- A write whose answer got lost is not a failure and not a success. Read the
  state again and show that.
