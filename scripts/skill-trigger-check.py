#!/usr/bin/env python3
"""Check that an agent reads scrim's guide before it makes a canvas.

Runs each prompt in plugins/scrim/evals through `claude -p` with only this
checkout's scrim MCP server, and looks at the order of the tool calls. `claude -p`
doesn't load skills from MCP servers, so this covers the `guide` fallback. Check
the native skill by hand, in a terminal session.

A prompt passes when `guide` comes before the first call that writes. A prompt
tagged `negative` passes when nothing is written. Writes are refused, so no canvas
is made. This calls a model and costs money; CI doesn't run it.

    go build -o /tmp/scrim-check/scrim . && scripts/skill-trigger-check.py /tmp/scrim-check/scrim
"""

import concurrent.futures
import json
import pathlib
import subprocess
import sys
import tempfile

PROMPTS = pathlib.Path(__file__).resolve().parent.parent / "plugins/scrim/evals"
READS = {"guide", "list", "link", "status", "path", "snaps", "list_files", "read_file", "list_grants"}
PREFIX = "mcp__scrim__"


def tool_calls(scrim, prompt):
    with tempfile.TemporaryDirectory(prefix="scrim-check-") as tmp:
        work = pathlib.Path(tmp, "work")
        work.mkdir()
        server = {"command": scrim, "args": ["mcp", "--dir", f"{tmp}/dir", "--port", "17977"]}
        proc = subprocess.run(
            ["claude", "-p", "--output-format", "stream-json", "--verbose",
             "--setting-sources", "", "--strict-mcp-config",
             "--mcp-config", json.dumps({"mcpServers": {"scrim": server}}),
             "--allowedTools", PREFIX + "guide", "--disallowedTools", "Bash,Write,Edit,Agent"],
            input=prompt, cwd=work, capture_output=True, text=True, timeout=300)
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
    calls = [c.removeprefix(PREFIX) for c in tool_calls(scrim, prompt.strip()) if c.startswith(PREFIX)]
    writes = [i for i, c in enumerate(calls) if c not in READS]
    if "negative" in head:
        ok = not writes
    else:
        ok = "guide" in calls and (not writes or calls.index("guide") < writes[0])
    return ok, calls


def main():
    if len(sys.argv) != 2:
        sys.exit(__doc__)
    scrim = str(pathlib.Path(sys.argv[1]).resolve())
    prompts = sorted(PROMPTS.glob("*/prompt.md"))
    if not prompts:
        sys.exit(f"no prompts in {PROMPTS}")
    failed = False
    with concurrent.futures.ThreadPoolExecutor(2) as pool:
        runs = [(p.parent.name, pool.submit(check, scrim, p)) for p in prompts]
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
