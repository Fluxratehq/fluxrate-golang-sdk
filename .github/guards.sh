#!/usr/bin/env bash
# Guards against leaked keys, unsafe workflows and planted agent files.
#
# The same file is in backend, frontend, fluxrate-qa and both SDKs. Change it in backend, where
# tests/test_ci_guards.py covers it, and copy it to the others.
#
#   guards.sh staged      git hook: no secrets in what is about to be committed
#   guards.sh message F   git hook: no line in the commit message F that names Claude as an author
#   guards.sh secrets     CI: no secrets in the pull request's commits (elsewhere: in all history)
#   guards.sh workflows   CI: actionlint and zizmor, when a pull request changes .github/
#   guards.sh reviewed    CI: files that run by themselves need the label agent-config-reviewed
#
# In CI it needs `fetch-depth: 0`, and the merge commit that actions/checkout gets by default.
set -euo pipefail

cd "$(git rev-parse --show-toplevel)"

fail() {
  echo "${GITHUB_ACTIONS:+::error::}$1"
  exit 1
}

is_pull_request() { [ "${GITHUB_EVENT_NAME:-}" = pull_request ]; }

# CI checks a pull request out merged into its base: HEAD^1 is the base, HEAD^2 the pull request.
require_merge_commit() {
  git rev-parse --verify --quiet 'HEAD^2^{commit}' > /dev/null ||
    fail "HEAD is not the pull request merged into its base, so there is nothing to compare."
}

# Puts the program's path in $tool, downloading it the first time.
# To update one: change the version and both hashes, from the digests on its GitHub release page.
fetch() {
  local release sha256 dir tmp
  case "$1 $(uname -sm)" in
    'gitleaks Linux x86_64')
      release=gitleaks/gitleaks/releases/download/v8.30.1/gitleaks_8.30.1_linux_x64.tar.gz
      sha256=551f6fc83ea457d62a0d98237cbad105af8d557003051f41f3e7ca7b3f2470eb ;;
    'gitleaks Darwin arm64')
      release=gitleaks/gitleaks/releases/download/v8.30.1/gitleaks_8.30.1_darwin_arm64.tar.gz
      sha256=b40ab0ae55c505963e365f271a8d3846efbc170aa17f2607f13df610a9aeb6a5 ;;
    'actionlint Linux x86_64')
      release=rhysd/actionlint/releases/download/v1.7.12/actionlint_1.7.12_linux_amd64.tar.gz
      sha256=8aca8db96f1b94770f1b0d72b6dddcb1ebb8123cb3712530b08cc387b349a3d8 ;;
    'actionlint Darwin arm64')
      release=rhysd/actionlint/releases/download/v1.7.12/actionlint_1.7.12_darwin_arm64.tar.gz
      sha256=aba9ced2dee8d27fecca3dc7feb1a7f9a52caefa1eb46f3271ea66b6e0e6953f ;;
    'zizmor Linux x86_64')
      release=zizmorcore/zizmor/releases/download/v1.33.1/zizmor-x86_64-unknown-linux-gnu.tar.gz
      sha256=3e6a301c7a820a2501915f5a9de8c0486da82bdec7965f068477538a98743d43 ;;
    'zizmor Darwin arm64')
      release=zizmorcore/zizmor/releases/download/v1.33.1/zizmor-aarch64-apple-darwin.tar.gz
      sha256=68516d45723aac36e9c87c47d56e8418009fcb919c6ceb44514d85b9d0c1c011 ;;
    *)
      tool=$(type -P "$1") || fail "Install $1 yourself: guards.sh has none for this machine."
      return ;;
  esac
  dir="${XDG_CACHE_HOME:-$HOME/.cache}/fluxrate-guards/$sha256"
  tool="$dir/$1"
  if [ -x "$tool" ]; then return; fi
  # Each step says `|| fail`: bash ignores `set -e` in a function called before `&&` or `||`.
  tmp=$(mktemp -d) || fail "No temporary folder."
  curl -fsSL --proto '=https' --retry 3 --max-time 120 -o "$tmp/archive" \
    "https://github.com/$release" || fail "Could not download $1."
  [ "$(sha256_of "$tmp/archive")" = "$sha256" ] ||
    fail "The SHA-256 of $release is not the one in guards.sh. It was not run."
  { tar -xzf "$tmp/archive" -C "$tmp" "$1" && mkdir -p "$dir" && mv "$tmp/$1" "$tool"; } ||
    fail "Could not unpack $1."
  rm -f "$tmp/archive" && rmdir "$tmp"
}

sha256_of() {
  if command -v sha256sum > /dev/null; then sha256sum "$1"; else shasum -a 256 "$1"; fi | cut -d' ' -f1
}

# gitleaks reports success when git fails and it could read nothing, so look for its error too.
gitleaks() {
  local output found=0
  fetch gitleaks
  output=$("$tool" git . --redact --no-banner --no-color --verbose "$@" 2>&1) || found=1
  echo "$output"
  case "$output" in *" ERR "* | *" FTL "*) fail "gitleaks could not read the commits." ;; esac
  return $found
}

staged() {
  gitleaks --pre-commit --staged ||
    fail "A secret is about to be committed. If it is only an example, end its line with a comment that says gitleaks:allow. Replace a real one where it was issued."
}

# Claude Code's hook stops these lines too, but only in a session that has loaded it. The same pattern
# is in .claude/hooks/security_guard.py.
message() {
  local pattern='co-authored-by:.*(claude|anthropic)|generated (with|by|using) [[*_]*claude'
  pattern+='|claude-session:|claude\.ai/code/session|noreply@anthropic\.com'
  [ -f "$1" ] || fail "usage: guards.sh message <file with the commit message>"
  # `git commit -v` puts the diff below a scissors line. That is not part of the message.
  if LC_ALL=C sed '/^[^ ] -* >8 -*$/,$d' "$1" | LC_ALL=C grep -niE "$pattern"; then
    fail "The lines above name Claude as an author. Remove them from the commit message and commit again."
  fi
}

secrets() {
  local commits=HEAD
  [ "$(git rev-parse --is-shallow-repository)" = false ] ||
    fail "This checkout has only part of the history. Use fetch-depth: 0"
  if is_pull_request; then
    require_merge_commit
    commits='HEAD^1..HEAD^2'
  fi
  # --remerge-diff: git shows nothing for a merge otherwise, not even a key typed into a conflict.
  gitleaks --log-opts="--remerge-diff $commits" ||
    fail "A secret is in these commits. Replace it where it was issued: a new commit without it is not enough. For a harmless one, amend the commit with a gitleaks:allow comment on that line, or put the fingerprint above in .gitleaksignore."
}

workflows() {
  local failed=0
  if is_pull_request; then
    require_merge_commit
    if git diff --quiet 'HEAD^1' HEAD -- .github; then
      echo "Nothing changed in .github/"
      return
    fi
  fi
  fetch actionlint
  "$tool" || failed=1
  fetch zizmor
  # --no-config: a zizmor.yml outside .github/ could switch rules off, and nothing would run here.
  "$tool" --offline --no-config .github || failed=1
  # zizmor reports these only at a level that is too noisy for the rest.
  if grep -rnE 'docker://' .github --include='*.yml' --include='*.yaml' | grep -v '@sha256:'; then
    echo "The images above need a digest: docker://name@sha256:..."
    failed=1
  fi
  [ "$failed" = 0 ] || fail "Fix the problems above in .github/"
}

# A worm reported in December 2026 spreads by committing files that an agent, an editor or a git
# hook runs by itself. The last row can switch off the secret scan. The label says that a person read
# the changes. It is a reminder, not a lock: whoever can push here can also add the label.
reviewed() {
  local name paths=() files
  if ! is_pull_request; then return; fi
  require_merge_commit
  # In any folder and any letter case. The second form is for what is inside a folder.
  for name in .claude .github .vscode .cursor .gemini .codex .devcontainer .githooks .husky \
    .mcp.json CLAUDE.md CLAUDE.local.md AGENTS.md GEMINI.md .cursorrules .pre-commit-config.yaml \
    .gitleaks.toml .gitleaksignore .gitattributes; do
    paths+=(":(top,icase,glob)**/$name" ":(top,icase,glob)**/$name/**")
  done
  files=$(git diff --name-only --no-renames 'HEAD^1' HEAD -- "${paths[@]}") || fail "git diff failed."
  if [ -z "$files" ]; then
    echo "No such file changed"
    return
  fi
  echo "These files can run by themselves, on a developer's machine or in CI, or switch off a check:"
  echo "$files"
  [ "${REVIEWED:-}" = true ] ||
    fail "Read the changes to the files above, then add the label agent-config-reviewed to the pull request. CI starts again by itself."
}

case "${1:-}" in
  staged | secrets | workflows | reviewed) "$1" ;;
  message) message "${2:-}" ;;
  *) fail "usage: guards.sh staged|message|secrets|workflows|reviewed" ;;
esac
