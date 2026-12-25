#!/usr/bin/env python3
# ruff: noqa
# mypy: ignore-errors
# fmt: off
"""Claude Code PostToolUse hook: format, lint and type-check the files the agent just changed.

What runs is set per repo in .claude/hooks/quality.json (of the repo that owns the file, so it also
works for a session started in the parent folder). Formatting is applied; lint and type errors go
back to the agent, which must fix them.

The same file is in every Fluxrate repo: copy a change to all of them. See README.md.
"""
from __future__ import annotations

import fcntl
import fnmatch
import hashlib
import json
import os
import re
import subprocess
import sys
import tempfile

MAX_FILES = 40
MAX_LINES = 40
#: These rewrite many files on purpose; "fixing" them would change somebody else's work.
_GIT_MOVES = re.compile(r"\bgit\b[^\n;|&]*\b(checkout|switch|merge|pull|rebase|stash|reset|restore|cherry-pick|revert|apply|am|commit|clean)\b")


def changed_files(data):
    tool_input, response = data.get("tool_input") or {}, data.get("tool_response")
    if data.get("tool_name") == "Bash":
        if _GIT_MOVES.search(str(tool_input.get("command", ""))) or not isinstance(response, dict):
            return []
        files = (response.get("bashEditDiff") or {}).get("changedFiles") or []
        return files if len(files) <= MAX_FILES else []
    path = tool_input.get("file_path") or tool_input.get("notebook_path")
    return [path] if path else []


def repo_of(path):
    folder = os.path.dirname(os.path.realpath(path))
    while folder != os.path.dirname(folder):
        if os.path.exists(os.path.join(folder, ".git")):
            return folder
        folder = os.path.dirname(folder)
    return None


def matches(path, patterns):
    return any(fnmatch.fnmatch(path, p) for p in patterns)


def run(command, files, repo):
    argv = []
    for part in command:
        argv += files if part == "{files}" else [part]
    try:
        done = subprocess.run(argv, cwd=repo, capture_output=True, text=True, timeout=100,
                              env=dict(os.environ, NO_COLOR="1", FORCE_COLOR="0"))
    except FileNotFoundError:
        return "missing", argv[0]
    except subprocess.TimeoutExpired:
        return "missing", "%s (timed out)" % argv[0]
    return ("ok", "") if done.returncode == 0 else ("failed", (done.stdout + done.stderr).strip())


def main():
    data = json.load(sys.stdin)
    by_repo = {}
    for path in changed_files(data):
        repo = repo_of(path) if os.path.isfile(path) else None
        if repo:
            by_repo.setdefault(repo, []).append(os.path.relpath(os.path.realpath(path), repo))
    problems, missing = [], set()
    for repo, files in by_repo.items():
        try:
            with open(os.path.join(repo, ".claude", "hooks", "quality.json"), encoding="utf-8") as handle:
                rules = json.load(handle)["rules"]
        except FileNotFoundError:
            continue
        lock_name = "claude-quality-%s.lock" % hashlib.sha256(repo.encode()).hexdigest()[:12]
        with open(os.path.join(tempfile.gettempdir(), lock_name), "w") as lock:
            fcntl.flock(lock, fcntl.LOCK_EX)  # parallel edits share one mypy/tsc cache
            for rule in rules:
                chosen = [f for f in files if matches(f, rule["files"]) and not matches(f, rule.get("skip", []))]
                if not chosen:
                    continue
                for command in rule["run"]:
                    state, output = run(command, chosen, os.path.join(repo, rule.get("cwd", ".")))
                    if state == "missing":
                        missing.add("%s in %s" % (output, os.path.basename(repo)))
                    elif state == "failed":
                        lines = output.splitlines()
                        extra = ["... %d more lines" % (len(lines) - MAX_LINES)] if len(lines) > MAX_LINES else []
                        shown = " ".join(p for p in command if p != "{files}")
                        problems.append("$ %s  (in %s)\n%s" % (shown, os.path.basename(repo), "\n".join(lines[:MAX_LINES] + extra)))
    result = {}
    if missing:
        result["systemMessage"] = "Quality hook could not run: %s. Install the repo's dev tools." % ", ".join(sorted(missing))
    if problems:
        result["decision"] = "block"
        result["reason"] = ("Quality hook: the edit was saved, but these checks fail. Fix them before you finish "
                            "(an error in a file you have not updated yet counts too).\n\n" + "\n\n".join(problems))
    if result:
        sys.stdout.write(json.dumps(result))
    return 0


if __name__ == "__main__":
    sys.exit(main())
