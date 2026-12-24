// Use a caller's prebuilt binaries or build both once per Playwright run.
import { execFileSync } from "node:child_process";
import { accessSync, constants, mkdtempSync, rmSync, statSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";

const REPO_ROOT = path.resolve(import.meta.dirname, "../../..");

export default function build() {
  const prebuilt = process.env.SCRIM_BROWSER_BIN_DIR;
  if (prebuilt !== undefined) {
    if (!path.isAbsolute(prebuilt)) throw new Error("SCRIM_BROWSER_BIN_DIR must be absolute");
    for (const name of ["scrim", "fakeidp"]) {
      const file = path.join(prebuilt, name);
      if (!statSync(file, { throwIfNoEntry: false })?.isFile()) {
        throw new Error(`SCRIM_BROWSER_BIN_DIR must contain a regular file named ${name}`);
      }
      accessSync(file, constants.X_OK);
    }
    return;
  }

  const dir = mkdtempSync(path.join(tmpdir(), "scrim-browser-bin-"));
  const cleanup = () => {
    delete process.env.SCRIM_BROWSER_BIN_DIR;
    rmSync(dir, { recursive: true, force: true });
  };
  const goBuild = (out, pkg) =>
    execFileSync("go", ["build", "-o", path.join(dir, out), pkg], { cwd: REPO_ROOT, stdio: "inherit" });
  try {
    goBuild("scrim", ".");
    goBuild("fakeidp", "./internal/oidc/oidctest/fakeidp");
  } catch (error) {
    cleanup();
    throw error;
  }
  process.env.SCRIM_BROWSER_BIN_DIR = dir;
  return cleanup;
}
