#!/bin/sh
set -eu

frontend=${BUILDKIT_SYNTAX:-localhost/cbuild-release:validation}
root=$(CDPATH= cd -- "$(dirname -- "$0")/../.." && pwd)
tmp=$(mktemp -d)
tag="localhost/cbuild-cache-matrix:$$"
nonce="cbuild-integration-isolated-$$"
trap 'docker image rm "$tag" >/dev/null 2>&1 || :; rm -rf "$tmp"' EXIT HUP INT TERM
cp "$root/test/integration/cache-matrix.yaml" "$tmp/image.yaml"
sed -i "s/primed-cache-matrix-v1/$nonce/" "$tmp/image.yaml"

build() {
  docker buildx build --load --platform linux/amd64 --progress=plain \
    --build-arg "BUILDKIT_SYNTAX=$frontend" \
    -f "$tmp/image.yaml" -t "$tag" "$tmp" >"$tmp/log" 2>&1 ||
    { cat "$tmp/log"; exit 1; }
}
assert_hit() {
  if grep -Fq "+ : $nonce" "$tmp/log"; then
    echo "expected isolated-step cache hit" >&2
    cat "$tmp/log" >&2
    exit 1
  fi
}
assert_miss() {
  if ! grep -Fq "+ : $nonce" "$tmp/log"; then
    echo "expected isolated-step cache miss" >&2
    cat "$tmp/log" >&2
    exit 1
  fi
}
assert_result() {
  expected=$1
  actual=$(docker run --rm "$tag")
  [ "$actual" = "$expected" ] || {
    echo "expected image result '$expected', got '$actual'" >&2
    exit 1
  }
}
assert_hit() {
  if ! grep -Fq ' CACHED' "$tmp/log"; then
    echo "expected BuildKit cache hit" >&2
    cat "$tmp/log" >&2
    exit 1
  fi
}
# Cold build, then warm hit.
build
assert_miss
assert_result kept:input
build
assert_hit
assert_result kept:input

# Unselected vars do not affect the key.
sed -i 's/OTHER: first/OTHER: second/' "$tmp/image.yaml"
build
assert_hit
assert_result kept:input

# Changing the isolated script itself misses.
sed -i 's/: changed-script/: changed-script-2/' "$tmp/image.yaml"
build
assert_miss
assert_result kept:input
sed -i 's/: changed-script-2/: changed-script/' "$tmp/image.yaml"

# Changing a matched filename does affect the names-only manifest.
sed -i 's/EXTRA_NAME: extra.txt/EXTRA_NAME: other.txt/' "$tmp/image.yaml"
build
assert_miss
assert_result kept:input

# Selected file and var changes independently miss.
sed -i 's/KEY: input/KEY: changed/' "$tmp/image.yaml"
build
assert_miss
assert_result kept:changed
sed -i 's/KEY: changed/KEY: input/; s/SELECTED: kept/SELECTED: changed/' "$tmp/image.yaml"
build
assert_miss
assert_result changed:input
echo "cache matrix passed"
