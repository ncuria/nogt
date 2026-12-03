#!/bin/sh
# What CI runs: formatting, up-to-date license notices, vet for every platform, tests with the
# race detector, staticcheck for every platform when it's installed, and a compile-only check of
# the Windows test binaries (the Windows code can't run on a Mac).
set -eu
cd "$(dirname "$0")/.."
bad=$(gofmt -l .)
[ -z "$bad" ] || { echo "gofmt needed:"; echo "$bad"; exit 1; }
notices=$(mktemp)
scripts/notices.sh "$notices"
cmp -s "$notices" THIRD_PARTY_NOTICES.md || { rm -f "$notices"; echo "THIRD_PARTY_NOTICES.md is out of date: run scripts/notices.sh"; exit 1; }
rm -f "$notices"
for os in darwin linux windows; do GOOS=$os go vet ./...; done
go test -race -count=1 ./...
skipped=""
if command -v staticcheck >/dev/null || [ -x "$(go env GOPATH)/bin/staticcheck" ]; then
  sc=$(command -v staticcheck || echo "$(go env GOPATH)/bin/staticcheck")
  for os in darwin linux windows; do GOOS=$os "$sc" ./...; done
else
  skipped=" (except staticcheck, which isn't installed: go install honnef.co/go/tools/cmd/staticcheck@2026.2.2, the version CI uses)"
fi
for p in $(go list ./...); do GOOS=windows go test -c -o /dev/null "$p" >/dev/null; done
echo "all checks passed$skipped"
