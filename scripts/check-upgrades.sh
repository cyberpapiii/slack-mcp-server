#!/usr/bin/env bash
# Rehearse patch updates against a clean source snapshot. No deployment.
set -euo pipefail
cd "$(git rev-parse --show-toplevel)"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
mkdir "$work/src" "$work/home"
git archive HEAD -- go.mod go.sum Makefile cmd pkg scripts/protocol-check.py | tar -x -C "$work/src"
cd "$work/src"
cp go.mod "$work/go.mod"
cp go.sum "$work/go.sum"
export GOMODCACHE="$(go env GOMODCACHE)" GOCACHE="$(go env GOCACHE)"
export HOME="$work/home" GOWORK=off GOENV=off GOTOOLCHAIN=local GOAUTH=off
export GOPROXY=https://proxy.golang.org GOSUMDB=sum.golang.org
export GOPRIVATE='' GONOSUMDB='' GONOPROXY=none
go build -mod=readonly -o "$work/baseline" ./cmd/slack-mcp-server
go get -u=patch -t ./...
go mod tidy
go mod verify
make lint
make test
make test-protocol BASELINE="$work/baseline"
if cmp -s go.mod "$work/go.mod" && cmp -s go.sum "$work/go.sum"; then
  echo "No patch changes."
else
  echo "Candidate only. Review the module diff before adopting."
  diff -u "$work/go.mod" go.mod || test "$?" = 1
fi
