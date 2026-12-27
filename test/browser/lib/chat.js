// Plays a chat app that shows MCP Apps: it calls a tool on a real `scrim mcp`,
// loads the tool's app into a sandboxed frame, and answers the app's messages.
// Both pages are made up here, so nothing leaves the machine.
const CHAT = "http://chat.invalid/";
const APP = "http://app.invalid/";

// What a strict chat app allows: the page's own inline code and nothing from
// the network. The sandbox gives it an origin of its own.
const APP_POLICY = "sandbox allow-scripts; default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; img-src data:; font-src data:";

const CHAT_PAGE = `<!doctype html><body style="margin:0"><iframe style="border:0;width:100%;height:1000px"></iframe><script>
  const frame = document.querySelector("iframe");
  addEventListener("message", async (event) => {
    if (event.source !== frame.contentWindow) return;
    for (const answer of await fromApp(event.data)) frame.contentWindow.postMessage(answer, "*");
  });
  frame.src = ${JSON.stringify(APP)};
</script>`;

export async function mcpRequest(url, method, params) {
  const response = await fetch(url, {
    method: "POST",
    headers: { "Content-Type": "application/json", Accept: "application/json, text/event-stream" },
    body: JSON.stringify({ jsonrpc: "2.0", id: 1, method, params }),
  });
  const text = await response.text();
  if (!response.ok) throw new Error(`${method}: HTTP ${response.status} ${text}`);
  const answer = JSON.parse(text.startsWith("{") ? text : text.match(/^data: (.+)$/m)[1]);
  if (answer.error) throw new Error(`${method}: ${answer.error.message}`);
  return answer.result;
}

// openApp calls the tool and shows its app. can lists the host's capabilities;
// result stands in for the tool's own result, and null means the call was
// cancelled. onCall sees every tool call of the app first and may answer it.
// theme is the chat's own, whatever the system's is. Returns the app's frame,
// all it handed to the chat and the pages it had opened.
export async function openApp(page, url, tool, args, { can = {}, result, theme = "light", onCall = () => undefined } = {}) {
  const { tools } = await mcpRequest(url, "tools/list", {});
  const uri = tools.find(({ name }) => name === tool)._meta.ui.resourceUri;
  const { contents } = await mcpRequest(url, "resources/read", { uri });
  const opened = result === undefined ? await mcpRequest(url, "tools/call", { name: tool, arguments: args }) : result;
  const handed = [];
  const links = [];

  const answers = {
    "ui/initialize": () => ({
      protocolVersion: "2026-01-26",
      hostInfo: { name: "test chat", version: "1" },
      hostCapabilities: { serverTools: {}, ...can },
      hostContext: { theme, locale: "en-GB", timeZone: "UTC" },
    }),
    "tools/call": async (params) => (await onCall(params)) ?? mcpRequest(url, "tools/call", params),
    "ui/message": (params) => (handed.push(params), {}),
    "ui/update-model-context": (params) => (handed.push(params), {}),
    "ui/open-link": ({ url }) => (links.push(url), {}),
  };
  await page.exposeFunction("fromApp", async ({ id, method, params }) => {
    if (method === "ui/notifications/initialized") {
      const notify = (name, body) => ({ jsonrpc: "2.0", method: `ui/notifications/${name}`, params: body });
      return [notify("tool-input", { arguments: args }), opened ? notify("tool-result", opened) : notify("tool-cancelled", { reason: "stopped" })];
    }
    if (id === undefined || !method) return [];
    try {
      return [{ jsonrpc: "2.0", id, result: await answers[method](params) }];
    } catch (error) {
      return [{ jsonrpc: "2.0", id, error: { code: -32603, message: error.message } }];
    }
  });
  await page.route(CHAT, (route) => route.fulfill({ contentType: "text/html", body: CHAT_PAGE }));
  await page.route(APP, (route) =>
    route.fulfill({ contentType: "text/html; charset=utf-8", headers: { "Content-Security-Policy": APP_POLICY }, body: contents[0].text }),
  );
  await page.goto(CHAT);
  return { app: page.frameLocator("iframe"), handed, links };
}
