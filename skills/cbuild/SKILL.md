---
name: cbuild
description: Use when working with cbuild YAML, migrating a Dockerfile or container build to cbuild, or using BuildKit stage imports and selective caches specific to cbuild.
---

# cbuild

Help translate the target repository's Dockerfile, build scripts, or CI workflow into a cbuild YAML image definition. Inspect the repository first: identify source revisions, build stages, tools and APK packages, dependency inputs, durable artifacts, runtime files, environment, ports, entrypoint, and command. Preserve the existing build behavior; ask before changing release or publication behavior.

## Schema essentials

A spec requires `name` and `image`. Declared `vars` are build arguments; use `${NAME}` in supported spec fields to interpolate them. The frontend does not interpolate `runs` shell scripts—use shell environment/expansion there. Alpine repositories and keyring entries are HTTPS URLs; runtime packages go under `contents.packages`. Build stages live under `contents.builds`, each with a unique `name`, optional absolute `work-dir`, optional `contents.packages`, and optional `contents.files`. HTTPS file sources (`url: https://...`) are allowed in top-level `contents.files` and per-build `contents.files`, with the same entry schema. Optional `checksum` is 64 hex characters, optionally `sha256:`-prefixed; use `sha256:${VAR}` so an empty var fails validation. `extract: tar` (plain or gzip) or `extract: zip` copies archive contents into `path` keeping their layout; without `extract`, `path` is the destination file and must not already be a directory. Extraction is explicit and not allowed on Git sources. `uid`/`gid` set the owner of copied files, overriding archive ownership, and do not change modes. No fetch step is needed: BuildKit downloads these URLs, so they need no `network: true`. Set a checksum for reproducibility. Extraction removes symlinks and special entries, turns hard-linked names into independent regular files, and clears set-ID bits. Top-level files are not visible inside named builds; a build sees its own stage sources and other builds' content only through explicit `imports`.

Plain HTTPS file sources can set an octal `mode`, such as `"0755"`; the default is `0644`. Mode is not supported for Git sources or extracted archives.

Git source files must use an HTTPS Git URL with a full commit hash in its fragment. `checksum` is optional, but must match the commit if supplied. Set `keep-git-dir: true` to retain `.git` (omitted by default).

The following is a fragment for illustrating a build stage; place it under a complete spec's `contents.builds`:

```yaml
- name: app
  work-dir: /src/app
  contents:
    packages: [go]
    files:
      - url: git+https://github.com/example/app.git#0123456789abcdef0123456789abcdef01234567
        path: /src/app
  pipeline:
    - name: compile
      runs: go build -o /app .
  outputs:
    - source: /app
      target: /usr/bin/app
```

Steps run shell commands in order. Set `network: true` only on steps that fetch dependencies; the Go snippet assumes dependencies are vendored or otherwise available without network. A step's `outputs` (including selective `cache-key` steps) retain its results into the current build so later steps can use them; build-level `outputs` copy artifacts into the final runtime image. Both are durable; a cache mount is never a substitute for an output.

## Cache and imports

`cache-key` is selective input projection for a step. It requires an explicit non-root `work-dir`; its `files` patterns are relative to that directory, while `globs` select names. `vars` and `packages` can select declared inputs. Include every input that can affect the operation (for example lockfiles, project files, package configuration, and relevant toolchain settings), but omit unrelated source so source-only edits can reuse dependency resolution. A cached network step does not refresh just because a server changes.

`caches` are mutable builder-local accelerators, may start empty, and do not affect result cache keys. An explicit `id` shares a cache across steps/builds for the image; otherwise cache identity is automatic. Required artifacts belong in outputs.

An `imports` entry mounts a file or directory from another named build into one step, read-only (fragment under a pipeline step):

```yaml
imports:
  - from: frontend
    source: /app/build
    target: /input/frontend
```

`from` is a build name; `source` is in that build's final filesystem, and need not be a declared output. `target` is the consumer mount path. Imports are cache inputs even when `cache-key.files` is empty, but are not copied into the runtime image automatically. They do not verify ABI compatibility; treat compatible toolchains and artifacts as the caller's responsibility. Don't assume imports or named cache IDs work with an older frontend.

## Builder workflow

Check the current repository's README and build configuration before selecting a frontend. `zot.hafs.in/cbuild:1-alpine3.24` is the intended tag but is unpublished; do not assume it is available or that the older `:1-alpine` supports imports. For local work, run the first command from the cbuild source checkout, then the second from the target repository (with its `image.yaml`):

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

HTTPS file sources with `extract` or `checksum` need a frontend built from a checkout that includes them: use the local build above, or a registry tag you have verified includes them.

Before building, verify that the selected builder is the intended local Docker-driver builder and can use the locally loaded frontend. For remote/containerized builders, verify that the frontend tag is reachable by that builder and supports the required schema features. Never publish or push a frontend or workload image unless explicitly asked.

For an existing OCI output, ask the user for a builder-reachable frontend reference. Require it to be nonempty, then quote it; do not put an angle-bracket placeholder in a shell command:

```sh
: "${CBUILD_FRONTEND:?Set CBUILD_FRONTEND to a builder-reachable compatible frontend reference}"
buildctl build --frontend gateway.v0 \
  --opt "source=$CBUILD_FRONTEND" \
  --opt filename=image.yaml --local context=. --local dockerfile=. \
  --output type=oci,dest=image.oci.tar
```

Inspect build logs and resulting image configuration/artifacts to verify the migration. Keep CI result-cache import/export separate from cache mounts: result caches can preserve intermediate results, while mounts are only accelerators and must be safe when empty.
