// Builds every app, that is every *.html next to this file, into the Go package
// that embeds them. vite-plugin-singlefile inlines one page per build, so each
// app is a build of its own and a change to one leaves the others' output alone.
import { readdirSync } from "node:fs";
import path from "node:path";
import { build } from "vite";
import { viteSingleFile } from "vite-plugin-singlefile";

const root = import.meta.dirname;
const watch = process.argv.includes("--watch") ? {} : null;

for (const page of readdirSync(root).filter((name) => name.endsWith(".html"))) {
  await build({
    root,
    configFile: false,
    plugins: [viteSingleFile()],
    build: {
      target: "es2022",
      // New enough for light-dark(). For older ones it is rewritten to follow
      // the system's theme, which is wrong when the chat app uses the other.
      cssTarget: ["chrome123", "firefox120", "safari17.5"],
      rollupOptions: { input: path.join(root, page) },
      outDir: process.env.VIEWS_OUT ?? path.join(root, "../internal/mcpserver/views"),
      emptyOutDir: false, // views.go lives there too
      watch,
    },
  });
}
