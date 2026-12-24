// Builds the real binary and the fake IdP once per run, into a temp dir that
// is removed afterwards.
import { execFileSync } from "node:child_process";
import { mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";

const REPO_ROOT = path.resolve(import.meta.dirname, "../../..");

export default function build() {
  const dir = mkdtempSync(path.join(tmpdir(), "scrim-browser-bin-"));
  const goBuild = (out, pkg) =>
    execFileSync("go", ["build", "-o", path.join(dir, out), pkg], { cwd: REPO_ROOT, stdio: "inherit" });
  goBuild("scrim", ".");
  goBuild("fakeidp", "./internal/oidc/oidctest/fakeidp");
  process.env.SCRIM_BROWSER_BIN_DIR = dir;
  return () => rmSync(dir, { recursive: true, force: true });
}
