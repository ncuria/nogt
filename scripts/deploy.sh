#!/bin/sh
# Build every platform, put the builds on the hub, and update every machine that's behind.
#   scripts/deploy.sh [version]          default version: 0.1.0-dev.<UTC timestamp>
#
# Settings, from the environment or ~/.nogt/deploy.env (a shell file, kept out of the repo):
#   NOGT_DEPLOY_HUB    the hub's URL, e.g. https://nogt.example.net                    (required)
#   NOGT_DEPLOY_DIST   where the hub's builds live, as an scp target, e.g. server:/srv/nogt/dist
#                      (leave unset when the hub is this machine: dist.sh already wrote ~/.nogt/dist)
#   NOGT_DEPLOY_TOKEN  the hub's web token (default: ~/.nogt/web-token)
#   NOGT_DEPLOY_PIN    the hub's pin (the "pin" in its ~/.nogt/hub.json), when the hub uses its own
#                      key rather than a real certificate: curl then checks the hub by that instead
#
# The hub updates itself last, once the others are done. A hub that runs from a container image
# is skipped: update it by pulling or building a new image.
set -eu
cd "$(dirname "$0")/.."
[ -f "$HOME/.nogt/deploy.env" ] && . "$HOME/.nogt/deploy.env"
: "${NOGT_DEPLOY_HUB:?set NOGT_DEPLOY_HUB (e.g. in ~/.nogt/deploy.env)}"
hub=${NOGT_DEPLOY_HUB%/}
version=${1:-0.1.0-dev.$(date -u +%Y%m%d%H%M)}
dist=$HOME/.nogt/dist

scripts/dist.sh "$version" "$dist"
if [ -n "${NOGT_DEPLOY_DIST:-}" ]; then
  # Copied in under other names, then renamed into place over ssh: builds first, the manifest last,
  # so the hub never offers a build that isn't there yet, nor serves one half-copied.
  host=${NOGT_DEPLOY_DIST%%:*} dir=${NOGT_DEPLOY_DIST#*:}
  echo "copying builds to $NOGT_DEPLOY_DIST"
  ssh "$host" "mkdir -p '$dir/.incoming'"
  scp -q "$dist"/nogt-* "$dist"/manifest.json "$host:$dir/.incoming/"
  ssh "$host" "cd '$dir' && for f in .incoming/nogt-*; do mv \"\$f\" .; done && mv .incoming/manifest.json . && rmdir .incoming"
fi

token=${NOGT_DEPLOY_TOKEN:-$(cat "$HOME/.nogt/web-token")}
echo "updating machines through $hub"
# The token goes in on stdin (-H @-), never on the command line, where `ps` would show it.
pinned=""
if [ -n "${NOGT_DEPLOY_PIN:-}" ]; then # base64url, as nogt writes it, to the base64 curl wants
  b64=$(printf '%s' "$NOGT_DEPLOY_PIN" | tr '_-' '/+')
  while [ $((${#b64} % 4)) -ne 0 ]; do b64="$b64="; done
  pinned="--insecure --pinnedpubkey sha256//$b64" # no CA can vouch for the hub's own key; the pin does
fi
# shellcheck disable=SC2086 # $pinned is two flags, or nothing
printf 'Cookie: nogt=%s\n' "$token" | curl -fsS $pinned -X POST -H 'Content-Type: application/json' -H @- --data '{}' "$hub/api/machines/update-all"
echo
echo "follow along at $hub/machines"
