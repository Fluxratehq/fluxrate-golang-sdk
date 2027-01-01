# Claude Code hooks

These hooks run for everyone who opens this repo in Claude Code. They are switched on in
`.claude/settings.json`, so there is nothing to install apart from `python3` and the repo's own dev
tools (`.venv`, `node_modules`, `go` or `terraform`).

**Before your first session:** start Claude Code in the root of the repo and accept the "trust this
folder" question. Hooks do not run until you do, and they are not loaded when you start in a
subfolder.

## What they do

| When | Script | Effect |
| --- | --- | --- |
| Before every tool call | `security_guard.py` | **Blocks** reading or changing `.env` files, keys, credential stores and Terraform's state, plan and `.tfvars` files, printing secrets, and deleting home, system or repo folders. **Blocks** the `aws` CLI and every Terraform command but `version`, `fmt`, `validate`, `init -backend=false` and a `test` whose files only plan with mocked providers: a person runs the rest. **Asks you** before `rm -r`, database resets, `docker compose down -v`, force-push, `git reset --hard`, `--no-verify`, new packages, scripts from the internet, `sudo`, and changes to these hooks. |
| Before a commit or a `gh` command that writes | `security_guard.py` | **Blocks** a text that names Claude as an author (`Co-Authored-By: Claude`, "Generated with Claude Code", a session link) and asks Claude to write it again without that line. `attribution` in `settings.json` already tells Claude Code not to add one. |
| After every tool call | `security_guard.py` | Replaces secret values from nearby `.env` files, and well-known token formats, with `[REDACTED:NAME]` before Claude sees the output. |
| When you send a prompt | `security_guard.py` | Stops the prompt if it contains a live secret. |
| After an edit | `quality_check.py` | Formats, lints and type-checks the changed files, and gives Claude any errors to fix. The commands are in `quality.json`. |

`.env.example` stays readable. When permission prompts are switched off, everything that would ask
is blocked instead.

## Limits

This is a guardrail, not an operating system sandbox.

- Code that Claude runs, such as the app or the tests, can still open `.env`. Redaction covers what
  it prints, but not a value that was split up or encoded in an unusual way.
- Claude Code does not let a hook change the output of a command that **failed**. If a secret shows
  up there, you get a warning: rotate that secret.
- A command hidden in a Makefile, or a cloud library called from code (`boto3`), is not recognized. Keep
  cloud logins off a development machine.
- Short dev values such as `postgres` are not redacted.
- Keep production secrets out of `.env` on a development machine.

**Turn on the sandbox too.** The deny rules in `settings.json` stop Claude's own Read and Edit tools.
They don't stop a program that a shell command starts from opening the same file. Run `/sandbox` in
Claude Code, and hide your real files from shell commands in your own `~/.claude/settings.json`, with
full paths:

```json
{"sandbox": {"credentials": {"files": [
  {"path": "~/code/fluxrate/backend/.env", "mode": "deny"},
  {"path": "~/.ssh", "mode": "deny"}
]}}}
```

The app and its tests then can't read that `.env` either when Claude starts them. The sandbox isn't on
for everyone in the shared settings, because Docker and the integration tests need to run outside it.
Anthropic calls it a limit on mistakes, not a security boundary:
https://code.claude.com/docs/en/sandboxing.md

Also make the file readable by you alone: `chmod 600 .env`.

## Changing them

`security_guard.py`, `quality_check.py`, `test_hooks.py` and this file are the same in every
Fluxrate repo, so copy a change to all of them. Only `quality.json` differs. Then run:

```sh
python3 .claude/hooks/test_hooks.py
```
