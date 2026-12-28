#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

fail() {
  echo "❌ release-check: $*" >&2
  exit 1
}

[ -f VERSION ] || fail "missing VERSION file"
VER="$(tr -d '[:space:]' < VERSION)"
[[ "$VER" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] || fail "VERSION '$VER' is not strict SemVer (X.Y.Z)"

[ -f LICENSE ] || fail "missing LICENSE file"
[ -f CHANGELOG.md ] || fail "missing CHANGELOG.md"
grep -q "\[$VER\]" CHANGELOG.md || fail "CHANGELOG.md missing heading for [$VER]"
[ -f .github/workflows/ci.yml ] || fail "missing .github/workflows/ci.yml"
[ ! -f BRIEF.md ] || fail "internal BRIEF.md should be archived under docs/research/, not repo root"

# Ensure no real credentials or file:/// links leaked into tracked docs/examples
if grep -rn "file:///" docs/ README.md CONTEXT.md AGENTS.md CHANGELOG.md 2>/dev/null; then
  fail "found file:/// links in documentation"
fi
if grep -rnE "ghp_[A-Za-z0-9]{20,}|sk-[A-Za-z0-9_-]{24,}|AKIA[0-9A-Z]{16}" README.md nightwatch.example.toml docs/ 2>/dev/null; then
  fail "possible real credential pattern found in docs/examples"
fi

# Verify binary reports matching SemVer
make build >/dev/null
BIN_VER="$(./bin/nightwatch --version | tr -d '\r\n')"
echo "$BIN_VER" | grep -q "v$VER" || fail "binary --version '$BIN_VER' does not match VERSION 'v$VER'"

echo "✅ release-check passed (version=v$VER, license=MIT, ci=present, hygiene=clean)"
