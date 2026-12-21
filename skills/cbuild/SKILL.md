---
name: cbuild
description: Use when working with cbuild YAML, migrating a Dockerfile or container build to cbuild, or using BuildKit stage imports and copies specific to cbuild.
---

# cbuild

Help translate the target repository's Dockerfile, build scripts, or CI workflow into a cbuild YAML image definition. Inspect the repository first: identify source revisions, build stages, tools and APK packages, dependency inputs, durable artifacts, runtime files, environment, ports, entrypoint, and command. Preserve the existing build behavior; ask before changing release or publication behavior.

## Schema essentials

A spec requires `name` and `image`. Declared `vars` are YAML substitutions: use `${NAME}` in supported spec fields. Variables are never forwarded to build steps; pass a value a step needs with that step's `environment`, which applies to that command only. The frontend does not interpolate `runs` shell scripts, so use shell environment and expansion there. Alpine repositories and keyring entries are HTTPS URLs; runtime packages go under `contents.packages`.

Downloads are declared under `contents.sources`, each with a unique `name` and a `url`. Sources are Git (`git+https://` with a full commit ID in the fragment), plain HTTPS files, or archives with `extract: tar` (plain or gzip) or `extract: zip`. Optional `checksum` is 64 hex characters, optionally `sha256:`-prefixed; use `sha256:${VAR}` so an empty var fails validation. `keep-git-dir: true` retains `.git` on Git sources. Plain HTTPS sources can set an octal `mode` such as `"0755"` (default `0644`); mode is not allowed for Git sources or extracted archives. No fetch step is needed: BuildKit downloads sources, so they need no `network: true`. Set a checksum for reproducibility.

Copies move content into a filesystem. Each pipeline step has at most one `copy` object, and runtime copies are an ordered list under `contents.copy`. Both forms take the same fields:

- `from`: a source or build name; a build means its final filesystem.
- `source`: absolute path in `from`. Defaults to `/` for trees or to the downloaded file for plain HTTPS.
- `target`: absolute non-root path. Directory contents merge into it. Name a full filename for a plain HTTPS file: with `link: false`, a target that names an existing directory can yield an internal cbuild-source name.
- `include` / `exclude`: relative to the selected directory, preserving nested paths; cannot escape it. Plain HTTPS downloads reject `source`, `include` and `exclude`; they are only valid on trees. A filter can match nothing, so check required manifests.
- `mode`: quoted octal such as `"0755"`. Omitted mode preserves source permissions; an explicit mode overrides them and also applies to nested directories, so choose executable directory modes when copying trees.
- `uid` / `gid`: numeric, each defaulting to 0.
- `link`: defaults to `true` (`COPY --link` semantics): the copy is prepared on an empty filesystem and merged over the current state, so it can be reused when earlier layers change. A linked copy can replace ancestor directory metadata with root `0755`; use `link: false` when existing metadata of the target's ancestors matters. `link: false` copies onto the current state, so it follows destination symlinks created by earlier layers and sees existing paths.

Runtime copies apply after packages and before build outputs, `paths` and accounts. A runtime copy replaces the equivalent build-level output; do not declare both for the same file. Named builds do not see runtime copies; a build sees its own stage sources and other builds' content only through explicit `copy` or `imports`.

The following fragment illustrates a build stage; place it under a complete spec's `contents.builds`:

```yaml
- name: app
  work-dir: /src/app
  pipeline:
    - name: copy sources
      copy:
        from: app-src
        target: /src/app
    - name: compile
      runs: go build -o /app .
```

Steps run shell commands in order. Set `network: true` only on steps that fetch dependencies. Build-level `outputs` copy artifacts into the build's retained result; runtime `contents.copy` places them in the final image. A cache mount is never a substitute for either.

## Cache and imports

Dependency layers come from copies, not cache keys. Copy only the manifests and lockfiles that select dependencies, run the install, then merge the full source with a later copy. Keep the dependency store in the stage (for example `/go/pkg/mod`) when offline compilation on a fresh builder matters; keep compiler and download caches (`/root/.npm`, `/root/.cache/go-build`) as cache mounts. Keep toolchain packages explicit.

`caches` are mutable builder-local accelerators, may start empty, and do not affect result cache keys. An explicit `id` shares a cache across steps/builds for the image; otherwise cache identity is automatic. Required artifacts belong in outputs or runtime copies. A cached network step does not refresh just because a server changes.

An `imports` entry mounts a file or directory from another named build into one step, read-only (fragment under a pipeline step):

```yaml
imports:
  - from: frontend
    source: /app/build
    target: /input/frontend
```

`from` is a build name; `source` is in that build's final filesystem, and need not be a declared output. `target` is the consumer mount path. Imports are cache inputs but are not copied into the runtime image automatically. They do not verify ABI compatibility; treat compatible toolchains and artifacts as the caller's responsibility. Don't assume imports or named cache IDs work with an older frontend.

## Migrating

This revision is breaking. `contents.files` (top-level and per-build), step `cache-key`, and selective step `outputs` are rejected; names-only manifests and per-step package projection are removed. Move downloads to `contents.sources`, copy them with `copy` or `contents.copy`, and rebuild dependency layers from manifest copies.

## Builder workflow

Check the current repository's README and build configuration before selecting a frontend. `zot.hafs.in/cbuild:1-alpine3.24` is the intended tag but is unpublished; do not assume it is available or that the older `:1-alpine` supports imports or copies. For local work, run the first command from the cbuild source checkout, then the second from the target repository (with its `image.yaml`):

```sh
# In the cbuild source checkout:
CBUILD_CHECKOUT=/path/to/cbuild
docker buildx build --platform linux/amd64 --builder default --load \
  -t localhost/cbuild:dev "$CBUILD_CHECKOUT"

# In the target repository:
docker buildx build --platform linux/amd64 --builder default \
  --build-arg BUILDKIT_SYNTAX=localhost/cbuild:dev \
  -f image.yaml --load -t app:local .
```

Sources with `extract`, `checksum`, or copies with `link: false` need a frontend built from a checkout that includes them: use the local build above, or a registry tag you have verified includes them.

Before building, verify that the selected builder is the intended local Docker-driver builder and can use the locally loaded frontend. For remote/containerized builders, verify that the frontend tag is reachable by that builder and supports the required schema features. Never publish or push a frontend or workload image unless explicitly asked.

For an existing OCI output, ask the user for a builder-reachable frontend reference. Require it to be nonempty, then quote it; do not put an angle-bracket placeholder in a shell command:

```sh
: "${CBUILD_FRONTEND:?Set CBUILD_FRONTEND to a builder-reachable compatible frontend reference}"
buildctl build --frontend gateway.v0 \
  --opt "source=$CBUILD_FRONTEND" \
  --opt filename=image.yaml --local context=. --local dockerfile=. \
  --output type=oci,dest=image.oci.tar
```

Inspect build logs and resulting image configuration/artifacts to verify the migration, including modes and ownership on copied directories. Keep CI result-cache import/export separate from cache mounts: result caches can preserve intermediate results, while mounts are only accelerators and must be safe when empty.
