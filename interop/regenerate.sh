#!/usr/bin/env bash
#
# Regenerates testdata/c_transcript.txt.gz, the golden wire transcript, from
# the C reliable library pinned at the commit below. TestWireCompatibility
# verifies on every test run that the Go port reproduces it byte for byte.
#
# usage: interop/regenerate.sh [output.gz]

set -euo pipefail

# Bumped 2026-12-24 from e4e7092 (1.4.5) to the C 1.4.7 release, per the rule in
# CLAUDE.md: when C cuts a release, bump the pin and regenerate. This changes what
# a green TestWireCompatibility MEANS, not what it checks: the check now proves
# compatibility with the current C release rather than with one release behind.
# A pin has no staleness signal of its own.
RELIABLE_C_COMMIT=3955f34ca8ea2c54b84b6dc1723ee829c9b27d16 # reliable v1.4.7 tag

here="$(cd "$(dirname "$0")" && pwd)"
out="${1:-$here/../testdata/c_transcript.txt.gz}"

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

git clone --quiet https://github.com/mas-bandwidth/reliable "$tmp/reliable"
git -C "$tmp/reliable" checkout --quiet "$RELIABLE_C_COMMIT"

cc -O2 -I"$tmp/reliable" -o "$tmp/transcript" "$here/transcript.c" "$tmp/reliable/reliable.c" -lm

mkdir -p "$(dirname "$out")"
"$tmp/transcript" | gzip -n -9 > "$out"

echo "wrote $out (C reliable @ $RELIABLE_C_COMMIT)"
