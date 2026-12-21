#!/bin/sh
set -eu

frontend=${BUILDKIT_SYNTAX:-localhost/cbuild-release:validation}
root=$(CDPATH= cd -- "$(dirname -- "$0")/../.." && pwd)
template="$root/test/integration/cache-matrix.yaml"
tmp=$(mktemp -d)
tag="localhost/cbuild-cache-matrix:$$"
nonce="cbuild-integration-isolated-$$"
trap 'docker image rm "$tag" >/dev/null 2>&1 || :; rm -rf "$tmp"' EXIT HUP INT TERM

# render [sed-expr...] writes the template with a fresh nonce, then applies each
# expression in order. Every expression must change the file.
render() {
  sed "s/primed-cache-matrix-v1/$nonce/" "$template" >"$tmp/base.yaml"
  cp "$tmp/base.yaml" "$tmp/image.yaml"
  for expr in "$@"; do
    sed -i "$expr" "$tmp/image.yaml"
  done
  if [ "$#" -gt 0 ] && cmp -s "$tmp/base.yaml" "$tmp/image.yaml"; then
    echo "mutation matched nothing: $*" >&2
    exit 1
  fi
}

run_build() {
  docker buildx build --load --platform linux/amd64 --progress=plain \
    --build-arg "BUILDKIT_SYNTAX=$frontend" \
    -f "$tmp/image.yaml" -t "$tag" "$tmp" >"$tmp/log" 2>&1
}
build() {
  run_build || { cat "$tmp/log"; exit 1; }
}

# BuildKit runs each step under xtrace, so a step executed in this build shows
# its marker line. A cached step leaves no marker.
executed() {
  grep -Fq "+ : $nonce-$1" "$tmp/log"
}
assert_hit() {
  if executed "$1"; then
    echo "expected $1 step cache hit" >&2
    cat "$tmp/log" >&2
    exit 1
  fi
}
assert_miss() {
  if ! executed "$1"; then
    echo "expected $1 step cache miss" >&2
    cat "$tmp/log" >&2
    exit 1
  fi
}
assert_result() {
  actual=$(docker run --rm "$tag")
  [ "$actual" = "$1" ] || {
    echo "expected image result '$1', got '$actual'" >&2
    exit 1
  }
}
# files.txt is the consumer's listing of /app after the copies, from the image.
assert_listed() {
  docker run --rm "$tag" 'cat /files.txt' | grep -qx "$1" || {
    echo "expected copied file '$1' in consumer tree" >&2
    exit 1
  }
}
assert_unlisted() {
  if docker run --rm "$tag" 'cat /files.txt' | grep -qx "$1"; then
    echo "unexpected file '$1' in consumer tree" >&2
    exit 1
  fi
}

# Cold build executes every step once.
render
build
assert_miss producer
assert_miss install
assert_miss build
assert_result kept:input
assert_listed extra.txt
assert_unlisted ignored.txt

# Warm rebuild reuses every step.
build
assert_hit producer
assert_hit install
assert_hit build
assert_result kept:input

# Top-level vars are not forwarded to builds, so changing one changes nothing.
render 's/OTHER: first/OTHER: second/'
build
assert_hit producer
assert_hit install
assert_hit build
assert_result kept:input

# Excluded file edits rerun the producer, but the merged consumer tree is unchanged.
render 's/IGNORED: ignored-v1/IGNORED: ignored-v2/'
build
assert_miss producer
assert_hit install
assert_hit build
assert_result kept:input
assert_unlisted ignored.txt

# A renamed matched file changes the copied tree, so only the dependent build reruns.
render 's/EXTRA_NAME: extra.txt/EXTRA_NAME: other.txt/'
build
assert_miss producer
assert_hit install
assert_miss build
assert_result kept:input
assert_listed other.txt
assert_unlisted extra.txt

# Changing the build script misses only the build step.
render 's/-build$/-build-2/'
build
assert_hit producer
assert_hit install
assert_miss build
assert_result kept:input

# Changing an explicit step environment value misses only that step.
render 's/SELECTED: kept/SELECTED: changed/'
build
assert_hit producer
assert_hit install
assert_miss build
assert_result changed:input

# Changing a manifest misses the install and everything after it.
render 's/KEY: input/KEY: changed/'
build
assert_miss producer
assert_miss install
assert_miss build
assert_result kept:changed

# IncludePatterns only filters entries and does not require a match, so a missing
# manifest copies successfully. The producer no longer writes tree/manifest.txt
# anywhere, so install runs, fails reading manifest.txt, and build never runs.
render 's|tree/manifest.txt|tree/manifest.skip|g'
if grep -Fq 'tree/manifest.txt' "$tmp/image.yaml"; then
  echo "producer still references tree/manifest.txt" >&2
  exit 1
fi
if run_build; then
  echo "expected build with missing manifest to fail" >&2
  exit 1
fi
executed install || {
  echo "expected install step to run" >&2
  cat "$tmp/log" >&2
  exit 1
}
grep -Eq 'cat: .*manifest\.txt.*No such file' "$tmp/log" || {
  echo "expected install to fail reading manifest.txt" >&2
  cat "$tmp/log" >&2
  exit 1
}
if executed build; then
  echo "expected build step to be skipped after failed install" >&2
  cat "$tmp/log" >&2
  exit 1
fi

echo "cache matrix passed"
