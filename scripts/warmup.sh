#!/usr/bin/env bash
# Mirror everything a gclient checkout needs, for every target OS, through the
# mirror worker. Run it in the sync zone (internet, git and gclient available),
# next to the worker:
#
#   export CIPD_MIRROR_WORKER_TOKEN=...
#   scripts/warmup.sh ~/webrtc -worker-url https://worker:8100 -dry-run
#   scripts/warmup.sh ~/webrtc -worker-url https://worker:8100
#
# The first argument is the directory that holds .gclient, and everything after
# it goes to cipd-meta-warmup. The steps:
#   1. gclient flatten                       (skipped if FLAT points at a file)
#   2. scripts/deps2list.py, once per profile below, lists are merged
#   3. cipd-meta-warmup sends the lists to the worker
#
# Environment:
#   PROFILES   rows of the profile table to use, default all of them, e.g.
#              "linux android" (see profile_table below)
#   EXTRA_SET  more variables for every profile, e.g. "checkout_nacl=false"
#   FLAT       use this flattened DEPS instead of running gclient flatten
#   WORKDIR    where the lists are kept (default: a new temporary directory)
#   WARMUP     the warm-up command, default "cipd-meta-warmup"; for example
#              "go run ./cmd/cipd-meta-warmup"
set -euo pipefail

if [ $# -lt 1 ]; then
  sed -n '2,/^set -euo/p' "$0" | sed '$d' | sed 's/^# \{0,1\}//' >&2
  exit 2
fi
checkout=$1
shift

here=$(cd "$(dirname "$0")" && pwd)
WORKDIR=${WORKDIR:-$(mktemp -d)}
mkdir -p "$WORKDIR"
read -r -a warmup_cmd <<<"${WARMUP:-cipd-meta-warmup}"

# name | CIPD platform | host_os | host_cpu | OSes that gclient checks out.
# The host OS is always checked out too: building for Android happens on
# Linux, building for iOS on a Mac. The "-all" profiles check out every OS from
# one host, which is what a `gclient sync` with target_os set to all of them
# does, and they bring in what is fetched only for a cross build, for example
# the Linux clang runtime on a Mac. Edit this table if your hosts differ, or
# use PROFILES to pick rows.
profile_table() {
  cat <<'TABLE'
linux       linux-amd64    linux x64   linux
android     linux-amd64    linux x64   linux android
ios         mac-arm64      mac   arm64 mac ios
ios-x64     mac-amd64      mac   x64   mac ios
mac         mac-arm64      mac   arm64 mac
mac-x64     mac-amd64      mac   x64   mac
win         windows-amd64  win   x64   win
linux-all   linux-amd64    linux x64   linux android ios mac win
mac-all     mac-arm64      mac   arm64 linux android ios mac win
mac-x64-all mac-amd64      mac   x64   linux android ios mac win
win-all     windows-amd64  win   x64   linux android ios mac win
TABLE
}

flat=${FLAT:-}
if [ -z "$flat" ]; then
  flat=$WORKDIR/flat.deps
  echo "gclient flatten in $checkout" >&2
  (cd "$checkout" && gclient flatten) >"$flat"
fi

want=${PROFILES:-}
: >"$WORKDIR/cipd.all"
: >"$WORKDIR/gcs.all"
while read -r name platforms host_os host_cpu checked_out; do
  if [ -n "$want" ]; then
    case " $want " in *" $name "*) ;; *) continue ;; esac
  fi

  args=()
  IFS=, read -r -a plat <<<"$platforms"
  for p in "${plat[@]}"; do args+=(--platform "$p"); done
  args+=(--set "host_os=$host_os" --set "host_cpu=$host_cpu")
  for os in linux android ios mac win; do
    value=false
    for c in $checked_out; do [ "$c" = "$os" ] && value=true; done
    args+=(--set "checkout_$os=$value")
  done
  for kv in ${EXTRA_SET:-}; do args+=(--set "$kv"); done

  echo "profile $name" >&2
  if ! python3 "$here/deps2list.py" "$flat" "${args[@]}" \
      --gcs-out "$WORKDIR/gcs.$name" >"$WORKDIR/cipd.$name"; then
    echo "deps2list.py failed for profile $name; a variable that the conditions" >&2
    echo "use may be missing: pass it with EXTRA_SET=\"name=value\"" >&2
    exit 1
  fi
  cat "$WORKDIR/cipd.$name" >>"$WORKDIR/cipd.all"
  cat "$WORKDIR/gcs.$name" >>"$WORKDIR/gcs.all"
done < <(profile_table)

sort -u "$WORKDIR/cipd.all" >"$WORKDIR/packages.txt"
sort -u "$WORKDIR/gcs.all" >"$WORKDIR/gcs-objects.txt"
echo "$(wc -l <"$WORKDIR/packages.txt" | tr -d ' ') packages and $(wc -l <"$WORKDIR/gcs-objects.txt" | tr -d ' ') gcs objects in $WORKDIR" >&2

flags=()
[ -s "$WORKDIR/packages.txt" ] && flags+=(-cipd-list "$WORKDIR/packages.txt")
[ -s "$WORKDIR/gcs-objects.txt" ] && flags+=(-gcs-list "$WORKDIR/gcs-objects.txt")
if [ ${#flags[@]} -eq 0 ]; then
  echo "nothing to mirror: the DEPS file has no cipd or gcs dependencies for these profiles" >&2
  exit 1
fi
exec "${warmup_cmd[@]}" "${flags[@]}" -report "$WORKDIR/report.json" "$@"
