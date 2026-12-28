#!/usr/bin/env python3
"""Check that an agent reads scrim's guide before it makes a canvas.

Runs each prompt in test/skill-prompts through `claude -p` with only this
checkout's scrim MCP server, and looks at the order of the tool calls. A CSV with
the same name as a prompt is put in the folder Claude works in. `claude -p`
doesn't load skills from MCP servers, so this covers the `guide` fallback. Check
the native skill by hand, in a terminal session.

A prompt passes when `guide` comes before the first call that writes. A prompt
tagged `negative` passes when scrim isn't used at all. Writes are refused, so no canvas
is made. This calls a model and costs money; CI doesn't run it.

    go build -o /tmp/scrim-check/scrim . && scripts/skill-trigger-check.py /tmp/scrim-check/scrim
"""

import concurrent.futures
import json
import os
import pathlib
import shutil
import subprocess
import sys
import tempfile

PROMPTS = pathlib.Path(__file__).resolve().parent.parent / "test/skill-prompts"
READS = {"guide", "list", "link", "status", "path", "snaps", "list_files", "read_file", "list_grants"}
PREFIX = "mcp__scrim__"


def tool_calls(scrim, prompt, data):
    with tempfile.TemporaryDirectory(prefix="scrim-check-") as tmp:
        work = pathlib.Path(tmp, "work")
        work.mkdir()
        if data.exists():
            shutil.copy(data, work)
        server = {"command": scrim, "args": ["mcp", "--dir", f"{tmp}/dir", "--port", "17977"],
                  # Ignore this machine's own scrim settings and hub login.
                  "env": {"XDG_CONFIG_HOME": f"{tmp}/config", "SCRIM_CONFIG_FILE": os.devnull}}
        proc = subprocess.run(
            ["claude", "-p", "--output-format", "stream-json", "--verbose", "--no-session-persistence",
             "--setting-sources", "", "--strict-mcp-config",
             "--mcp-config", json.dumps({"mcpServers": {"scrim": server}}),
             "--allowedTools", PREFIX + "guide", "--disallowedTools", "Bash,Write,Edit,Agent"],
            input=prompt, cwd=work, capture_output=True, text=True, timeout=300,
            # No settings are loaded, so a DISABLE_AUTOUPDATER there doesn't count.
            env={**os.environ, "DISABLE_AUTOUPDATER": "1"})
    calls, connected, result = [], False, ""
    for line in proc.stdout.splitlines():
        event = json.loads(line)
        if event.get("subtype") == "init":
            connected = PREFIX + "guide" in event.get("tools", [])
        if event.get("type") == "result":
            result = event.get("result", "")
        if event.get("type") == "assistant":
            calls += [b["name"] for b in event["message"]["content"] if b["type"] == "tool_use"]
    if proc.returncode or not connected:
        raise RuntimeError(f"claude exited {proc.returncode}, scrim connected: {connected}: {result} {proc.stderr[-500:]}")
    return calls


def check(scrim, path):
    _, head, prompt = path.read_text().split("---\n", 2)
    calls = [c.removeprefix(PREFIX) for c in tool_calls(scrim, prompt.strip(), path.with_suffix(".csv")) if c.startswith(PREFIX)]
    writes = [i for i, c in enumerate(calls) if c not in READS]
    if "negative" in head:
        ok = not calls
    else:
        ok = "guide" in calls and (not writes or calls.index("guide") < writes[0])
    return ok, calls


def main():
    if len(sys.argv) != 2:
        sys.exit(__doc__)
    scrim = str(pathlib.Path(sys.argv[1]).resolve())
    prompts = sorted(PROMPTS.glob("*.md"))
    if not prompts:
        sys.exit(f"no prompts in {PROMPTS}")
    failed = False
    with concurrent.futures.ThreadPoolExecutor(2) as pool:
        runs = [(p.stem, pool.submit(check, scrim, p)) for p in prompts]
        for name, run in runs:
            try:
                ok, calls = run.result()
            except (RuntimeError, subprocess.TimeoutExpired) as err:
                ok, calls = False, err
            failed |= not ok
            print("PASS" if ok else "FAIL", name, calls, flush=True)
    sys.exit(failed)


if __name__ == "__main__":
    main()
