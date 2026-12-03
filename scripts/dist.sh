#!/bin/sh
# Build every target nogt ships, plus a manifest the hub serves on /download and uses for updates.
#   scripts/dist.sh [version] [out-dir]     default out-dir: ~/.nogt/dist (what a hub serves)
set -eu
cd "$(dirname "$0")/.."
version=${1:-0.1.0-dev.$(date -u +%Y%m%d%H%M)}
out=${2:-$HOME/.nogt/dist}
case "$version" in *[!0-9A-Za-z.+-]* | "") echo "dist.sh: a version is letters, digits and . + - only: $version" >&2; exit 2 ;; esac
# "built" is the last commit's time, so the same commit builds the same manifest; SOURCE_DATE_EPOCH
# (the usual convention) overrides it, and without either it's now.
built=$(git log -1 --format=%ct 2>/dev/null || true)
built=${SOURCE_DATE_EPOCH:-${built:-$(date -u +%s)}}
built=$(date -u -r "$built" +%Y-%m-%dT%H:%M:%SZ 2>/dev/null || date -u -d "@$built" +%Y-%m-%dT%H:%M:%SZ)
mkdir -p "$out"
# Built in a fresh folder (removed whatever happens), then moved into place: the new builds
# first, then any stale one (a target that's since been dropped), and the manifest last. A
# running hub never shows "no builds"; a download in that moment fails its SHA-256 check
# instead of installing an unexpected build.
final=$out
tmp=$(mktemp -d "$final/.building.XXXXXX") # inside the destination: the moves below are renames on one disk
trap 'rm -rf "$tmp"' EXIT
trap 'exit 130' INT TERM # the EXIT trap still cleans up
out=$tmp
# cgo off everywhere: static binaries that run on any libc. No VCS stamp, so a checkout and a copy
# without .git build the same, given the same Go version and the same "built" time. (A release's
# image doesn't rely on that: it's given the release's own builds.)
for target in darwin/arm64 darwin/amd64 windows/amd64 windows/arm64 linux/amd64 linux/arm64; do
  os=${target%/*}; arch=${target#*/}
  name="nogt-$os-$arch"; [ "$os" = windows ] && name="$name.exe"
  CGO_ENABLED=0 GOOS=$os GOARCH=$arch go build -trimpath -buildvcs=false -ldflags "-s -w -X main.version=$version" -o "$out/$name.tmp" .
  mv "$out/$name.tmp" "$out/$name"
done
# manifest.json: {"version": ..., "files": {"<name>": {"sha256": ..., "size": ...}}}
{
  printf '{\n  "version": "%s",\n  "built": "%s",\n  "files": {\n' "$version" "$built"
  first=1
  for f in "$out"/nogt-*; do
    case "$f" in *.tmp) continue ;; esac
    n=$(basename "$f")
    if command -v sha256sum >/dev/null; then sum=$(sha256sum "$f" | cut -d' ' -f1); else sum=$(shasum -a 256 "$f" | cut -d' ' -f1); fi
    size=$(wc -c < "$f" | tr -d ' ')
    [ $first -eq 1 ] || printf ',\n'; first=0
    printf '    "%s": {"sha256": "%s", "size": %s}' "$n" "$sum" "$size"
  done
  printf '\n  }\n}\n'
} > "$out/manifest.json"
# SHA256SUMS: the same checksums in the usual form, for checking a download by hand (shasum -c).
(cd "$out" && for f in nogt-*; do
  if command -v sha256sum >/dev/null; then sha256sum "$f"; else shasum -a 256 "$f"; fi
done) > "$out/SHA256SUMS"
for f in "$out"/nogt-*; do mv "$f" "$final"/; done
for f in "$final"/nogt-*; do
  grep -q "\"$(basename "$f")\"" "$out/manifest.json" || rm -f "$f"
done
mv "$out/SHA256SUMS" "$out/manifest.json" "$final"/
out=$final
echo "nogt $version -> $out"; ls -l "$out" | awk 'NR>1 && $NF ~ /nogt|manifest/ {print "  ", $5, $NF}'
