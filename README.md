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
ref and checksum agreement, cache glob validity, and port ranges. Passing the
schema does not guarantee that the build will succeed.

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

APK packages are resolved from the signed repository indexes, then each resolved
`.apk` is fetched as its own HTTP source keyed by its URL. A refresh changes index
resolution, so it can select newer package versions and new URLs; archives whose
URLs are unchanged are reused, subject to BuildKit's HTTP revalidation. The final
install runs offline against the verified indexes and the staged archives, so it
never fetches packages itself. There is no persistent APK archive cache: archive
reuse comes from ordinary BuildKit cache vertices. Exporting with `mode=max` is
the recommended way to carry them to another builder, but the cross-builder reuse
of these per-archive vertices is not yet validated.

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

## File sources

`contents.files` at the top level populates the final image root, and
`contents.builds[].contents.files` populates that build's filesystem. Both
accept the same entries. This is a fragment; `BUNDLE_SHA256` must be a
configured `vars` value:

```yaml
contents:
  files:
    - url: https://example.org/release.txt
      path: /app/release.txt
    - url: https://example.org/assets.zip
      extract: zip
      path: /app/assets
  builds:
    - name: app
      contents:
        files:
          - url: https://example.org/bundle.tar.gz
            checksum: sha256:${BUNDLE_SHA256}
            extract: tar
            path: /src/bundle
```

- `url`: an HTTPS URL, or a pinned `git+https://` Git source as before.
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
- `path`: without `extract`, the destination file path; it must not already be
  a directory. With `extract`, the destination directory; archive contents are
  copied into it and keep their directory layout.
- `uid` and `gid` set the owner of every copied file, overriding ownership
  recorded in the archive. They do not change file modes.

Top-level files are applied after runtime packages (or to an empty scratch
root when none are declared) and before build outputs and explicit runtime
`paths`. Named builds do not see top-level files. A named build sees its own
stage sources, and content from other builds only through explicit `imports`.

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

BuildKit can schedule independent build stages in parallel. Keep backend and
frontend work independent until their outputs are assembled, and avoid copying
whole source trees between stages when only a small set of artifacts is needed.
Network access should be enabled only on steps that actually fetch dependencies.

## TODO

- [ ] Support future Alpine versions by pinning the release-specific bootstrap,
  validating matching APK repositories against it, and publishing versioned
  frontend tags only after validation.
