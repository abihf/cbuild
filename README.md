# cbuild

cbuild is an experimental BuildKit gateway frontend for declarative Alpine
images. The AdGuard Home file is a workload example, not a claim of complete
Docker Hardened Images compatibility.

## OpenCode skill

The portable [cbuild skill](skills/cbuild/SKILL.md) describes how to work with
this frontend. To install it for the current user, copy it to
`${XDG_CONFIG_HOME:-$HOME/.config}/opencode/skills/cbuild/SKILL.md`.

## Build and run the example

The AdGuard Home example selects `ghcr.io/abihf/cbuild:1-alpine3.24` via its
`# syntax` directive:

```sh
docker buildx build --platform linux/amd64 \
  -f example/adguardhome/image.yaml \
  --load -t adguardhome:local .
```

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

For a standalone BuildKit client, select the frontend directly:

```sh
buildctl build \
  --frontend gateway.v0 \
  --opt source=ghcr.io/abihf/cbuild:1-alpine3.24 \
  --opt filename=example/adguardhome/image.yaml \
  --local context=. \
  --local dockerfile=. \
  --output type=oci,dest=adguardhome.oci.tar
```

### Test local frontend changes

Use Buildx's Docker-driver `default` builder to load a local frontend and
override the example's `# syntax` directive:

```sh
docker buildx build --platform linux/amd64 \
  --builder default \
  --load -t localhost/cbuild-adguard:dev .

docker buildx build --platform linux/amd64 \
  --builder default \
  --build-arg BUILDKIT_SYNTAX=localhost/cbuild-adguard:dev \
  -f example/adguardhome/image.yaml \
  --load -t adguardhome:local .
```

For containerized or remote builders, publish the development frontend under a
registry tag the builder can pull and use that tag for `BUILDKIT_SYNTAX`.

## Authoring schema

[`schema/image.schema.json`](schema/image.schema.json) is a JSON Schema
(Draft 2020-12) for writing `image.yaml`. YAML editors that support schemas,
such as the YAML Language Server behind VS Code's YAML extension, use it for
completion and structural checks. Add a schema comment below the `# syntax`
line in your own file:

```yaml
# syntax=ghcr.io/abihf/cbuild:1-alpine3.24
# yaml-language-server: $schema=https://raw.githubusercontent.com/abihf/cbuild/main/schema/image.schema.json

name: My image
```

For a file at `example/adguardhome/image.yaml`, use the relative path
`../../schema/image.schema.json` in that modeline instead.

Quote numeric-looking strings so YAML keeps them as strings, such as modes
(`mode: "0755"`) and values under `vars` (`vars: {UID: "1000"}`). The schema describes
this canonical form; it does not accept every coercion the Go YAML decoder
allows.

Regenerate the schema after changing the image spec types:

```sh
go run ./cmd/cbuild-schema > schema/image.schema.json
```

The schema checks structure: known keys, required fields, types, common
patterns, and local conditional rules. It does not resolve `${VAR}` values or
template expansion. cbuild still checks the final resolved values and
cross-object rules, such as unique names, import references and cycles, Git
ref and checksum agreement, copy references, and port ranges. Passing the
schema does not guarantee that the build will succeed.

## Cache and repeatability

For CI, export and import a registry result cache with `mode=max` so intermediate
step results (including dependency installs) survive ephemeral builders:

```sh
: "${CACHE_REF:?Set CACHE_REF to a registry cache reference}"
docker buildx build \
  --cache-from "type=registry,ref=$CACHE_REF" \
  --cache-to "type=registry,ref=$CACHE_REF,mode=max" \
  -f example/adguardhome/image.yaml --load -t adguardhome:local .
```

Cache mounts are only accelerators: a newly created builder may have empty mounts and
must still build using imported result cache and durable step outputs. Keep
required artifacts in declared outputs or runtime copies, never solely in a
cache mount.

Steps that fetch dependencies need `network: true`. Prefer pinned sources and
lockfiles, and use frozen/immutable install modes. Network responses are not
automatically cache inputs, so a cached step does not refresh merely because an
upstream server changed. APK repositories are mutable too: pin packages or use
repository snapshots when available. To deliberately refresh APK inputs from
moving repositories, advance the separately named `CBUILD_APK_REFRESH` input,
for example with `--build-arg CBUILD_APK_REFRESH="$(date +%s)"`; this is separate
from build metadata and source revision inputs.

Use `python3~3.14` to allow patch updates within Python 3.14 or
`python3=3.14.11-r0` to require an exact APK version.

APK packages are resolved from the signed repository indexes, then each resolved
`.apk` is fetched as its own HTTP source keyed by its URL. A refresh changes index
resolution, so it can select newer package versions and new URLs; archives whose
URLs are unchanged are reused, subject to BuildKit's HTTP revalidation. The final
install runs offline against the verified indexes and the staged archives, so it
never fetches packages itself. There is no persistent APK archive cache: archive
reuse comes from ordinary BuildKit cache vertices. Exporting with `mode=max` is
the recommended way to carry them to another builder, but the cross-builder reuse
of these per-archive vertices is not yet validated.

Dependency layers come from explicit copies, not cache keys. Copy only the
manifests and lockfiles that select dependencies, run the install step, then
merge the full source tree with a later copy. BuildKit reuses the install when
the copied manifests are unchanged, even if the Git revision changed. Keep
toolchain package selections explicit. Do not put the dependency store
(for example `/go/pkg/mod`) on a cache mount when the compile must work offline
on a fresh builder; keep it in the stage. Compiler and download caches such as
`/root/.npm` or `/root/.cache/go-build` may remain cache mounts.

## Sources and copies

`contents.sources` declares named downloads: a pinned `git+https://` Git
source, a plain HTTPS file, or an HTTPS archive with `extract`. A source is a
reusable input, not a layer. Source and build names share one namespace.
Each entry needs `name` and `url`:

```yaml
contents:
  sources:
    - name: adguardhome-src
      url: git+https://github.com/AdguardTeam/AdGuardHome.git#${ADGUARDHOME_COMMIT}
      checksum: ${ADGUARDHOME_COMMIT}
    - name: bundle
      url: https://example.org/bundle.tar.gz
      checksum: sha256:${BUNDLE_SHA256}
      extract: tar
```

- `checksum`: optional for HTTPS sources; 64 hex characters, optionally
  prefixed with `sha256:`. BuildKit verifies it before the bytes are copied or
  extracted, so a mismatch fails the build. Use `sha256:${VAR}` so an empty
  variable fails validation instead of leaving the download unpinned. For Git
  sources, the URL fragment must be a full commit ID; `checksum` is optional
  and, if supplied, must match that ID.
- `extract`: omitted, `tar` (plain or gzip-compressed), or `zip`. Extraction is
  never inferred from the URL or filename, and is not allowed on Git sources.
- `keep-git-dir`: set to `true` on a Git source to retain its `.git` directory.
  By default it is omitted. This option is not valid for HTTPS file sources.
- `mode`: octal file permissions for a plain HTTPS file, for example `"0755"`.
  Defaults to `0644`; not allowed for Git sources or extracted archives.
- `sbom`: set to `true` to include this source in an SBOM when the build
  requests one (see [SBOM for marked sources](#sbom-for-marked-sources)).
  Omitted and `false` mean the same. Allowed on Git, plain HTTPS file and
  extracted archive sources, and has no effect unless an SBOM is requested.

Copies move content from a source or build into a filesystem. Use one `copy`
object per pipeline step, and an ordered list of the same objects under the
top-level `contents.copy` for runtime files:

```yaml
contents:
  copy:
    - from: backend
      source: /AdGuardHome
      target: /usr/bin/AdGuardHome
      mode: "0755"
      uid: 0
      gid: 0
  builds:
    - name: backend
      pipeline:
        - name: copy Go manifests
          copy:
            from: adguardhome-src
            include: [go.mod, go.sum]  # source defaults to /
            target: /app
```

- `from`: a source or build name. For a build, it is that build's final
  filesystem.
- `source`: absolute path in `from`. Defaults to `/` for trees, or to the
  downloaded file for plain HTTPS sources.
- `target`: absolute non-root path. Directory contents merge into the target;
  a file source can be renamed by naming a full target filename. For a plain
  HTTPS file, give the full destination filename: with `link: false`, a
  target that names an existing directory can yield an internal cbuild-source
  name instead of your filename.
- `include` / `exclude`: patterns relative to the selected directory. They
  preserve nested paths and cannot escape it. Plain HTTPS downloads reject
  `source`, `include` and `exclude`; they are only valid on trees.
  A filter can match nothing, so a missing required manifest must be checked
  by the build rather than assumed.
- `mode`: quoted octal, for example `"0755"`, matching `paths`. Omitted mode
  preserves source permissions; an explicit mode overrides the source mode. The
  mode applies to nested directories as well as files, so choose executable
  directory modes such as `"0755"` when directories are copied.
- `uid` / `gid`: numeric owner IDs. Each omitted field defaults to 0. Mode and
  ownership are applied by BuildKit's native copy options in both link modes;
  there is no separate `chmod` or `chown` step.
- `link`: defaults to `true` (Dockerfile `COPY --link` semantics). The copy is
  prepared on an empty filesystem and merged over the current state, so it can
  be reused when earlier layers change. Consequence: a linked copy can replace
  ancestor directory metadata with root-owned `0755`. Use `link: false` when
  the existing metadata of the target's ancestors matters. A linked copy also
  cannot follow destination symlinks created by earlier layers; `link: false`
  copies onto the current state, follows them, and then sees existing paths.
  Neither mode creates hard links, and later commands are not independent of
  the merged state. This needs BuildKit's MergeOp support; see the
  [Dockerfile COPY --link limitations](https://docs.docker.com/reference/dockerfile/#copy---link).

Runtime copies apply after runtime packages and before build outputs, `paths`
and accounts. Named builds do not see runtime copies. A build sees its own
stage sources, and content from other builds only through explicit `copy` or
`imports`.

Variables in `vars` are YAML substitutions only: they are never forwarded to
build steps. A step that needs a value must pass it explicitly with
`environment`, which applies to that command only. `runs` stays shell text.

Reproducibility: an unpinned HTTPS URL can change between builds. BuildKit
owns the fetch, including redirects and its revalidation of unpinned URLs, so
set a `checksum` for reproducible builds. Entries in one build graph with the
same URL, checksum, extract mode, `keep-git-dir` setting, and mode share one materialized source. This is
graph reuse, not a cache guarantee; BuildKit cache behavior is separate.

No fetch step is needed: BuildKit downloads these sources as part of the build
graph, so they do not need `network: true`, and no pipeline step performs the
download. A plain download defaults to mode 0644. Extraction runs in an isolated step
with no network, a read-only input and root, an unprivileged user, and a fresh
writable output. Afterwards the output holds only regular files and
directories: symlinks and special entries (devices, FIFOs, and similar) are
removed, hard-linked names become independent regular files, and set-user-ID
and set-group-ID bits are cleared. Executable bits recorded in the archive are
kept. Archive extraction is not a resource quota, so use trusted inputs and
pins.

This feature needs a frontend built from a checkout that includes it. Use the
local build in [Test local frontend changes](#test-local-frontend-changes), or
a registry tag you have verified includes this feature.

### SBOM for marked sources

Request an SBOM with `--sbom=true` or `--attest type=sbom`. The SBOM covers the
final image root plus each source marked `sbom: true`. A marked source is
scanned in its materialized form, before any `copy` or build step modifies it,
so it is fetched even if the final image never uses it. Without an SBOM request,
nothing is scanned and no SBOM is produced, even for marked sources. With an
SBOM request but no marked source, only the final image is scanned. Plain files
and archives are cataloged only as far as the scanner can read them; no package
is promised for every source.

```yaml
contents:
  sources:
    - name: tools-src
      url: git+https://github.com/example/tools.git#${TOOLS_COMMIT}
      sbom: true
```

```sh
docker buildx build --platform linux/amd64 \
  --attest type=sbom \
  -f image.yaml \
  --output type=oci,dest=image-oci.tar .
```

The OCI example needs a builder that supports OCI or attestation export: Docker
with the containerd image store, or a `docker-container` builder. A registry push
or another exporter that keeps attestations also works. Classic `--load` into the
image store cannot keep attestations, so do not use it to inspect the SBOM.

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
inputs. Changes outside the imported path do not invalidate the consumer
through that import. Imports do not check ABI compatibility, and symlinks
resolve normally in the consumer's filesystem. Import targets cannot overlap
other mounts or hide the working directory.

## Migrating from `contents.files` and `cache-key`

This revision is breaking. These are rejected:

- `contents.files` at the top level and under `contents.builds[]`. Move
  downloads to `contents.sources`, then copy them with `copy` (pipeline steps)
  or the top-level `contents.copy` list.
- Step `cache-key` and selective step `outputs`, along with names-only
  manifests and per-step package projection. Use the copy-based dependency
  layers above, and keep build-level `outputs` for artifacts.

Build-level `outputs`, read-only `imports`, caches, network policy and APK
handling are unchanged. A runtime copy replaces the equivalent build-level
output; do not declare both for the same file.

Set `mode` and owners explicitly on copies whose defaults matter. Check
modes and ownership after the build, especially for copied directories and
for `link: true` copies that replace ancestor metadata.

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

BuildKit can schedule independent build stages in parallel. Keep backend and
frontend work independent until their outputs are assembled, and avoid copying
whole source trees between stages when only a small set of artifacts is needed.
Network access should be enabled only on steps that actually fetch dependencies.

## TODO

- [ ] Support future Alpine versions by pinning the release-specific bootstrap,
  validating matching APK repositories against it, and publishing versioned
  frontend tags only after validation.
