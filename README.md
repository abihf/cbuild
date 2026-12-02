# cbuild

cbuild is an experimental BuildKit gateway frontend for declarative Alpine
images. The Sonarr file is a workload example, not a claim of complete Docker
Hardened Images compatibility.

## Build and use the frontend

Build and publish the frontend image to a registry accessible to the builder.
The repository Dockerfile packages the frontend as a scratch image:

```sh
docker buildx build --platform linux/amd64 \
  --tag zot.hafs.in/cbuild:1-alpine --push .
```

The workload selects the frontend through BuildKit's syntax directive. To
override it explicitly, pass Buildx's `BUILDKIT_SYNTAX` build argument:

```sh
docker buildx build --platform linux/amd64 \
  --build-arg BUILDKIT_SYNTAX=zot.hafs.in/cbuild:1-alpine \
  -f example/sonarr/image.yaml \
  --tag ghcr.io/abihf/images/sonarr:latest --push .
```

The frontend image must be accessible to the selected builder; a local image
alone is not sufficient for a remote builder.

For a standalone BuildKit client, `buildctl` can select the gateway frontend
directly:

```sh
buildctl build \
  --frontend gateway.v0 \
  --opt source=zot.hafs.in/cbuild:1-alpine \
  --opt filename=example/sonarr/image.yaml \
  --local context=. \
  --local dockerfile=. \
  --output type=oci,dest=sonarr.oci.tar
```

This route requires the `buildctl` executable and a reachable `buildkitd`.
Buildx is the `# syntax=` route shown above.

The example workload is `example/sonarr/image.yaml`. Its Git revision and
checksum are pinned; use declared `vars`/build arguments to select a different
declared revision or build metadata.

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
build steps. Sonarr uses the full stage toolchain for restore while still
selecting its file inputs and vars (`vars: []` because the restore script uses
none). Package projection is opt-in and may be omitted when a toolchain's
package-manager behavior is unsupported. Put only NuGet's HTTP download cache
on a cache mount. For Yarn, include the manifest, lockfile and Yarn
configuration, use frozen install, and retain `node_modules` as an output
rather than relying on the Yarn download cache.
Use separate restore and compile steps so source-only edits can avoid repeating
dependency resolution. Keep toolchain package selections and effective build
variables explicit; narrow `vars` selections when unrelated metadata should not
invalidate a step.

BuildKit can schedule independent build stages in parallel. Keep backend and
frontend work independent until their outputs are assembled, and avoid copying
whole source trees between stages when only a small set of artifacts is needed.
Network access should be enabled only on steps that actually fetch dependencies.
