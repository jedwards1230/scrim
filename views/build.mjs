// Builds every page, that is every *.html next to this file, into the Go package
// that embeds it. vite-plugin-singlefile inlines one page per build, so each
// page is a build of its own and a change to one leaves the others' output alone.
import { existsSync, readdirSync, readFileSync } from "node:fs";
import path from "node:path";
import { gunzipSync, gzipSync } from "node:zlib";
import { build } from "vite";
import { viteSingleFile } from "vite-plugin-singlefile";

const root = import.meta.dirname;
const watch = process.argv.includes("--watch") ? {} : null;

// The markdown editor is large, so it is committed the way it is sent.
// Compressors differ between machines: a file that already holds this page is
// left alone, so that CI can compare what is committed.
const compressed = (outDir) => ({
  name: "compressed",
  enforce: "post",
  generateBundle: {
    order: "post",
    handler(_, bundle) {
      for (const [name, file] of Object.entries(bundle)) {
        const target = path.join(outDir, `${name}.gz`);
        const page = Buffer.from(file.source);
        delete bundle[name];
        if (existsSync(target) && gunzipSync(readFileSync(target)).equals(page)) continue;
        this.emitFile({ type: "asset", fileName: `${name}.gz`, source: gzipSync(page, { level: 9 }) });
      }
    },
  },
});

for (const page of readdirSync(root).filter((name) => name.endsWith(".html"))) {
  const editor = page === "editor.html";
  const outDir = editor
    ? path.join(root, "../internal/server/assets")
    : (process.env.VIEWS_OUT ?? path.join(root, "../internal/mcpserver/views"));
  await build({
    root,
    configFile: false,
    plugins: [viteSingleFile(), editor && compressed(outDir)],
    build: {
      target: "es2022",
      // New enough for light-dark(). For older ones it is rewritten to follow
      // the system's theme, which is wrong when the chat app uses the other.
      cssTarget: ["chrome123", "firefox120", "safari17.5"],
      rollupOptions: { input: path.join(root, page) },
      outDir,
      emptyOutDir: false, // Go files and other assets live there too
      watch,
    },
  });
}
