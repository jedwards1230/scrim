#!/usr/bin/env python3
"""Check that an agent reads scrim's guide before it makes a canvas.

Runs each prompt in test/skill-prompts/<skill>/ through `claude -p` with only this
checkout's scrim MCP server, and looks at the order of the tool calls. A CSV with
the same name as a prompt is put in the folder Claude works in. `claude -p`
doesn't load skills from MCP servers, so this covers the `guide` fallback. Check
the native skill by hand, in a terminal session.

With --prompts-only it runs no model. It checks that every skill the server serves
has at least one prompt tagged `positive` and one tagged `negative`. CI runs that.

A prompt passes when `guide` comes before the first call that writes. A prompt
tagged `negative` passes when scrim isn't used at all. Writes are refused, so no canvas
is made. This calls a model and costs money; CI doesn't run it.

    scripts/skill-trigger-check.py --prompts-only
    go build -o /tmp/scrim-check/scrim . && scripts/skill-trigger-check.py /tmp/scrim-check/scrim
"""

import concurrent.futures
import json
import os
import pathlib
import re
import shutil
import subprocess
import sys
import tempfile

ROOT = pathlib.Path(__file__).resolve().parent.parent
PROMPTS = ROOT / "test/skill-prompts"
SKILLS = ROOT / "internal/mcpserver/skill"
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
                  "env": {"SCRIM_CONFIG_FILE": os.devnull, "SCRIM_CREDENTIALS_FILE": f"{tmp}/credentials.json"}}
        # The server inherits claude's environment, so its own SCRIM_* go too.
        env = {k: v for k, v in os.environ.items() if not k.startswith("SCRIM_")}
        proc = subprocess.run(
            ["claude", "-p", "--output-format", "stream-json", "--verbose", "--no-session-persistence",
             "--setting-sources", "", "--strict-mcp-config",
             "--mcp-config", json.dumps({"mcpServers": {"scrim": server}}),
             "--allowedTools", PREFIX + "guide", "--disallowedTools", "Bash,Write,Edit,Agent"],
            input=prompt, cwd=work, capture_output=True, text=True, timeout=300,
            # No settings are loaded, so a DISABLE_AUTOUPDATER there doesn't count.
            env={**env, "DISABLE_AUTOUPDATER": "1"})
    calls, connected, result, finished = [], False, "", False
    for line in proc.stdout.splitlines():
        event = json.loads(line)
        if event.get("subtype") == "init":
            connected = PREFIX + "guide" in event.get("tools", [])
        if event.get("type") == "result":
            result = event.get("result", "")
            finished = not event.get("is_error", True)
        if event.get("type") == "assistant":
            calls += [b["name"] for b in event["message"]["content"] if b["type"] == "tool_use"]
    # An error result has no calls either, so a negative prompt would pass.
    if proc.returncode or not connected or not finished:
        raise RuntimeError(f"claude exited {proc.returncode}, scrim connected: {connected}, finished: {finished}: {result} {proc.stderr[-500:]}")
    return calls


def read_prompt(path):
    """Return whether the prompt should make Claude use scrim, and its text."""
    match = re.fullmatch(r"---\n(?:.*\n)*?tags: \[(positive|negative)\]\n(?:.*\n)*?---\n(.*)", path.read_text(), re.DOTALL)
    if not match or not match[2].strip():
        raise ValueError(f"{path.relative_to(ROOT)} needs `tags: [positive]` or `tags: [negative]`, and a prompt")
    return match[1] == "positive", match[2].strip()


def check_prompts():
    """Return what is wrong with the prompts, one message per problem."""
    skills = {p.parent.name for p in SKILLS.glob("*/SKILL.md")}
    if not skills:
        return [f"no skills in {SKILLS.relative_to(ROOT)}"]
    problems = []
    for name in sorted(skills):
        kinds = set()
        for path in sorted(PROMPTS.glob(f"{name}/*.md")):
            try:
                kinds.add(read_prompt(path)[0])
            except ValueError as err:
                problems.append(str(err))
        for positive, kind in ((True, "positive"), (False, "negative")):
            if positive not in kinds:
                problems.append(f"skill {name} has no {kind} prompt in test/skill-prompts/{name}/")
    known = {PROMPTS / name for name in skills}
    problems += [f"{p.relative_to(ROOT)} belongs to no served skill" for p in sorted(PROMPTS.rglob("*.md")) if p.parent not in known]
    return problems


def check(scrim, path):
    positive, prompt = read_prompt(path)
    calls = [c.removeprefix(PREFIX) for c in tool_calls(scrim, prompt, path.with_suffix(".csv")) if c.startswith(PREFIX)]
    writes = [i for i, c in enumerate(calls) if c not in READS]
    if positive:
        ok = "guide" in calls and (not writes or calls.index("guide") < writes[0])
    else:
        ok = not calls
    return ok, calls


def main():
    if len(sys.argv) != 2:
        sys.exit(__doc__)
    problems = check_prompts()
    for problem in problems:
        print(f"::error::{problem}")
    if problems:
        sys.exit(1)
    prompts = sorted(PROMPTS.glob("*/*.md"))
    if sys.argv[1] == "--prompts-only":
        print(f"ok: {len(prompts)} prompts")
        return
    scrim = str(pathlib.Path(sys.argv[1]).resolve())
    failed = False
    with concurrent.futures.ThreadPoolExecutor(2) as pool:
        runs = [(f"{p.parent.name}/{p.stem}", pool.submit(check, scrim, p)) for p in prompts]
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
