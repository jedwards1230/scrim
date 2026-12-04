---
description: "Subagent brief: render a chart page"
tags: [trigger, brief]
max_turns: 8
timeout_seconds: 240
allowed_tools: [Read, Glob, Grep, Skill]
---

Task: render the attached CSV summary (month, spend) as a bar chart page the user can view in a browser, then hand back the link.
Where: no existing app; standalone HTML/JS/CSS only.
Constraints: no build step, no external network except a pinned CDN library if needed.
Return: how to view it and a one-line description of what it shows.
