#!/usr/bin/env bash
# Rehearse patch updates against a clean source snapshot. No deployment.
set -euo pipefail
if [[ ${1:-} != --isolated ]]; then
  exec env -i PATH="$PATH" HOME="$HOME" TMPDIR="${TMPDIR:-/tmp}" \
    GOMODCACHE="$(go env GOMODCACHE)" GOCACHE="$(go env GOCACHE)" bash "$0" --isolated
fi
cd "$(git rev-parse --show-toplevel)"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
mkdir "$work/src" "$work/home"
git archive HEAD -- go.mod go.sum Makefile cmd pkg scripts/protocol-check.py | tar -x -C "$work/src"
cd "$work/src"
cp go.mod "$work/go.mod"
cp go.sum "$work/go.sum"
export HOME="$work/home" GOWORK=off GOENV=off GOTOOLCHAIN=local GOAUTH=off
export GOPROXY=https://proxy.golang.org GOSUMDB=sum.golang.org
export GOPRIVATE='' GONOSUMDB='' GONOPROXY=none
go build -mod=readonly -o "$work/baseline" ./cmd/slack-mcp-server
# Resolve published module tags only. Skip pseudo-versions, forks and prereleases.
python3 - <<'PYTHON'
import json
import re
import subprocess

def go(*args):
    return subprocess.check_output(["go", *args], text=True)

manifest = json.loads(go("mod", "edit", "-json"))
replaced = {r["Old"]["Path"] for r in manifest.get("Replace") or []}
requests = []
for item in manifest["Require"]:
    module, current = item["Path"], item["Version"]
    if module in replaced or item.get("Indirect") or not re.fullmatch(r"v[0-9]+\.[0-9]+\.[0-9]+", current):
        continue
    series, patch = current.rsplit(".", 1)
    versions = json.loads(go("list", "-mod=readonly", "-m", "-versions", "-json", module))
    choices = [int(patch)]
    for version in versions.get("Versions", []):
        if re.fullmatch(re.escape(series) + r"\.[0-9]+", version):
            choices.append(int(version.split(".")[-1]))
    if max(choices) > int(patch):
        requests.append(f"-require={module}@{series}.{max(choices)}")
if requests:
    go("mod", "edit", *requests)
print("Direct patch upgrades:", len(requests))
PYTHON
go mod tidy
go mod verify
make NPM_VERSION=isolated lint
make NPM_VERSION=isolated test
make NPM_VERSION=isolated test-protocol BASELINE="$work/baseline"
if cmp -s go.mod "$work/go.mod" && cmp -s go.sum "$work/go.sum"; then
  echo "No patch changes."
else
  echo "Candidate only. Review the module diff before adopting."
  diff -u "$work/go.mod" go.mod || test "$?" = 1
fi
