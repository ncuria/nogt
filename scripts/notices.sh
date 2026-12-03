#!/bin/sh
# Writes THIRD_PARTY_NOTICES.md: the Lucide icons the UI uses, Go itself, and the license files of
# every module built into nogt on any platform, taken from the module cache. check.sh fails when
# the file is out of date, so a dependency change can't ship without its notice.
#   scripts/notices.sh [out]     default: THIRD_PARTY_NOTICES.md
set -eu
cd "$(dirname "$0")/.."
out=${1:-THIRD_PARTY_NOTICES.md}
cache=$(go env GOMODCACHE)
mods=$(for os in darwin linux windows; do
  GOOS=$os go list -deps -f '{{if .Module}}{{if not .Module.Main}}{{.Module.Path}}@{{.Module.Version}}{{end}}{{end}}' .
done | sort -u)
{
  printf '# Third-party notices\n\n'
  printf 'nogt is MIT-licensed (LICENSE). It includes the software below, under these licenses.\n\n'
  cat scripts/notices-lucide.md
  printf '\n## Go\nnogt is built with Go (https://go.dev), whose runtime and standard library are in every binary:\n\n```\n'
  # The Go license, from golang.org/x/sys (the same text, by the Go Authors): not GOROOT/LICENSE,
  # which some installs (Homebrew's) leave out, and the file must come out the same everywhere.
  cat "$cache/golang.org/x/sys@$(go list -m -f '{{.Version}}' golang.org/x/sys)/LICENSE"
  printf '```\n'
  for m in $mods; do
    # The module cache writes an uppercase letter as ! and the letter in lowercase.
    dir="$cache/$(printf '%s' "$m" | LC_ALL=C sed 's/[A-Z]/!&/g' | LC_ALL=C tr '[:upper:]' '[:lower:]')"
    printf '\n## %s\n' "$m"
    for f in "$dir"/LICENSE* "$dir"/COPYING* "$dir"/NOTICE*; do
      [ -f "$f" ] || continue
      case "$(basename "$f")" in LICENSE-LOGO*) continue ;; esac   # a logo, not part of the binary
      printf '\n`%s`:\n\n````\n' "$(basename "$f")"   # four backticks: some license files hold ``` blocks
      cat "$f"
      printf '\n````\n'
    done
  done
} > "$out"
