# cbuild v1 implementation and test report

## Release

- Historical frontend: `zot.hafs.in/cbuild:1-alpine` (Linux/amd64)
- Verified OCI index digest: `sha256:50e86a0784cfd216536d31d1e4d56fa1d32f2b531c94d9f8b572fd81d6e26aef`
- The published frontend and Sonarr validation below are historical.

```sh
docker buildx build --platform linux/amd64 \
  --builder default \
  --build-arg BUILDKIT_SYNTAX=localhost/cbuild-adguard:dev \
  --load \
  -t adguardhome:local -f example/adguardhome/image.yaml .
```

The AdGuard Home command and runtime smoke check passed. First build the current
local frontend as shown in [README.md](README.md). These
commands expect the Docker-driver `default` builder; containerized or remote
builders need an accessible registry frontend. The explicit `BUILDKIT_SYNTAX`
override avoids selecting the older published image, which does not support
stage imports. Historical Sonarr validation is recorded below.

## What shipped

`cbuild` translates the DHI-inspired YAML into native BuildKit LLB. It assembles a minimal APK-based runtime, verifies pinned Git commits, shares identical source checkouts across independent build stages, and applies OCI runtime configuration and file ownership. See [README.md](README.md) for the schema and both frontend invocation methods.

- Ordinary steps retain the previous build filesystem and use normal BuildKit caching.
- Selective steps run with projected file contents, names-only glob manifests, selected variables or build arguments, and optional exact installed APK toolchains. Only declared outputs are copied back to the current stage. Download mounts accelerate builds but are not required to carry results forward.
- Selected APK toolchains use the installed stage files, not a second install against possibly changed indexes. If package hooks or changed BusyBox applets prevent an exact projection, omit `cache-key.packages` to use the full stage toolchain while retaining the other selectors.

## Validation

| Check | Result |
| --- | --- |
| Go tests, vet, and dependency verification | Passed. Unit tests cover selector defaults, resolution, path and mount validation, and invalid APK selectors. |
| Frontend packaging | amd64 build passed; arm64 was rejected explicitly. |
| Published frontend (historical) | Both `# syntax=` and direct `buildctl --frontend gateway.v0` worked against the final Zot tag. |
| [Cache matrix](test/integration/cache-matrix.sh) | Warm builds and unrelated variable/content changes hit; changed selected file, variable, script, or glob match set missed. Exported artifacts were still applied to the current stage. |
| Names-only globs and isolation | Empty matches yielded an empty manifest; a projected symlink did not import its unselected target. The public Alpine smoke image ran as UID 65532. |
| APK selection | Node.js 26.13.1 hit on repeat; selecting 26.14.0 caused a miss and exported the new version. Adding an unrelated package reused the isolated result. Unsupported hook and applet changes failed explicitly. |
| Cross-builder result cache | A disposable registry export in `mode=max` imported on a builder with 0 B of existing cache and empty cache mounts. The isolated step hit while a later step saw the changed unrelated input. This test caught and verified the fix for forwarding `--cache-from` into the gateway solve. |
| Sonarr (historical) | The checked-in definition built locally and `/ping` returned `{"status":"OK"}`. The same definition built through the final Zot syntax directive. |
| AdGuard Home | The documented Docker-driver Buildx command built and loaded `adguardhome:local`. `--version` reported `v0.0.0-dev.0+0e322f150297`. With two fresh named volumes, the container served AdGuard HTML at `/install.html` on loopback-only host port 32769; both volumes were writable, and the binary and CA were present. No separate `/app/build` UI assets were in the runtime image. No DNS ports were published; DNS behavior and registry publishing were not tested. |

## Limits and rollout

- Historically, Sonarr’s full .NET toolchain was intentional: restore with the exact SDK subset timed out. The backend used selective file caching; Yarn used an exact package subset. Offline publish consumed the retained restore outputs.
- Network responses and mutable APK indexes do not automatically invalidate BuildKit results. Use pinned source and dependencies, or set `CBUILD_APK_REFRESH` when intentionally refreshing indexes.
- The sibling `images` repository was not inspected or changed. Start with one image: use separate `mode=max` registry cache refs per image in CI, project dependency manifests for restore steps, and persist restore outputs rather than relying on download mounts. Share pinned source inputs across independent stages.
