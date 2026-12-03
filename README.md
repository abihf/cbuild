# cbuild

cbuild is an experimental BuildKit gateway frontend for declarative Alpine
images. The AdGuard Home file is a workload example, not a claim of complete
Docker Hardened Images compatibility.

## OpenCode skill

The portable [cbuild skill](skills/cbuild/SKILL.md) describes how to work with
this frontend. To install it for the current user, copy it to
`${XDG_CONFIG_HOME:-$HOME/.config}/opencode/skills/cbuild/SKILL.md`.

## Build and use the frontend

Build the frontend locally first. Stage imports require a frontend containing
the current implementation; this does not overwrite or publish the existing
`zot.hafs.in/cbuild:1-alpine` tag:

```sh
docker buildx build --platform linux/amd64 \
  --builder default \
  --load -t localhost/cbuild-adguard:dev .
```

Build the workload locally with that frontend selected explicitly:

```sh
docker buildx build --platform linux/amd64 \
  --builder default \
  --build-arg BUILDKIT_SYNTAX=localhost/cbuild-adguard:dev \
  -f example/adguardhome/image.yaml \
  --load -t adguardhome:local .
```

These local commands expect Buildx's Docker-driver `default` builder. For
containerized or remote builders, publish the current frontend under a new
registry tag and use that reachable tag; a local image is not enough.

Run the image with persistent AdGuard Home configuration and working
directories. First-time setup requires root inside the container, matching the
upstream image behavior; this does not require privileged mode or host devices.
Named volumes avoid host bind-directory ownership issues. Only the setup UI is
published, on loopback:

```sh
docker run -d --name adguardhome \
  -p 127.0.0.1:3000:3000 \
  -v adguard-work:/opt/adguardhome/work \
  -v adguard-conf:/opt/adguardhome/conf \
  adguardhome:local
```

No DNS ports are published by default. Configure DNS exposure deliberately
after setup, according to your network and firewall requirements.

The example workload is `example/adguardhome/image.yaml`. Its Git revision and
checksum are pinned; use declared `vars`/build arguments to select a different
declared revision or build metadata.
The image targets x86-64-v3 (Linux/amd64); run it only on compatible CPUs.

For a standalone BuildKit client, publish the current frontend under a new
registry tag accessible to `buildkitd` (do not use an older tag without stage
import support), then select it directly:

```sh
buildctl build \
  --frontend gateway.v0 \
  --opt source=<current-registry-reachable-frontend-tag> \
  --opt filename=example/adguardhome/image.yaml \
  --local context=. \
  --local dockerfile=. \
  --output type=oci,dest=adguardhome.oci.tar
```

## Cache and repeatability

For CI, export and import a registry result cache with `mode=max` so intermediate
step results (including expensive restores) survive ephemeral builders. Cache
mounts are only accelerators: a newly created builder may have empty mounts and
must still build using imported result cache and durable step outputs. Keep
required artifacts in declared outputs, never solely in a cache mount.

Steps that fetch dependencies need `network: true`. Prefer pinned sources and
lockfiles, and use frozen/immutable install modes. Network responses are not
automatically cache inputs, so a cached step does not refresh merely because an
upstream server changed. APK repositories are mutable too: pin packages or use
repository snapshots when available. To deliberately refresh APK inputs from
moving repositories, advance the separately named `CBUILD_APK_REFRESH` input,
for example with `--build-arg CBUILD_APK_REFRESH="$(date +%s)"`; this is separate
from build metadata and source revision inputs.

Selective cache-key steps should project only inputs that affect that operation.
They require an explicit non-root `work-dir`; cache mounts must not overlap that
work directory or any declared output source. Names-only glob matches are
available as a sorted, stage-root-relative, NUL-delimited manifest at
`/__cbuild_globs/manifest`. Relative names-only patterns start at `work-dir`;
absolute patterns start at the stage root. The walk does not follow symlinks,
but a matching symlink contributes its own name. A nonempty glob declaration
always creates the manifest; if nothing matches, it is present but empty. The
`**` pattern matches zero or more path components. In names-only patterns, `?`
matches one byte and bracket character classes are rejected.

`cache-key.files` patterns are relative to `work-dir`. BuildKit copies matching
entries without following symlinks: a selected symlink itself is projected,
not its target. The target is visible to the step only if it is already in the
selected toolchain or is separately projected as a selected file in the work
directory. A pattern with no matches selects no files; it does not add
unrelated files to the projection.
For .NET restore, include the solution, all relevant project files, imported
props/targets, SDK selection and NuGet configuration; retain restore-generated
assets and the `NUGET_PACKAGES` directory as outputs for later offline-capable
build steps. Package projection is opt-in and may be omitted when a toolchain's
package-manager behavior is unsupported. Put only NuGet's HTTP download cache
on a cache mount. For Yarn, include the manifest, lockfile and Yarn
configuration, use frozen install, and retain `node_modules` as an output
rather than relying on the Yarn download cache.
Use separate restore and compile steps so source-only edits can avoid repeating
dependency resolution. Keep toolchain package selections and effective build
variables explicit; narrow `vars` selections when unrelated metadata should not
invalidate a step.

## Read-only build imports

A step can mount a file or directory from another named build. In this
example, `generate` creates a file and `package` explicitly copies it into
the final image:

```yaml
name: Import example
image: example/import-demo
contents:
  builds:
    - name: generate
      pipeline:
        - name: generate message
          runs: printf 'hello\n' > /message.txt
    - name: package
      pipeline:
        - name: package message
          imports:
            - from: generate
              source: /message.txt
              target: /input/message.txt
          runs: cp /input/message.txt /message.txt
      outputs:
        - source: /message.txt
          target: /message.txt
```

`from` names the producer build. `source` is a path in its final build
filesystem; it does not need to be listed in the producer's `outputs`.
`target` is the mount path in the consuming step. Both paths must be absolute
and non-root. Forward references are allowed; cycles are rejected.

The mount is read-only and lasts for one step. Its contents are always cache
inputs, even with `cache-key.files: []`. Changes outside the imported path
do not invalidate the consumer through that import. Imports do not check ABI
compatibility, and symlinks resolve normally in the consumer's filesystem.
Import targets cannot overlap other mounts, hide the working directory, or
overlap a selective step's working directory or output sources.

## Named cache mounts

Use the same `caches[].id` to share a writable, builder-local cache between
steps. This example assumes the build already has its source tree and `cmake`
and `ccache` installed:

```yaml
contents:
  builds:
    - name: app
      work-dir: /src/app
      pipeline:
        - name: compile app
          caches:
            - id: ccache
              path: /root/.cache/ccache
          runs: |
            export CCACHE_DIR=/root/.cache/ccache
            cmake -S . -B /tmp/app-build \
              -DCMAKE_CXX_COMPILER_LAUNCHER=ccache
            cmake --build /tmp/app-build
        - name: compile tools
          caches:
            - id: ccache
              path: /build-cache/ccache
          runs: |
            export CCACHE_DIR=/build-cache/ccache
            cmake -S tools -B /tmp/tools-build \
              -DCMAKE_CXX_COMPILER_LAUNCHER=ccache
            cmake --build /tmp/tools-build
```

Named caches are scoped to the resolved `image` name. Steps in different builds
can reuse the same ID, even at different mount paths. Without an ID, the mount
is scoped to the build name, step name, and path. Cache contents do not affect
the step's result cache key, and builds must work when mounts start empty.

Build the frontend from a version that supports imports and cache IDs before
using either field; older published images do not recognize them.

BuildKit can schedule independent build stages in parallel. Keep backend and
frontend work independent until their outputs are assembled, and avoid copying
whole source trees between stages when only a small set of artifacts is needed.
Network access should be enabled only on steps that actually fetch dependencies.

## TODO

- [ ] Support future Alpine versions by pinning the release-specific bootstrap,
  validating matching APK repositories against it, and publishing versioned
  frontend tags only after validation. `zot.hafs.in/cbuild:1-alpine3.24` is an
  intended future tag; it is not published or guaranteed to resolve. Keep using
  local frontend overrides as shown above while developing. The existing
  `zot.hafs.in/cbuild:1-alpine` tag is historical and may not support current
  features.
