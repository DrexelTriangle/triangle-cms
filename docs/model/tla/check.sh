#!/usr/bin/env bash
# Run TLC on every cfg/*.cfg (or those whose name contains $1) and compare the
# result with its "EXPECT:" line. With an argument, also print the trace.
set -euo pipefail
cd "$(dirname "$0")"
version=1.7.4
sha=936a262061c914694dfd669a543be24573c45d5aa0ff20a8b96b23d01e050e88
jar=${TLA2TOOLS:-${XDG_CACHE_HOME:-$HOME/.cache}/tla/tla2tools.jar}
if [[ ! -f $jar ]]; then
  mkdir -p "$(dirname "$jar")"
  curl -fsSL -o "$jar" "https://github.com/tlaplus/tlaplus/releases/download/v$version/tla2tools.jar"
fi
echo "$sha  $jar" | sha256sum -c --quiet
tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT

# One config, in its own directory (TLC unpacks modules into java.io.tmpdir).
run() {
  local cfg=$1 name spec want got rc states mark=ok dir
  name=$(basename "$cfg" .cfg); spec=${name%%.*}; dir=$tmp/$name
  mkdir "$dir"
  want=$(sed -n '1s/^\\\* EXPECT: //p' "$cfg")
  java -XX:+UseParallelGC -Xmx1g -Djava.io.tmpdir="$dir" -cp "$jar" tlc2.TLC -workers 2 \
    -metadir "$dir/states" -config "$cfg" "$spec.tla" >"$dir/out" 2>&1 && rc=0 || rc=$?
  case $rc in
    0) got=pass ;;
    12) got="violates $(sed -nE 's/^Error: Invariant (\w+) is violated.*/\1/p' "$dir/out")" ;;
    # TLC does not name the property here, so these configs check just one.
    13) got="violates $(sed -n 's/^PROPERTY //p' "$cfg")" ;;
    *) got="TLC error (exit $rc)" ;;
  esac
  states=$(sed -nE 's/.* ([0-9,]+) distinct states found.*/\1/p' "$dir/out" | tail -1)
  [[ $got == "$want" ]] || mark=FAIL
  {
    printf '%-4s %-40s %-34s %s states\n' "$mark" "$name" "$got" "${states:-?}"
    if [[ $rc != 0 && $rc != 12 && $rc != 13 ]]; then tail -25 "$dir/out"
    elif [[ $mark == FAIL || $trace == 1 ]]; then sed -n '/^Error/,$p' "$dir/out"; fi
  } >"$dir/report"
}

trace=0; [[ -n ${1:-} ]] && trace=1
# Each TLC uses 2 workers.
jobs=$(( $(nproc) / 2 )); (( jobs < 1 )) && jobs=1; (( jobs > 6 )) && jobs=6
configs=(cfg/*"${1:-}"*.cfg)
[[ -f ${configs[0]} ]] || { echo "no config matches '${1:-}'"; exit 1; }
for cfg in "${configs[@]}"; do
  while (( $(jobs -rp | wc -l) >= jobs )); do wait -n || true; done
  run "$cfg" &
done
wait
cat "$tmp"/*/report
ok=$(cat "$tmp"/*/report | grep -c '^ok ' || true)
echo "${#configs[@]} checked, $(( ${#configs[@]} - ok )) unexpected"
(( ok == ${#configs[@]} ))
