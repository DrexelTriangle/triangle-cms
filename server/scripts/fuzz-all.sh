#!/usr/bin/env bash
# Runs every native Go fuzz target (func FuzzXxx in a *_test.go) for
# FUZZTIME each, one at a time, since `go test -fuzz` takes one target per
# package per run. Targets are discovered, so a new FuzzXxx is picked up
# without editing this script.
#
#   scripts/fuzz-all.sh            # 20s per target
#   FUZZTIME=60s scripts/fuzz-all.sh
#
# A failure leaves the crashing input in that package's testdata/fuzz/FuzzXxx/
# and exits non-zero once every target has run.
set -euo pipefail

cd "$(dirname "$0")/.."
fuzztime="${FUZZTIME:-20s}"

# `go test -list` prints matching names and then "ok  <pkg> ..." per package.
targets="$(go test -list '^Fuzz' ./... | awk '
	/^Fuzz/ { names = names " " $1; next }
	/^ok[ \t]/ { if (names != "") { n = split(names, a, " "); for (i = 1; i <= n; i++) print $2, a[i] } names = "" }
')"

if [ -z "$targets" ]; then
	echo "no fuzz targets found" >&2
	exit 1
fi

failed=()
while read -r pkg name; do
	echo "::group::$pkg $name ($fuzztime)"
	if ! go test "$pkg" -run '^$' -fuzz "^${name}\$" -fuzztime "$fuzztime"; then
		failed+=("$pkg $name")
	fi
	echo "::endgroup::"
done <<<"$targets"

if [ "${#failed[@]}" -gt 0 ]; then
	printf 'fuzz target failed: %s\n' "${failed[@]}" >&2
	exit 1
fi
