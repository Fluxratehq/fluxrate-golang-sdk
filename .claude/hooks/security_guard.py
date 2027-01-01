#!/usr/bin/env python3
# ruff: noqa
# mypy: ignore-errors
# fmt: off
"""Claude Code security hook: keeps secrets away from the agent and stops dangerous commands.

One script, three events (see .claude/settings.json), and one command that CI uses (`terraform-tests`):

  PreToolUse        deny: reading/changing secret files, printing secrets, catastrophic deletes
                    ask : destructive or risky commands (the user must approve each one)
  PostToolUse       replaces secret values in every tool result before the agent sees it
  UserPromptSubmit  stops a prompt that contains a live secret

The values to redact come from the .env files themselves. They are read by this process only and
are never printed: messages name a variable, never its value.

Terraform: the agent may run fmt, validate, `init -backend=false` and mocked plan tests. Everything that
reaches state, a plan or an AWS account is denied, not asked: CLAUDE.md of the deployment repository.

This is a guardrail, not an OS sandbox. Code that the agent runs (the app, tests) can still open
.env; the PostToolUse redaction is what keeps the values out of the conversation then.

The same file is in every Fluxrate repo: copy a change to all of them. See README.md.
Tests: python3 .claude/hooks/test_hooks.py
"""
from __future__ import annotations

import base64
import fnmatch
import glob
import json
import os
import re
import subprocess
import sys
from urllib.parse import quote, unquote, urlsplit

HOME = os.path.expanduser("~")
DENY, ASK = "deny", "ask"

# --------------------------------------------------------------------------- secret files

_TEMPLATE = r"(?:example|sample|template|tmpl|dist|defaults?|schema)"
#: `.env`, `.env.local`, `.envrc` ... anywhere in a word, but not `.env.example` or `process.env`.
ENV_NAME = re.compile(
    r"(?<![\w)\]])\.env(?:rc)?(?![\w-])(?!(?:\.[\w-]+)*\.%s(?![\w-]))" % _TEMPLATE, re.I)
_KEY_FILE = re.compile(r".+\.(pem|key|p12|pfx|jks|keystore|ppk|env)$", re.I)
#: Terraform writes every value into its state and plan files as readable text.
_TF_SECRET = re.compile(r"^(?:(?:.*\.)?(?:tfstate(?:\..+)?|tfplan(?:\..+)?|tfvars(?:\.json)?)|plan\.out)$", re.I)
_TF_SECRET_CODE = re.compile(r"""["'](?:[^"'*\s]*[./])?(?:(?:tfstate|tfplan)(?:\.\w+)*|tfvars(?:\.json)?)["']""", re.I)
_SECRET_NAMES = {
    "id_rsa", "id_dsa", "id_ecdsa", "id_ed25519", ".netrc", "_netrc", ".pgpass", ".git-credentials",
    ".pypirc", ".my.cnf", ".vault-token", ".zsh_history", ".bash_history", ".psql_history",
    ".python_history", ".node_repl_history", "credentials.json", "secrets.json", "secrets.yaml",
    "secrets.yml", "secrets.toml",
}
_SECRET_DIRS = [os.path.join(HOME, p) for p in (
    ".ssh", ".aws", ".azure", ".gnupg", ".kube", ".config/gcloud", ".config/gh", ".config/op",
    ".config/stripe", "Library/Keychains")]
_SECRET_FILES = [os.path.join(HOME, p) for p in (
    ".npmrc", ".docker/config.json", ".claude.json", ".claude/.credentials.json",
    ".config/configstore")]
_PUBLIC = {"cacert.pem", "ca-certificates.crt", "ca-bundle.pem", "known_hosts", "allowed_signers"}


def is_secret_path(raw, cwd):
    """True when `raw` names a file that holds secrets. Follows links and ignores letter case."""
    if not raw:
        return False
    if raw.startswith("file://"):
        raw = unquote(raw[7:])
    path = os.path.expanduser(os.path.expandvars(raw))
    path = os.path.normpath(path if os.path.isabs(path) else os.path.join(cwd, path))
    for candidate in {path, os.path.realpath(path)}:
        name = os.path.basename(candidate).lower()
        if name in _PUBLIC or name.endswith(".pub"):
            continue
        if ENV_NAME.match(name) or _KEY_FILE.match(name) or _TF_SECRET.match(name) or name in _SECRET_NAMES:
            return True
        low = candidate.lower()
        if any(low == d.lower() or low.startswith(d.lower() + "/") for d in _SECRET_DIRS):
            return True
        if any(low == f.lower() for f in _SECRET_FILES):
            return True
        if re.match(r"^/proc/[^/]+/environ$", low):
            return True
    return False


def is_guard_path(raw, cwd):
    """Files that switch these protections off when changed."""
    path = os.path.expanduser(raw)
    path = os.path.realpath(path if os.path.isabs(path) else os.path.join(cwd, path))
    return bool(re.search(r"/\.claude/(settings[^/]*\.json|hooks(/|$))|/\.git/(hooks(/|$)|config$)"
                          r"|/\.husky(/|$)|/\.pre-commit-config\.yaml$", path))


# --------------------------------------------------------------------------- secret values

_TOKENS = [
    ("aws-access-key", r"\b(?:AKIA|ASIA)[0-9A-Z]{16}\b"),
    ("github-token", r"\b(?:gh[pousr]_[A-Za-z0-9]{36,}|github_pat_[A-Za-z0-9_]{50,})"),
    ("stripe-key", r"\b(?:sk|rk)_(?:live|test)_[A-Za-z0-9_-]{20,}"),
    ("webhook-secret", r"\bwhsec_[A-Za-z0-9+/=]{24,}"),
    ("razorpay-key", r"\brzp_live_[A-Za-z0-9]{14,}"),
    ("anthropic-key", r"\bsk-ant-[A-Za-z0-9_-]{24,}"),
    ("openai-key", r"\bsk-(?:proj-|svcacct-)?[A-Za-z0-9_-]{40,}"),
    ("google-key", r"\bAIza[0-9A-Za-z_-]{35}\b"),
    ("slack-token", r"\bxox[abeprs]-[A-Za-z0-9-]{20,}"),
    ("npm-token", r"\bnpm_[A-Za-z0-9]{36}\b"),
    ("pypi-token", r"\bpypi-AgEI[A-Za-z0-9_-]{40,}"),
    ("sendgrid-key", r"\bSG\.[A-Za-z0-9_-]{20,}\.[A-Za-z0-9_-]{30,}"),
    ("jwt", r"\beyJ[A-Za-z0-9_-]{10,}\.eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{20,}"),
    ("private-key", r"-----BEGIN [A-Z ]*PRIVATE KEY-----[\s\S]{40,}?(?:-----END [A-Z ]*PRIVATE KEY-----|\Z)"),
]
TOKENS = [(name, re.compile(rx)) for name, rx in _TOKENS]
_SECRET_VAR = re.compile(
    r"SECRET|TOKEN|PASSW|PASSPHRASE|PWD$|API_?KEY|PRIVATE|CREDENTIAL|ENCRYPT|SIGNING|SALT|PEPPER"
    r"|DSN|(^|_)KEYS?($|_)|KEY_?RING|DATABASE_URL|REDIS_URL|MONGO", re.I)
_NOT_SECRET_VAR = re.compile(
    r"^NEXT_PUBLIC_|PUBLISHABLE|PUBLIC_KEY|(_ID|_TTL|_NAME|_PATH|_FILE|_MINUTES|_SECONDS|_DAYS|_HOURS"
    r"|_ALGORITHM|_PREFIX|_ENABLED|_LENGTH|_SOCK)$|^(PWD|OLDPWD)$", re.I)
_WEAK = re.compile(r"^(?:[a-z]+|[\d.:]+|true|false|none|null|localhost.*)$", re.I)


def _strong(value):
    """Skip dev placeholders such as `postgres`: redacting those would garble ordinary output."""
    return len(value) >= 8 and not (_WEAK.match(value) and len(value) < 20)


def _parse_env(path):
    try:
        with open(path, encoding="utf-8", errors="replace") as handle:
            text = handle.read(512_000)
    except OSError:
        return {}
    out = {}
    pattern = re.compile(
        r"""^[ \t]*(?:export[ \t]+)?([A-Za-z_]\w*)[ \t]*=[ \t]*("(?:\\.|[^"\\])*"|'[^']*'|[^\n]*)""", re.M)
    for name, value in pattern.findall(text):
        value = value.strip()
        if value[:1] in "\"'" and value[-1:] == value[:1] and len(value) > 1:
            value = value[1:-1]
        else:
            value = re.split(r"\s#", value)[0].strip()
        out[name] = value
    return out


def _env_files(cwd):
    root = os.environ.get("CLAUDE_PROJECT_DIR") or cwd
    bases = {root, cwd}
    if os.path.exists(os.path.join(root, ".git")):
        bases.add(os.path.dirname(root))  # the sibling repos
    found = set()
    for base in bases:
        for pattern in (".env*", "*/.env*"):
            found.update(glob.glob(os.path.join(glob.escape(base), pattern)))
    return [f for f in sorted(found) if os.path.isfile(f)]


def known_secrets(cwd):
    """[(value, variable name)] from every nearby .env file and this process's environment."""
    files = _env_files(cwd)
    public = set()
    for path in files:
        if not ENV_NAME.match(os.path.basename(path)):
            public.update(_parse_env(path).values())
    pairs = [kv for path in files if ENV_NAME.match(os.path.basename(path))
             for kv in _parse_env(path).items()]
    pairs += list(os.environ.items())
    secrets = {}
    for name, value in pairs:
        if value in public or not value:
            continue
        parts = []
        if "://" in value:
            try:
                password = urlsplit(value).password
            except ValueError:
                password = None
            if password:
                parts += [password, unquote(password)]
        elif _SECRET_VAR.search(name) and not _NOT_SECRET_VAR.search(name):
            parts.append(value)
            # Key rings and JSON values: each long piece is a secret by itself.
            parts += re.findall(r"[A-Za-z0-9+/_=-]{20,}", value)
        for part in parts:
            if _strong(part):
                secrets.setdefault(part, name)
                secrets.setdefault(quote(part, safe=""), name)
                secrets.setdefault(base64.b64encode(part.encode()).decode(), name)
    return sorted(secrets.items(), key=lambda kv: -len(kv[0]))


_URL_PASSWORD = re.compile(r"(\b[a-z][a-z0-9+.-]*://[^\s:/@'\"]*:)([^\s/@'\"]{6,})(@)([\w.-]+)", re.I)
_LOCAL_HOST = re.compile(r"^(localhost|127\.|0\.0\.0\.0|host\b|db\b|postgres|redis|example\.|.*\.(local|test|example|internal)$)", re.I)


def redact(text, secrets):
    """(clean text, names of what was removed)"""
    hits = []
    for value, name in secrets:
        if value in text:
            text = text.replace(value, "[REDACTED:%s]" % name)
            hits.append(name)
    for name, rx in TOKENS:
        text, count = rx.subn("[REDACTED:%s]" % name, text)
        if count:
            hits.append(name)

    def url(match):
        if _LOCAL_HOST.match(match.group(4)) or re.match(r"[$<{\[]|pass|secret|pwd|xxx|\*", match.group(2), re.I):
            return match.group(0)
        hits.append("url-password")
        return match.group(1) + "[REDACTED:url-password]" + match.group(3) + match.group(4)

    return _URL_PASSWORD.sub(url, text), hits


def redact_tree(value, secrets, hits):
    """Same shape back, as updatedToolOutput requires."""
    if isinstance(value, str):
        clean, found = redact(value, secrets)
        hits.extend(found)
        return clean
    if isinstance(value, list):
        return [redact_tree(v, secrets, hits) for v in value]
    if isinstance(value, dict):
        if value.get("type") in ("image", "base64"):
            return value
        return {k: redact_tree(v, secrets, hits) for k, v in value.items()}
    return value


def withhold(value):
    if isinstance(value, str):
        return "[output withheld: the redaction hook failed]"
    if isinstance(value, list):
        return [withhold(v) for v in value]
    if isinstance(value, dict):
        return {k: v if k in ("type", "filePath") else withhold(v) for k, v in value.items()}
    return value


# --------------------------------------------------------------------------- shell parsing

class ParseError(Exception):
    pass


class Cmd:
    def __init__(self):
        self.words, self.redirects, self.heredocs, self.piped_from = [], [], [], None


def _closing(text, i):
    """Index just past the `)` that closes the `(` before i."""
    depth = 1
    while i < len(text):
        c = text[i]
        if c == "\\":
            i += 1
        elif c == "'":
            i = text.find("'", i + 1)
            if i < 0:
                raise ParseError
        elif c == "(":
            depth += 1
        elif c == ")":
            depth -= 1
            if not depth:
                return i + 1
        i += 1
    raise ParseError


def parse(text):
    """Split a command line into simple commands. Returns (commands, nested command strings)."""
    cmds, nested, cur = [], [], Cmd()
    word, has, redirect, pending = [], False, None, []
    i, n = 0, len(text)

    def end_word():
        nonlocal word, has, redirect
        if has:
            value = "".join(word)
            if redirect in ("<<", "<<-"):
                pending.append((cur, value, redirect == "<<-"))
            elif redirect:
                cur.redirects.append((redirect, value))
            else:
                cur.words.append(value)
            redirect = None
        word, has = [], False

    def end_cmd(pipe=False):
        nonlocal cur
        end_word()
        previous = cur
        if cur.words or cur.redirects:
            cmds.append(cur)
        cur = Cmd()
        if pipe:
            cur.piped_from = previous

    def substitution(start):
        stop = _closing(text, start)
        nested.append(text[start:stop - 1])
        return stop

    while i < n:
        c = text[i]
        if c == "\\":
            if i + 1 < n and text[i + 1] != "\n":
                word.append(text[i + 1]); has = True
            i += 2
        elif c == "'":
            j = text.find("'", i + 1)
            if j < 0:
                raise ParseError
            word.append(text[i + 1:j]); has = True; i = j + 1
        elif c == "$" and text[i + 1:i + 2] == "'":
            j = i + 2
            while j < n and text[j] != "'":
                j += 2 if text[j] == "\\" else 1
            if j >= n:
                raise ParseError
            raw = text[i + 2:j]
            try:
                raw = raw.encode("latin-1", "backslashreplace").decode("unicode_escape")
            except UnicodeDecodeError:
                pass
            word.append(raw); has = True; i = j + 1
        elif c == '"':
            has = True; i += 1
            while True:
                if i >= n:
                    raise ParseError
                d = text[i]
                if d == '"':
                    i += 1; break
                if d == "\\" and i + 1 < n:
                    if text[i + 1] in '"\\$`':
                        word.append(text[i + 1])
                    elif text[i + 1] != "\n":
                        word.append(text[i:i + 2])
                    i += 2
                elif d == "$" and text[i + 1:i + 2] == "(":
                    j = substitution(i + 2); word.append(text[i:j]); i = j
                elif d == "`":
                    j = text.find("`", i + 1)
                    if j < 0:
                        raise ParseError
                    nested.append(text[i + 1:j]); word.append(text[i:j + 1]); i = j + 1
                else:
                    word.append(d); i += 1
        elif c == "$" and text[i + 1:i + 2] == "(":
            j = substitution(i + 2); word.append(text[i:j]); has = True; i = j
        elif c == "$" and text[i + 1:i + 2] == "{":
            j = text.find("}", i)
            if j < 0:
                raise ParseError
            word.append(text[i:j + 1]); has = True; i = j + 1
        elif c == "`":
            j = text.find("`", i + 1)
            if j < 0:
                raise ParseError
            nested.append(text[i + 1:j]); word.append(text[i:j + 1]); has = True; i = j + 1
        elif c in "<>" and text[i + 1:i + 2] == "(":
            j = substitution(i + 2); word.append(text[i:j]); has = True; i = j
        elif c in "<>" or (c == "&" and text[i + 1:i + 2] == ">"):
            if has and "".join(word).isdigit():
                word, has = [], False
            end_word()
            match = re.compile(r"&>>?|<<<|<<-?|<>|<&|>>|>\||>&|<|>").match(text, i)
            redirect = match.group(0); i = match.end()
        elif c == "#" and not has:
            while i < n and text[i] != "\n":
                i += 1
        elif c == "\n":
            end_cmd(); i += 1
            for owner, mark, strip in pending:
                body = []
                while i < n:
                    j = text.find("\n", i)
                    j = n if j < 0 else j
                    line = text[i:j]; i = j + 1
                    if (line.lstrip("\t") if strip else line) == mark:
                        break
                    body.append(line)
                owner.heredocs.append("\n".join(body))
            pending = []
        elif c.isspace():
            end_word(); i += 1
        elif c in ";&()":
            end_cmd(); i += 1
        elif c == "|":
            double = text[i + 1:i + 2] == "|"
            end_cmd(pipe=not double)
            i += 2 if double or text[i + 1:i + 2] == "&" else 1
        else:
            word.append(c); has = True; i += 1
    end_cmd()
    return cmds, nested


# --------------------------------------------------------------------------- Terraform tests

def _hcl_string_end(text, i):
    """Index just past the quote that closes the string starting before i. `${...}` can hold strings."""
    while i < len(text):
        if text[i] == "\\":
            i += 2
        elif text[i] == '"':
            return i + 1
        elif text[i:i + 3] in ("$${", "%%{"):
            i += 3
        elif text[i:i + 2] in ("${", "%{"):
            i, depth = i + 2, 1
            while depth:
                if i >= len(text):
                    raise ParseError
                if text[i] == '"':
                    i = _hcl_string_end(text, i + 1)
                    continue
                depth += {"{": 1, "}": -1}.get(text[i], 0)
                i += 1
        else:
            i += 1
    raise ParseError


def _hcl_clean(text):
    """The text without comments and heredocs, and with every string but a plain name emptied."""
    out, i = [], 0
    while i < len(text):
        heredoc = re.compile(r"<<-?([\w.-]+)[ \t]*\r?\n").match(text, i)
        if text[i] == "#" or text.startswith("//", i):
            i = text.find("\n", i)
            if i < 0:
                break
        elif text.startswith("/*", i):
            i = text.find("*/", i + 2) + 2
            if i < 2:
                raise ParseError
        elif text[i] == '"':
            stop = _hcl_string_end(text, i + 1)
            out.append(text[i:stop] if re.match(r'^"[\w./-]+"$', text[i:stop]) else '""')
            i = stop
        elif heredoc:
            end = re.compile(r"^[ \t]*%s[ \t]*\r?$" % re.escape(heredoc.group(1)), re.M).search(text, heredoc.end())
            if not end:
                raise ParseError
            out.append('""')
            i = end.end()
        else:
            out.append(text[i])
            i += 1
    return "".join(out)


def _hcl_blocks(clean):
    """[(words before the brace, text inside)] for the outermost braces of a cleaned text."""
    blocks, depth, start, head = [], 0, 0, ""
    for i, c in enumerate(clean):
        if c == "{":
            if not depth:
                head, start = clean[start:i].split("\n")[-1], i + 1
            depth += 1
        elif c == "}":
            depth -= 1
            if depth < 0:
                raise ParseError
            if not depth:
                blocks.append((re.findall(r"[\w.-]+", head), clean[start:i]))
                start = i + 1
    if depth:
        raise ParseError
    return blocks


def _outside_braces(text):
    """A cleaned text without what is inside its braces."""
    while "{" in text:
        text = re.sub(r"\{[^{}]*\}", "", text)
    return text


def _hcl_read(path):
    with open(path, encoding="utf-8") as handle:
        return _hcl_blocks(_hcl_clean(handle.read()))


def _alias(inside):
    return (re.findall(r"^\s*alias\s*=\s*\"([\w-]+)\"", _outside_braces(inside), re.M) or [""])[0]


def _names(providers):
    return ", ".join(sorted(".".join(filter(None, p)) for p in providers))


def _terraform_providers(folder, seen):
    """{(provider, alias)} that a folder uses, with the local modules it calls."""
    folder = os.path.realpath(folder)
    if folder in seen:
        return set()
    seen.add(folder)
    if glob.glob(os.path.join(glob.escape(folder), "*.tf.json")):
        raise ParseError
    used = set()
    for path in glob.glob(os.path.join(glob.escape(folder), "*.tf")):
        for head, inside in _hcl_read(path):
            kind, name = head[0] if head else "", head[1] if len(head) > 1 else ""
            if kind == "provider":
                used.add((name, _alias(inside)))
            elif kind in ("resource", "data", "ephemeral") and not name.startswith("terraform_"):
                if not re.search(r"^\s*provider\s*=", _outside_braces(inside), re.M):
                    used.add((name.split("_")[0], ""))
            elif kind == "module":
                for source in re.findall(r"^\s*source\s*=\s*\"(\.[^\"]*)\"", inside, re.M):
                    used |= _terraform_providers(os.path.join(folder, source), seen)
            elif kind == "terraform":
                for inner, listed in _hcl_blocks(inside):
                    if inner == ["required_providers"]:
                        used.update((name, "") for name in re.findall(r"^\s*([\w-]+)\s*=", _outside_braces(listed), re.M))
    return used


def terraform_test_problems(folder, tests="tests"):
    """Why `terraform test` in this folder could create something real. Empty when it can't."""
    places = [os.path.join(glob.escape(folder), "*.tftest."), os.path.join(glob.escape(os.path.join(folder, tests)), "**", "*.tftest.")]
    files = sorted({f for place in places for f in glob.glob(place + "hcl", recursive=True) + glob.glob(place + "json", recursive=True)})
    if not files:
        return ["no test file in %s or its %s folder" % (folder, tests)]
    problems, path = [], folder
    try:
        providers = _terraform_providers(folder, set())
        for path in files:
            name = os.path.relpath(path, folder)
            if path.endswith(".json"):
                problems.append("%s is JSON, which is not checked; write it as .tftest.hcl" % name)
                continue
            blocks = _hcl_read(path)
            mocked = {(head[1], _alias(inside)) for head, inside in blocks if head[:1] == ["mock_provider"] and len(head) > 1}
            if not mocked:
                problems.append("%s has no mock_provider" % name)
            elif providers - mocked:
                problems.append("%s has no mock_provider for %s" % (name, _names(providers - mocked)))
            if any(head[:1] == ["provider"] for head, _ in blocks):
                problems.append("%s uses a real provider" % name)
            for head, inside in blocks:
                if head[:1] == ["run"]:
                    label = "%s: run %s" % (name, " ".join(head[1:]))
                    if re.findall(r"^\s*command\s*=\s*(\S+)", _outside_braces(inside), re.M) != ["plan"]:
                        problems.append("%s does not say command = plan" % label)
                    for inner, module in _hcl_blocks(inside):
                        source = re.findall(r"^\s*source\s*=\s*\"(\.[^\"]*)\"", module, re.M) if inner == ["module"] else []
                        missing = {p for f in source for p in _terraform_providers(os.path.join(folder, f), set())} - mocked - providers
                        if missing:
                            problems.append("%s has no mock_provider for %s" % (label, _names(missing)))
                    if any(inner[:1] == ["backend"] for inner, _ in _hcl_blocks(inside)):
                        problems.append("%s uses a real backend" % label)
    except (OSError, UnicodeDecodeError, ParseError):
        problems.append("%s, or a .tf file it tests, could not be checked" % os.path.relpath(path, folder))
    return problems


# --------------------------------------------------------------------------- command rules

_KEYWORDS = {"{", "}", "!", "if", "then", "else", "elif", "fi", "do", "done", "while", "until", "time",
             "function", "coproc"}
_SHELLS = {"sh", "bash", "zsh", "dash", "ksh", "fish"}
_INTERPRETERS = _SHELLS | {"python", "node", "ruby", "perl", "php", "deno", "bun", "tsx", "ts-node", "osascript"}
_DB_CLIENTS = {"psql", "mysql", "mariadb", "sqlite3", "mongosh", "mongo", "cockroach", "pgcli", "duckdb"}
_GREPS = {"grep", "egrep", "fgrep", "zgrep", "rg", "ag", "ack", "ugrep"}
_NAME_ONLY = {"ls", "stat", "test", "[", "[[", "basename", "dirname", "realpath", "mkdir"}
_READERS = _GREPS | _NAME_ONLY | {"cat", "head", "tail", "less", "wc", "diff", "jq", "echo", "printf", "cd",
                                  "file", "shasum", "md5", "cmp", "tree", "sort", "uniq", "cut", "true", "ruff", "mypy"}
_SQL = [
    (re.compile(r"\bdrop\s+(table|database|schema|role|user|owned|type|view|materialized|index|column|extension)\b", re.I), "SQL DROP"),
    (re.compile(r"\btruncate\s+(table\s+)?[\"\w]", re.I), "SQL TRUNCATE"),
    (re.compile(r"\bdelete\s+from\s+[\w.\"]+\s*(;|$|[\"'])", re.I), "SQL DELETE without WHERE"),
    (re.compile(r"\bupdate\s+[\w.\"]+\s+set\b(?![\s\S]*\bwhere\b)", re.I), "SQL UPDATE without WHERE"),
]
_CODE_RISK = [
    (re.compile(r"\brm\s+(-\w+\s+)*-\w*[rR]"), "recursive delete"),
    (re.compile(r"shutil\.rmtree|\brmSync\b|\brimraf\b|fs\.rm\(|removedirs"), "recursive delete"),
    (re.compile(r"\b(drop_all|flushall|flushdb)\b", re.I), "database wipe"),
    (re.compile(r"docker(\s+compose|-compose)?\s[^\n]*\bdown\b[^\n]*(\s-v\b|--volumes)"), "deletes Docker volumes"),
    (re.compile(r"alembic[^\n]*downgrade|\bdropdb\b"), "database reset"),
    (re.compile(r"(curl|wget)[^\n|]*\|\s*(sudo\s+)?(ba|z|da)?sh\b"), "runs a script from the internet"),
    (re.compile(r"git\s+(reset\s+--hard|clean\s+-\w*f|push\s[^\n]*(--force|\s-f\b))"), "destructive git command"),
]
_ENV_DUMP_CODE = re.compile(
    r"process\.env\b(?!\s*(\?\.|[.\[]))|os\.environ\b(?!\s*(\[|\.(get|setdefault|pop|update)\b))"
    r"|\bload_dotenv\b|\bdotenv_values\b|dotenv['\"/]")
_RESET_NAME = re.compile(r"(^|[-_:./])(reset|drop|wipe|nuke|purge|destroy|truncate|reencrypt)([-_:.]|$)", re.I)
_SECRET_REF = re.compile(r"\$\{?(\w+)")
_WRAPPER_ARGS = {
    "nohup": (), "command": (), "exec": ("-a",), "builtin": (), "stdbuf": (), "caffeinate": ("-t",),
    "nice": ("-n",), "timeout": ("-s", "-k"), "gtimeout": ("-s", "-k"), "doas": ("-u",),
    "sudo": ("-u", "-g", "-h", "-p", "-C"), "time": (),
    "xargs": ("-I", "-n", "-P", "-L", "-d", "-s", "-E"),
}
_TERRAFORM = {"terraform", "tofu", "terragrunt"}
#: Subcommands that reach state, a plan or the cloud, for texts where anything else may follow the name.
_TF_VERBS = (r"apply|console|destroy|force-unlock|get|graph|import|init|login|logout|metadata|modules|output|plan|providers|query"
             r"|refresh|show|stacks|state|taint|test|untaint|workspace")
_TF_CODE = re.compile(
    r"""(?:["']|[;&|]\s*)(?:[\w./~-]*/)?(?:terraform|tofu|terragrunt)["']?[\s,]+(?:["']?-[^\s"']+["']?[\s,]+)*["']?(?!init\b[^\n]*-backend=false)(%s)\b""" % _TF_VERBS)
_AWS = (r"(?:cloud\w+|code\w+|configure|dynamodb|ec2|ecr|ecs|elbv2|events|iam|kms|lambda|logs|rds|route53|s3|s3api|scheduler"
        r"|secretsmanager|ses|sesv2|sns|sqs|ssm|sso|sts|wafv2)")
_AWS_CODE = re.compile(r"""["'](?:[\w./~-]*/)?aws["']?[\s,]+(?:["']?-[^\s"']+["']?[\s,]+)*["']?%s\b""" % _AWS)
_FOR_A_PERSON = "is for a person, from the AWS console (CLAUDE.md of the deployment repository)"
#: Lines that name Claude as an author. The same pattern is in .github/guards.sh, for git's own hook.
_ATTRIBUTION = re.compile(
    r"co-authored-by:.*(claude|anthropic)|generated (with|by|using) [\[*_]*claude|claude-session:"
    r"|claude\.ai/code/session|noreply@anthropic\.com", re.I)
_MESSAGE_FILE = re.compile(r"^(?:-[a-zA-Z]*F|--(?:file|body-file|notes-file|input|field))$")
_MESSAGE_FILE_JOINED = re.compile(r"^(?:-F|--(?:file|body-file|notes-file|input|field)=)(.+)")


def _skip_options(argv, with_value=()):
    i = 0
    while i < len(argv) and argv[i].startswith("-") and argv[i] != "-":
        if argv[i] == "--":
            return argv[i + 1:]
        i += 2 if argv[i] in with_value else 1
    return argv[i:]


def _operands(args):
    return [a for a in args if not a.startswith("-") or a == "-"]


def _flag(args, short="", *long):
    """Is a short letter (also inside a cluster such as -xdf) or a long flag present?"""
    for a in args:
        if a == "--":
            return False
        if a.startswith("--"):
            if a.split("=")[0] in long:
                return True
        elif a.startswith("-") and short and any(s in a[1:] for s in short):
            return True
    return False


class Guard:
    def __init__(self, cwd, raw):
        self.cwd, self.raw, self.found = cwd, raw, []
        self.moves = bool(re.search(r"\b(cd|pushd)\b", raw))
        self.attributed = False

    def add(self, level, message):
        if (level, message) not in self.found:
            self.found.append((level, message))

    def attribution(self, args):
        """Does a commit message or pull request text, inline or in a file, name Claude as an author?"""
        texts = [self.raw]
        for flag, value in zip(args, args[1:] + [""]):
            joined = _MESSAGE_FILE_JOINED.match(flag)
            path = value if _MESSAGE_FILE.match(flag) else joined.group(1) if joined else ""
            path = os.path.join(self.cwd, os.path.expanduser(path.split("=@")[-1]))
            if os.path.isfile(path):
                try:
                    with open(path, encoding="utf-8", errors="replace") as handle:
                        texts.append(handle.read(400_000))
                except OSError:
                    pass
        self.attributed = self.attributed or any(_ATTRIBUTION.search(text) for text in texts)

    # -- entry -----------------------------------------------------------------
    def check(self, text, depth=0):
        if depth > 6:
            return self.add(ASK, "command is nested too deeply to check")
        try:
            cmds, nested = parse(text)
        except ParseError:
            if ENV_NAME.search(text):
                self.add(DENY, "the command names an env file and could not be parsed")
            else:
                self.add(ASK, "the command could not be parsed, so it could not be checked")
            return
        feeds_xargs = {id(c.piped_from) for c in cmds
                       if c.piped_from and any(os.path.basename(w) in ("xargs", "parallel") for w in c.words[:2])}
        for cmd in cmds:
            for op, target in cmd.redirects:
                if op == "<<<":
                    continue
                self.path_word(target)
                if ">" in op and is_guard_path(target, self.cwd):
                    self.add(ASK, "writes to a protected hook/settings file: %s" % target)
                if ">" in op and re.match(r"/dev/(r?disk|sd|nvme)", target):
                    self.add(DENY, "writes to a raw disk")
            self.simple(cmd.words, cmd, id(cmd) in feeds_xargs, depth)
        for inner in nested:
            self.check(inner, depth + 1)

    # -- secret files ----------------------------------------------------------
    def path_word(self, word):
        """Deny when a word names, or expands to, a secret file."""
        if ENV_NAME.search(word):
            return self.add(DENY, "touches an env file (%s)" % self.short(word))
        for piece in {word, word.split("=", 1)[-1], re.split(r"[@:]", word)[-1]}:
            if not piece or len(piece) > 1000 or re.search(r"[\s()'\";|]", piece):
                continue
            pattern = re.search(r"[*?\[]", piece)
            named = "/" in piece or os.path.exists(os.path.join(self.cwd, piece)) or piece in _SECRET_NAMES or (
                _TF_SECRET.match(piece) and not pattern)
            if named and not piece.startswith(("http://", "https://")) and is_secret_path(piece, self.cwd):
                return self.add(DENY, "touches a secret file (%s)" % self.short(piece))
            if pattern:
                self.glob_word(piece)

    def glob_word(self, piece):
        folders = self.folders()
        if len(folders) > 1 and re.match(r"\s*(cd|pushd)\s", self.raw):
            del folders[0]  # nothing runs here before the first cd
        for folder in folders:
            for hit in glob.iglob(os.path.join(folder, os.path.expanduser(piece))):
                if is_secret_path(hit, self.cwd) and os.path.basename(hit).lower() not in _PUBLIC:
                    return self.add(DENY, "the pattern %s matches a secret file" % self.short(piece))
        if not self.moves:
            return
        if any(p[:1] in (".", "[") and p not in (".", "..") and fnmatch.fnmatch(".env", p)
                 for p in piece.split("/")):
            self.add(DENY, "the pattern %s matches env files" % self.short(piece))
        elif _TF_SECRET.match(os.path.basename(piece)):
            self.add(DENY, "the pattern %s matches Terraform state, plan or variable files" % self.short(piece))

    @staticmethod
    def short(word):
        return word if len(word) <= 60 else word[:57] + "..."

    def recursive_search(self, name, args):
        """`grep -r` opens hidden files, .env included, and Terraform's state, unless told not to."""
        deep = _flag(args, "rR", "--recursive", "--dereference-recursive") if name != "rg" else (
            _flag(args, "u.", "--hidden", "--unrestricted", "--no-ignore"))
        joined = " ".join(args)
        skips = r"(--exclude[=\s]|(-g|--glob)[=\s]*!)\S*\.%s"
        env = not re.search(skips % "env" + r"|--exclude=\.\*", joined)
        state = not all(re.search(skips % kind, joined) for kind in ("tfstate", "tfplan", "tfvars"))
        if not deep or not (env or state):
            return
        if re.search(r"--include(=|\s)", joined) and not ENV_NAME.search(joined) and not re.search(
                r"--include[=\s]\S*tf(state|plan|vars)", joined):
            return
        roots = [r for r in _operands(args)[1:] if r] or ["."]
        budget = 4000
        for root in roots:
            base = os.path.join(self.cwd, os.path.expanduser(root))
            for folder, dirs, files in os.walk(base):
                dirs[:] = [d for d in dirs if d not in ("node_modules", ".venv", ".git", ".next", "__pycache__")]
                if state and any(_TF_SECRET.match(f) for f in files):
                    return self.add(DENY, "a recursive search here would open Terraform state, plan or variable files; add "
                                          "--exclude='*.tfstate*' --exclude='*.tfplan' --exclude='*.tfvars*' (rg: -g '!*.tfstate*' ...) "
                                          "or search a narrower folder")
                if env and any(is_secret_path(os.path.join(folder, f), self.cwd) for f in files if "env" in f.lower()):
                    return self.add(DENY, "a recursive search here would open an env file; "
                                          "add --exclude='.env*' (rg: -g '!.env*') or search a narrower folder")
                budget -= 1
                if budget < 0:
                    return

    def check_words(self, name, args, feeds_xargs):
        if feeds_xargs:
            pass
        elif name in _NAME_ONLY or name in ("echo", "printf"):
            return
        elif name == "find":
            if not re.search(r"^-(exec|execdir|ok|okdir|delete|fprint)", "\n".join(args), re.M):
                return
        elif name in _GREPS:
            self.recursive_search(name, args)
            out, skip, pattern = [], False, _flag(args, "e", "--regexp", "--file")
            for a in args:
                if skip:
                    skip = False
                elif a in ("-e", "--regexp", "-g", "--glob", "--exclude", "--include", "--exclude-dir", "-t", "-A", "-B", "-C", "-m"):
                    skip = True
                elif a.startswith("-"):
                    if a.startswith(("--file=", "-f")):
                        out.append(a)
                elif not pattern:
                    pattern = True
                else:
                    out.append(a)
            args = out
        elif name in ("jq", "yq"):
            operands = _operands(args)
            args = operands[1:]
        elif name in ("sed", "awk", "gawk", "perl", "tr"):
            for a in args:
                if ENV_NAME.search(a):
                    self.add(DENY, "touches an env file (%s)" % self.short(a))
            args = _operands(args)[1:]
        elif name == "git":
            sub = _skip_options(args, ("-C", "-c"))
            if sub[:1] and sub[0] in ("check-ignore", "ls-files", "status"):
                return
            if sub[:1] == ["grep"]:
                return self.check_words("grep", sub[1:], False)
            args = [a for a in args if not re.search(r"\s", a)]
        elif name == "gh":
            args = [a for a in args if not re.search(r"\s", a)]
        for a in args:
            self.path_word(a)

    # -- one simple command ----------------------------------------------------
    def simple(self, words, cmd, feeds_xargs=False, depth=0):
        argv = list(words)
        while argv and (argv[0] in _KEYWORDS or re.match(r"^\w+\+?=", argv[0])):
            head = argv.pop(0)
            if "=" in head:
                self.path_word(head)
                if re.match(r"^(HUSKY=0|SKIP=|PRE_COMMIT_ALLOW_NO_CONFIG=)", head):
                    self.add(ASK, "switches off the commit checks (%s)" % head)
        if not argv:
            return
        name = os.path.basename(argv[0]).lower()
        name = re.sub(r"^(python|pip|node|ruby|perl|php)[\d.]+$", r"\1", name)
        args = argv[1:]

        # Wrappers: judge the command inside.
        if name in _WRAPPER_ARGS:
            if name in ("sudo", "doas"):
                self.add(ASK, "runs as administrator (%s)" % name)
            rest = _skip_options(args, _WRAPPER_ARGS[name])
            if name in ("timeout", "gtimeout"):
                rest = rest[1:]
            return self.simple(rest, cmd, feeds_xargs, depth) if rest else None
        if name == "env":
            rest = _skip_options(args, ("-u", "-C", "-S"))
            while rest and re.match(r"^\w+=", rest[0]):
                self.path_word(rest.pop(0))
            if not rest:
                return self.add(DENY, "prints every environment variable; test one with [ -n \"${NAME:+set}\" ]")
            return self.simple(rest, cmd, feeds_xargs, depth)
        if name in ("uv", "poetry", "pdm", "pipenv") and args[:1] == ["run"]:
            valued = ("--with", "--env-file", "--extra", "--group", "-p", "--python", "--project", "--directory", "--package", "-m", "--module")
            if "--env-file" in args:
                self.add(ASK, "loads an env file into the command")
            if any(a.split("=")[0] in ("--with", "--with-requirements") for a in args):
                self.add(ASK, "downloads and runs a package that is not in the lockfile")
            rest = _skip_options(args[1:], valued)
            if rest and rest[0].endswith(".py"):
                rest = ["python"] + rest
            return self.simple(rest, cmd, feeds_xargs, depth) if rest else None
        if name in ("pnpm", "npm", "yarn") and args[:1] == ["exec"]:
            rest = _skip_options(args[1:])
            if rest and not self.local_bin(rest[0]):
                self.add(ASK, "downloads and runs the package %s" % rest[0])
            return self.simple(rest, cmd, feeds_xargs, depth) if rest else None
        if name in _SHELLS and _flag(args, "c"):
            at = next((i for i, a in enumerate(args) if re.match(r"^-\w*c$", a)), None)
            if at is not None and at + 1 < len(args):
                if re.search(r"\b(curl|wget)\b", args[at + 1]) and args[at + 1].lstrip().startswith(("$(", "`")):
                    self.add(ASK, "runs a script from the internet")
                return self.check(args[at + 1], depth + 1)
        if name == "eval":
            return self.check(" ".join(args), depth + 1)

        self.check_words(name, args, feeds_xargs)
        self.printing(name, args)
        self.destructive(name, args)
        self.cloud(name, args, depth)
        self.git(name, args)
        self.docker(name, args, cmd, depth)
        self.supply_chain(name, args, cmd)
        self.code(name, args, cmd, depth)
        self.guard_files(name, args)

    @staticmethod
    def local(folder, name):
        while True:
            if os.path.exists(os.path.join(folder, "node_modules", ".bin", name)):
                return True
            parent = os.path.dirname(folder)
            if parent == folder:
                return False
            folder = parent

    def local_bin(self, name):
        return any(self.local(os.path.normpath(f), name) for f in self.folders())

    def folders(self):
        """Where the command may run: here, and each folder it changes to."""
        return [self.cwd] + [os.path.join(self.cwd, os.path.expanduser(m)) for m in re.findall(r"\b(?:cd|pushd)\s+([^\s;&|]+)", self.raw)]

    # -- printing secrets ------------------------------------------------------
    def printing(self, name, args):
        joined = " ".join(args)
        if name in ("echo", "printf", "print", "printenv"):
            names = _SECRET_REF.findall(joined) if name != "printenv" else _operands(args)
            if name == "printenv" and not names:
                self.add(DENY, "prints every environment variable")
            masked = set(re.findall(r"\$\{(\w+):?\+", joined))
            for var in names:
                if var not in masked and _SECRET_VAR.search(var) and not _NOT_SECRET_VAR.search(var):
                    self.add(DENY, "prints the secret variable %s; use ${%s:+set} to check that it is set" % (var, var))
        if name in ("set", "export", "declare", "typeset", "readonly") and not _operands(args) and (
                name != "set" or not args):
            if name in ("set", "export") or _flag(args, "xp"):
                self.add(DENY, "prints every shell variable")
        sub = " ".join([name] + args)
        for rx in (
            r"^gh auth (token|status .*(-t\b|--show-token))", r"^security (find-\S*password|dump-keychain|export)",
            r"^aws configure (get|export-credentials)", r"^aws (secretsmanager get-secret|ssm get-param\S* .*--with-decryption|sts get-session|ecr get-login)",
            r"^gcloud (auth .*print-\S*token|secrets versions access)", r"^az (keyvault secret show|account get-access-token)",
            r"^op (read|item get|inject)", r"^vault (read|kv get)", r"^pass (show|\S+/)", r"^doppler secrets",
            r"^kubectl .*\bget\b.*\bsecrets?\b.*(-o|--output)", r"^git credential(-\S+)? (fill|get)", r"^heroku config",
            r"^vercel env pull", r"^stripe config .*--list", r"^npm (token|config (ls|list|get) .*auth)",
        ):
            if re.search(rx, sub):
                self.add(DENY, "prints credentials (%s)" % self.short(sub))

    # -- destructive -----------------------------------------------------------
    def destructive(self, name, args):
        ops = _operands(args)
        if name in ("rm", "srm", "shred", "unlink"):
            recursive = _flag(args, "rR", "--recursive")
            for target in ops:
                path = os.path.expanduser(target.replace("$HOME", HOME).replace("${HOME}", HOME))
                full = os.path.normpath(os.path.join(self.cwd, path))
                bare = full[:-2] if full.endswith("/*") else full
                if recursive and not re.search(r"[$`]", path) and (
                        bare in ("/", HOME, os.path.dirname(HOME)) or bare.count("/") == 1
                        or target.strip("./") == "" or self.cwd.startswith(bare + "/")
                        or os.path.basename(bare) == ".git" or os.path.isdir(os.path.join(bare, ".git"))):
                    self.add(DENY, "deletes a home, system, repository or .git folder (%s)" % target)
            scratch = ops and all(re.match(r"^(/private)?/tmp/claude-[^/]+/.+", os.path.normpath(t)) and ".." not in t
                                  and not re.search(r"[$`]", t) for t in ops)
            if recursive and not scratch:
                self.add(ASK, "deletes folders recursively: %s" % self.short(" ".join(ops)))
            elif any("*" in t for t in ops) and not scratch:
                self.add(ASK, "deletes by pattern: %s" % self.short(" ".join(ops)))
        elif name == "find":
            if "-delete" in args:
                self.add(ASK, "find -delete removes files")
            for i, a in enumerate(args):
                if a in ("-exec", "-execdir", "-ok", "-okdir"):
                    inner = []
                    for b in args[i + 1:]:
                        if b in (";", "+"):
                            break
                        inner.append(b)
                    self.simple(inner, Cmd())
        elif name in ("mkfs", "fdisk", "wipefs") or name.startswith("mkfs."):
            self.add(DENY, "formats a disk")
        elif name == "dd" and any(re.match(r"of=/dev/(r?disk|sd|nvme)", a) for a in args):
            self.add(DENY, "writes to a raw disk")
        elif name == "diskutil" and re.search(r"erase|partition|delete", " ".join(args), re.I):
            self.add(DENY, "erases a disk")
        elif name in ("shutdown", "reboot", "halt", "launchctl", "crontab", "killall", "pkill", "su", "visudo", "csrutil", "spctl"):
            if not (name == "crontab" and args == ["-l"]) and not (name == "launchctl" and args[:1] in (["list"], ["print"])):
                self.add(ASK, "changes the system or stops other programs (%s)" % name)
        elif name in ("chmod", "chown") and (_flag(args, "R", "--recursive") or any(re.match(r"^0?777$|^a\+rwx$", a) for a in args)):
            self.add(ASK, "changes permissions widely")
        elif name == "truncate":
            self.add(ASK, "empties files")
        elif name == "dropdb" or (name == "redis-cli" and re.search(r"flush(all|db)", " ".join(args), re.I)):
            self.add(ASK, "deletes a database (%s)" % name)
        elif name == "alembic" and any(a in ("downgrade", "stamp") for a in args):
            self.add(ASK, "rolls back or rewrites the database schema version")
        elif name in ("prisma", "supabase", "drizzle-kit", "sequelize", "knex", "rails", "rake") and re.search(
                r"\breset\b|--force-reset|--accept-data-loss|\bdrop\b|rollback|db:(drop|reset)", " ".join(args)):
            self.add(ASK, "resets the database")
        elif name == "pulumi" and any(a in ("destroy", "up", "import") for a in args):
            self.add(ASK, "changes cloud infrastructure")
        elif name in ("kubectl", "helm") and any(a in ("delete", "apply", "drain", "scale", "uninstall", "upgrade", "replace", "patch", "exec") for a in args):
            self.add(ASK, "changes a cluster")
        elif name in ("az", "gcloud") and re.search(r"\b(delete|terminate|remove|rm|rb|purge|put|create|update|cp|sync|deploy)", " ".join(args)):
            self.add(ASK, "changes cloud resources")
        elif name == "stripe" and "--live" in args:
            self.add(ASK, "uses live Stripe data")
        elif name == "claude" and re.search(r"--(allow-)?dangerously|bypassPermissions|--settings|--bare|--safe-mode", " ".join(args)):
            self.add(ASK, "starts Claude without these protections")
        if name in ("make", "just", "pnpm", "npm", "yarn", "bun") and any(_RESET_NAME.search(a) for a in ops):
            self.add(ASK, "runs a reset/destroy task (%s)" % self.short(" ".join([name] + ops)))
        if name in _DB_CLIENTS:
            for rx, what in _SQL:
                if rx.search(self.raw):
                    self.add(ASK, what)
            for a in args:
                if a.startswith("-f") or a.startswith("--file") or a.endswith(".sql"):
                    self.add(ASK, "runs a SQL file against a database")
                    break

    # -- Terraform and AWS -----------------------------------------------------
    def cloud(self, name, args, depth):
        """The agent writes Terraform and checks it offline; a person runs what reaches an account."""
        if name in _TERRAFORM:
            return self.terraform(args)
        if re.match(r"^[$`]", name) and re.search(r"\b(terraform|tofu|terragrunt)\b", self.raw):  # TF=terraform; $TF plan
            return self.terraform(args)
        if name == "aws" and args[:1] not in ([], ["--version"]) and args[-1] != "help":
            return self.add(DENY, "the aws CLI %s" % _FOR_A_PERSON)
        if name in _READERS or name in _INTERPRETERS or name in ("git", "gh", "find", "sed", "awk", "gawk"):
            return
        # Inside another program: `docker run hashicorp/terraform apply`, `watch "terraform show"`.
        for i, arg in enumerate(args):
            if re.match(r"^(\S*/)?(terraform|tofu|terragrunt)([:@]\S*)?$", arg):
                rest = _skip_options(args[i + 1:])
                if args[i - 1:i] == ["--entrypoint"]:
                    rest = rest[1:]  # the image
                if rest and re.match(r"^(%s)$" % _TF_VERBS, rest[0]):
                    if rest[0] == "test":
                        self.add(DENY, "terraform test: run it directly, so that its test files can be checked first")
                    else:
                        self.terraform(rest)
            elif re.match(r"^(\S*/)?aws(-cli)?([:@]\S*)?$", arg) and re.match(
                    r"^%s$" % _AWS, (_skip_options(args[i + 1:], ("--profile", "--region")) or [""])[0]):
                self.cloud("aws", args[i + 1:], depth)
            elif re.match(r"^\s*(\S*/)?(terraform|tofu|terragrunt|aws)\s", arg):
                self.check(arg, depth + 1)

    def terraform(self, args):
        rest = _skip_options(args)
        if not rest or rest[0] in ("fmt", "validate", "version") or args[0] in ("-help", "--help", "-h"):
            return
        verb, flags = rest[0], ["-" + a.lstrip("-") for a in rest[1:] if a.startswith("-")]
        if rest[-1] in ("-help", "--help", "-h") and len(flags) == 1:
            return
        if verb == "init":
            if {a for a in flags if re.match(r"^-backend(=|$)", a)} != {"-backend=false"}:
                self.add(DENY, "terraform init without -backend=false %s" % _FOR_A_PERSON)
            elif any(re.match(r"^-(upgrade|from-module)(=|$)", a) for a in flags):
                self.add(ASK, "changes the locked provider versions or copies a module from elsewhere")
        elif verb == "test":
            self.terraform_test([a for a in args if a.startswith("-chdir=")], flags)
        else:
            self.add(DENY, "terraform %s %s" % (self.short(verb), _FOR_A_PERSON))

    def terraform_test(self, chdir, flags):
        folder = os.path.join(self.cwd, os.path.expanduser(chdir[-1].split("=", 1)[1])) if chdir else self.cwd
        tests = [a.split("=", 1)[1] for a in flags if a.startswith("-test-directory=")]
        if any(a.startswith("-cloud-run") for a in flags) or "TF_CLI_ARGS" in self.raw:
            problems = ["no -cloud-run and no TF_CLI_ARGS"]
        elif "-test-directory" in flags:
            problems = ["write -test-directory=<folder>, with the equals sign"]
        elif self.moves:
            problems = ["use `terraform -chdir=<folder> test` instead of cd, so that its test files can be checked first"]
        elif ".tftest." in re.sub(r"-filter[=\s]\S+", "", self.raw):
            problems = ["change the test files in a call of their own, so that they can be checked first"]
        else:
            problems = terraform_test_problems(folder, *tests[-1:])
        for problem in problems:
            self.add(DENY, "terraform test: %s" % problem)

    def git(self, name, args):
        if name == "gh":
            text = " ".join(args)
            if re.search(r"^(repo (delete|edit|archive)|pr merge|release (create|delete|edit)|secret (set|delete|remove)|variable (set|delete)|workflow (run|disable)|run delete|auth (login|logout|refresh)|ssh-key|gpg-key)", text) \
                    or (text.startswith("api") and re.search(r"(-X|--method)[ =]*(DELETE|PUT|PATCH|POST)", text)):
                self.add(ASK, "changes GitHub (gh %s)" % self.short(text))
            if re.search(r"^(pr|issue|release) (create|new|edit|comment|review|merge)\b", text) or (
                    text.startswith("api") and _flag(args, "fF", "--field", "--raw-field", "--input")):
                self.attribution(args)
            return
        if name != "git":
            return
        if any(re.match(r"^(core\.hooksPath|core\.fsmonitor|alias\.|core\.sshCommand)", a, re.I) for a in args):
            self.add(ASK, "changes git hooks or aliases")
        sub = _skip_options(args, ("-C", "-c", "--git-dir", "--work-tree"))
        if not sub:
            return
        verb, rest = sub[0], sub[1:]
        ops = _operands(rest)
        if verb in ("commit", "merge", "tag"):
            self.attribution(rest)
        text = None
        if verb == "reset" and "--hard" in rest:
            text = "git reset --hard throws away uncommitted work"
        elif verb == "clean" and _flag(rest, "f", "--force") and not _flag(rest, "n", "--dry-run"):
            text = "git clean deletes untracked files"
        elif verb == "checkout" and ("--" in rest or "." in ops or _flag(rest, "f", "--force")):
            text = "git checkout throws away uncommitted changes"
        elif verb == "restore" and not (_flag(rest, "S", "--staged") and not _flag(rest, "W", "--worktree")):
            text = "git restore throws away uncommitted changes"
        elif verb == "switch" and _flag(rest, "f", "--force", "--discard-changes"):
            text = "git switch throws away uncommitted changes"
        elif verb == "stash" and ops[:1] and ops[0] in ("drop", "clear"):
            text = "deletes stashed work"
        elif verb == "branch" and ("-D" in rest or ("--delete" in rest and "--force" in rest)):
            text = "deletes a branch that may not be merged"
        elif verb == "push" and (_flag(rest, "fd", "--force", "--force-with-lease", "--delete", "--mirror", "--prune")
                                 or any(o.startswith(("+", ":")) for o in ops)):
            text = "force-pushes or deletes on the remote"
        elif verb == "tag" and _flag(rest, "d", "--delete"):
            text = "deletes a tag"
        elif verb in ("filter-branch", "filter-repo", "update-ref") or (verb == "reflog" and ops[:1] in (["expire"], ["delete"])) \
                or (verb == "gc" and any(a.startswith("--prune") for a in rest)):
            text = "rewrites or erases git history"
        elif verb == "worktree" and ops[:1] == ["remove"] and _flag(rest, "f", "--force"):
            text = "deletes a worktree with its changes"
        if text:
            self.add(ASK, text)
        if verb in ("commit", "push", "merge", "rebase", "cherry-pick", "am") and (
                "--no-verify" in rest or (verb == "commit" and any(re.match(r"^-[a-zA-Z]*n[a-zA-Z]*$", a) and not a.startswith("-m") for a in rest))):
            self.add(ASK, "skips the git hooks (--no-verify)")

    def docker(self, name, args, cmd, depth):
        if name == "docker-compose":
            name, args = "docker", ["compose"] + args
        if name not in ("docker", "podman"):
            return
        rest = _skip_options(args, ("-H", "--host", "-c", "--context", "-l", "--log-level"))
        compose = rest[:1] == ["compose"]
        if compose:
            rest = _skip_options(rest[1:], ("-f", "--file", "-p", "--project-name", "--profile", "--env-file", "--project-directory"))
        if not rest:
            return
        verb, tail = rest[0], rest[1:]
        two = " ".join(rest[:2])
        if compose and verb == "down" and _flag(tail, "v", "--volumes"):
            self.add(ASK, "docker compose down -v deletes the database volumes")
        elif verb == "rm" and _flag(tail, "vf", "--volumes", "--force"):
            self.add(ASK, "deletes containers and possibly their data")
        elif re.match(r"^(volume (rm|remove|prune)|system prune|container (rm|prune)|image prune|network prune|builder prune)", two):
            self.add(ASK, "docker %s deletes data" % two)
        elif verb in ("push", "login"):
            self.add(ASK, "docker %s" % verb)
        elif compose and verb == "config" and not _flag(tail, "q", "--quiet", "--services", "--images", "--volumes", "--profiles"):
            self.add(DENY, "docker compose config prints the values from .env; use --services, --images or --quiet")
        elif (verb == "inspect" or two == "container inspect") and not any(a.startswith(("-f", "--format")) for a in tail):
            self.add(DENY, "docker inspect prints container secrets; pass --format with only the field you need")
        elif verb == "inspect" and re.search(r"Env|json \.\s*}|json \.Config\s*}", " ".join(tail)):
            self.add(DENY, "docker inspect prints container secrets")
        if verb == "run" and re.search(r"--privileged|(-v|--volume)[ =]?(/|~|\$HOME):", " ".join(tail)):
            self.add(ASK, "gives a container access to the whole machine")
        if verb == "exec":
            inner = _skip_options(tail, ("-e", "--env", "-u", "--user", "-w", "--workdir", "--env-file", "--index"))[1:]
            if inner:
                self.simple(inner, cmd, False, depth + 1)

    # -- code from elsewhere ---------------------------------------------------
    def supply_chain(self, name, args, cmd):
        ops = _operands(args)
        source = cmd.piped_from
        while source is not None:
            first = {os.path.basename(w) for w in source.words[:2]}
            if name in _INTERPRETERS and first & {"curl", "wget", "http"} and not _flag(args, "c", "--eval") and not _flag(args, "mep"):
                self.add(ASK, "runs a script straight from the internet")
            if name in _SHELLS and first & {"base64", "xxd", "openssl", "gunzip"}:
                self.add(ASK, "runs a script that was encoded, so it cannot be checked")
            source = source.piped_from
        if name in ("bash", "sh", "zsh", "source", ".") and any(a.startswith("<(") and re.search(r"curl|wget", a) for a in args):
            self.add(ASK, "runs a script straight from the internet")
        if name in ("npx", "bunx", "pnpx", "uvx") or (name in ("pnpm", "yarn") and ops[:1] == ["dlx"]) or (name == "pipx" and ops[:1] == ["run"]):
            target = ops[1:] if ops[:1] in (["dlx"], ["run"]) and name in ("pnpm", "yarn", "pipx") else ops
            if not target or not (name == "npx" and self.local_bin(target[0])):
                self.add(ASK, "downloads and runs the package %s" % (target[0] if target else "?"))
            elif target:
                self.simple(target, Cmd())
        adds = {"npm": ("install", "i", "add"), "pnpm": ("add", "install", "i"), "yarn": ("add",), "bun": ("add",),
                "uv": ("add",), "poetry": ("add",), "cargo": ("add", "install"), "gem": ("install",), "brew": ("install", "upgrade", "tap"),
                "go": ("get", "install"), "pipx": ("install",)}
        if name in adds and ops[:1] and ops[0] in adds[name] and [o for o in ops[1:] if not o.startswith(".")]:
            self.add(ASK, "installs new packages: %s" % self.short(" ".join(ops[1:])))
        pip = args if name == "pip" else (args[1:] if name == "uv" and args[:1] == ["pip"] else (
            args[2:] if name == "python" and args[:2] == ["-m", "pip"] else None))
        if pip and pip[0] == "install" and "-r" not in pip and [o for o in _operands(pip)[1:] if not o.startswith(".")]:
            self.add(ASK, "installs new packages: %s" % self.short(" ".join(pip[1:])))
        if name == "uv" and ops[:2] == ["tool", "install"]:
            self.add(ASK, "installs a new tool")
        if (name in ("npm", "pnpm", "yarn", "uv", "cargo", "poetry") and ops[:1] == ["publish"]) or name == "twine":
            self.add(ASK, "publishes a package")
        if name in ("curl", "wget", "http"):
            text = " ".join(args)
            urls = re.findall(r"https?://([^/\s:'\"]+)", text)
            remote = [u for u in urls if not re.match(r"^(localhost|127\.|0\.0\.0\.0|\[::1\]|host\.docker\.internal|.*\.(local|test|internal)$)", u)]
            if remote and re.search(r"(^|\s)(-T|--upload-file|--post-file)|(^|\s)(-d|--data\S*|-F|--form)[= ]?\S*@", text):
                self.add(ASK, "uploads a file to %s" % remote[0])
        if name in ("ssh", "scp", "sftp", "nc", "ncat", "netcat", "telnet", "socat", "ngrok", "cloudflared") or (
                name == "rsync" and any(re.search(r"^[^/]+:", o) for o in ops)):
            if not (name in ("nc", "ncat", "netcat") and _flag(args, "z") and re.search(r"localhost|127\.0\.0\.1", " ".join(args))):
                self.add(ASK, "opens a connection to another machine (%s)" % name)

    # -- inline code and script files ------------------------------------------
    def code(self, name, args, cmd, depth):
        path_like = "/" in (cmd.words[0] if cmd.words else "") and name.endswith((".sh", ".py", ".js", ".mjs", ".ts", ".command"))
        if name not in _INTERPRETERS and not path_like and name not in ("source", "."):
            return
        texts = list(cmd.heredocs) + [t for op, t in cmd.redirects if op == "<<<"]
        if cmd.piped_from and not _operands(args):
            texts += cmd.piped_from.heredocs
            if cmd.piped_from.words[:1] in (["echo"], ["printf"]):
                texts.append(" ".join(cmd.piped_from.words[1:]))
        for i, a in enumerate(args[:-1]):
            if a in ("-c", "-e", "-p", "-pe", "-ne", "--eval", "--print"):
                texts.append(args[i + 1])
        for text in texts:
            if name in _SHELLS:
                self.check(text, depth + 1)
            else:
                self.scan(text, "inline code")
        if texts and not path_like:
            return
        script = cmd.words[0] if path_like else next((a for a in args if not a.startswith("-")), None)
        if "-m" in args or not script:
            return
        script = os.path.join(self.cwd, os.path.expanduser(script))
        if _RESET_NAME.search(os.path.basename(script)):
            self.add(ASK, "runs a reset/destroy script (%s)" % os.path.basename(script))
        if not os.path.isfile(script):
            return
        shell = script.endswith((".sh", ".command")) or name in _SHELLS
        reviewed = self.committed(script)
        if reviewed and not shell:
            return
        # Not committed means nobody has reviewed it: read it before it runs.
        if re.match(r"^(%s/Downloads|/tmp|/private/tmp|/var/tmp)/" % re.escape(HOME), script) and "/claude-" not in script and not reviewed:
            self.add(ASK, "runs a script from a download or temp folder (%s)" % os.path.basename(script))
        try:
            with open(script, encoding="utf-8", errors="replace") as handle:
                text = handle.read(400_000)
        except OSError:
            return self.add(ASK, "runs a script that could not be read first")
        label = "%s %s" % ("script" if reviewed else "uncommitted script", os.path.basename(script))
        if shell:
            before = len(self.found)
            self.check(text, depth + 1)
            # A committed script was read by a person, but that doesn't make a cloud command the agent's to run.
            self.found[before:] = [(level, "%s: %s" % (label, m)) for level, m in self.found[before:]
                                   if not reviewed or m.endswith(_FOR_A_PERSON)]
        else:
            self.scan(text, label)

    def scan(self, text, label):
        if ENV_NAME.search(text):
            self.add(DENY, "%s opens an env file" % label)
        if _TF_SECRET_CODE.search(text):
            self.add(DENY, "%s opens a Terraform state, plan or variable file" % label)
        if _ENV_DUMP_CODE.search(text):
            self.add(DENY, "%s reads the whole environment" % label)
        if _TF_CODE.search(text):
            self.add(DENY, "%s: terraform %s %s" % (label, _TF_CODE.search(text).group(1), _FOR_A_PERSON))
        if _AWS_CODE.search(text):
            self.add(DENY, "%s: the aws CLI %s" % (label, _FOR_A_PERSON))
        for rx, what in _CODE_RISK + _SQL:
            if rx.search(text):
                self.add(ASK, "%s: %s" % (label, what))

    @staticmethod
    def committed(path):
        folder = os.path.dirname(path)
        try:
            base = ["git", "-C", folder]
            tracked = subprocess.run(base + ["ls-files", "--error-unmatch", path], capture_output=True, timeout=5)
            changed = subprocess.run(base + ["diff", "--quiet", "HEAD", "--", path], capture_output=True, timeout=5)
        except (OSError, subprocess.SubprocessError):
            return False
        return tracked.returncode == 0 and changed.returncode == 0

    def guard_files(self, name, args):
        writes = name not in _READERS and name not in ("git", "find", "gh", "python") and not (
            name in ("sed", "awk") and not _flag(args, "i", "--in-place"))
        if writes and any(is_guard_path(a, self.cwd) for a in _operands(args)):
            self.add(ASK, "changes a protected hook/settings file")


# --------------------------------------------------------------------------- events

_PATH_KEYS = {"path", "file_path", "filepath", "notebook_path", "file", "filename", "uri", "source", "src", "glob", "paths", "files"}


def _strings(value, key=""):
    if isinstance(value, str):
        yield key, value
    elif isinstance(value, dict):
        for k, v in value.items():
            for item in _strings(v, k.lower()):
                yield item
    elif isinstance(value, list):
        for v in value:
            for item in _strings(v, key):
                yield item


def pre_tool(data):
    tool, tool_input = data.get("tool_name", ""), data.get("tool_input") or {}
    cwd = data.get("cwd") or os.getcwd()
    guard = Guard(cwd, str(tool_input.get("command", "")))
    if tool in ("Bash", "Monitor") and guard.raw:
        guard.check(guard.raw)
    for key, text in _strings(tool_input):
        if key in _PATH_KEYS and "\n" not in text and len(text) < 2000:
            if is_secret_path(text, cwd) or (key == "glob" and ENV_NAME.search(text) and not text.startswith("!")):
                guard.add(DENY, "%s on a secret file (%s)" % (tool, os.path.basename(text)))
            elif tool in ("Write", "Edit", "MultiEdit", "NotebookEdit") and is_guard_path(text, cwd):
                guard.add(ASK, "changes a protected hook/settings file (%s)" % os.path.basename(text))
    # A secret in the input means it already leaked into the conversation: do not spread it.
    everything = "\n".join(text for _, text in _strings(tool_input))
    _, hits = redact(everything, known_secrets(cwd))
    if hits:
        guard.add(DENY, "the input contains a secret (%s); refer to the variable by name" % ", ".join(sorted(set(hits))))
    if tool in ("Write", "Edit", "NotebookEdit") and "/.claude/hooks/" not in str(tool_input.get("file_path", "")):
        written = str(tool_input.get("content", "")) + str(tool_input.get("new_string", "")) + str(tool_input.get("new_source", ""))
        if re.search(r"\[REDACTED:[\w-]+\]", written):
            guard.add(DENY, "this would write a [REDACTED:...] marker over the real value; leave that line alone")
    denied = [m for level, m in guard.found if level == DENY]
    if guard.attributed and not denied:
        return {"hookSpecificOutput": {
            "hookEventName": "PreToolUse", "permissionDecision": DENY,
            "permissionDecisionReason": "Commit hook: this text names Claude as an author. Fluxrate wants no such line in a "
                                        "commit message or on GitHub: no Co-Authored-By for Claude, no \"Generated with\" "
                                        "line, no session link. Write the text again without it and run the command again."}}
    if not guard.found:
        return None
    level, messages = (DENY, denied) if denied else (ASK, [m for _, m in guard.found])
    reason = "Security hook: " + "; ".join(messages[:4]) + "."
    if level == ASK and data.get("permission_mode") == "bypassPermissions":
        level = DENY  # nobody would be asked in this mode
        reason += " This needs the user's approval, and permission prompts are off."
    if level == DENY:
        reason += " Do not work around this. If it is really needed, ask the user to do it themselves."
    return {"hookSpecificOutput": {"hookEventName": "PreToolUse", "permissionDecision": level,
                                   "permissionDecisionReason": reason}}


def post_tool(data):
    response = data.get("tool_response")
    hits = []
    clean = redact_tree(response, known_secrets(data.get("cwd") or os.getcwd()), hits)
    if not hits:
        return None
    names = ", ".join(sorted(set(hits)))
    return {"hookSpecificOutput": {
        "hookEventName": "PostToolUse", "updatedToolOutput": clean,
        "additionalContext": "Security hook: secret values were removed from this output (%s). Do not try to recover them." % names}}


def post_failure(data):
    """A failed call's text cannot be replaced (Claude Code limit), so warn instead."""
    _, hits = redact(str(data.get("error", "")), known_secrets(data.get("cwd") or os.getcwd()))
    if not hits:
        return None
    names = ", ".join(sorted(set(hits)))
    return {"systemMessage": "Security hook: a failed command printed a secret (%s) into this session. Rotate it." % names,
            "hookSpecificOutput": {"hookEventName": "PostToolUseFailure",
                                   "additionalContext": "The error above contains a secret (%s). Never repeat it, write it or use it. Tell the user to rotate it." % names}}


def prompt(data):
    _, hits = redact(str(data.get("prompt", "")), known_secrets(data.get("cwd") or os.getcwd()))
    if not hits:
        return None
    return {"decision": "block",
            "reason": "Security hook: your message contains a secret (%s), so it was not sent. Remove it and send again. "
                      "It may still be in the local prompt history." % ", ".join(sorted(set(hits))),
            "hookSpecificOutput": {"hookEventName": "UserPromptSubmit", "suppressOriginalPrompt": True}}


def main():
    if sys.argv[1:2] == ["terraform-tests"]:  # CI: `security_guard.py terraform-tests <folder>`
        problems = terraform_test_problems(sys.argv[2])
        print("\n".join(problems) or "Only mocked providers and plans")
        return 1 if problems else 0
    data = json.load(sys.stdin)
    event = data.get("hook_event_name", "")
    try:
        result = {"PreToolUse": pre_tool, "PostToolUse": post_tool, "PostToolUseFailure": post_failure,
                  "UserPromptSubmit": prompt}[event](data)
    except Exception as error:  # fail closed, and never echo the input
        where = "%s at line %s" % (type(error).__name__, error.__traceback__.tb_lineno)
        if event == "PostToolUse":
            result = {"hookSpecificOutput": {"hookEventName": event, "updatedToolOutput": withhold(data.get("tool_response"))}}
        elif event == "PreToolUse":
            sys.stderr.write("Security hook crashed (%s), so the call was blocked. Tell the user.\n" % where)
            return 2
        else:
            result = {"systemMessage": "Security hook crashed on %s (%s)." % (event, where)}
    if result:
        sys.stdout.write(json.dumps(result))
    return 0


if __name__ == "__main__":
    sys.exit(main())
