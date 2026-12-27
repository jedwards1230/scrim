# MCP Apps

Pages that a chat app shows for one of scrim's MCP tools. What each does for
the person using it is in the [MCP reference](../docs/mcp.md#mcp-apps).

Each `<app>.html` here becomes one self-contained file in
`internal/mcpserver/views/`, which is committed and embedded in the binary. Run
`make views` after a change and commit the result; CI compares the two. A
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
