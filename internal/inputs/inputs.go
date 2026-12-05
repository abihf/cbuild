// Package inputs builds pinned Alpine and Git inputs for the frontend.
package inputs

import (
	"encoding/hex"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"

	"github.com/abihf/cbuild/internal/spec"
	"github.com/moby/buildkit/client/llb"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

const alpine = "docker.io/library/alpine:3.24.1@sha256:28bd5fe8b56d1bd048e5babf5b10710ebe0bae67db86916198a6eec434943f8b"

// Bootstrap returns the pinned amd64 Alpine root used for APK tooling and runtime assembly.
func Bootstrap() llb.State {
	return llb.Image(alpine, llb.Platform(ocispec.Platform{OS: "linux", Architecture: "amd64"}))
}

// Stage installs signed APKs into an existing Alpine build root. refresh is an explicit
// cache-busting input (for example CBUILD_APK_REFRESH) for mutable repositories.
func Stage(base llb.State, repositories, keyring, packages []string, refresh string) (llb.State, error) {
	if err := validateAPK(repositories, keyring, packages); err != nil {
		return llb.State{}, err
	}
	if len(packages) == 0 {
		return llb.State{}, fmt.Errorf("APK package list must not be empty")
	}
	script := "set -eux; mkdir -p /archives /etc/apk/keys;"
	script += keyCommands(keyring, "/etc/apk/keys")
	script += " apk --cache-dir /archives"
	if refresh != "" {
		script += " --update-cache"
	}
	for _, repo := range repositories {
		script += " --repository " + shq(repo)
	}
	script += " add --cache-packages --"
	for _, name := range packages {
		script += " " + shq(name)
	}
	run := base.Run(llb.Args([]string{"/bin/sh", "-c", script}),
		llb.AddEnv("CBUILD_APK_REFRESH", refresh),
		llb.AddMount("/archives", llb.Scratch(), llb.AsPersistentCacheDir("cbuild-apk-archives", llb.CacheMountLocked)))
	return run.Root(), nil
}

// Runtime installs signed APKs into a clean /target root and returns that root filesystem.
// APK archives and bootstrap tools remain outside /target.
func Runtime(repositories, keyring, packages []string, refresh string) (llb.State, error) {
	if err := validateAPK(repositories, keyring, packages); err != nil {
		return llb.State{}, err
	}
	if len(packages) == 0 {
		return llb.State{}, fmt.Errorf("APK package list must not be empty")
	}
	script := "set -eux; mkdir -p /archives /target/etc/apk/keys; cp -a /etc/apk/keys/. /target/etc/apk/keys/;"
	script += keyCommands(keyring, "/target/etc/apk/keys")
	script += " apk --root /target --cache-dir /archives"
	if refresh != "" {
		script += " --update-cache"
	}
	for _, repo := range repositories {
		script += " --repository " + shq(repo)
	}
	script += " add --initdb --cache-packages --"
	for _, name := range packages {
		script += " " + shq(name)
	}
	run := Bootstrap().Run(llb.Args([]string{"/bin/sh", "-c", script}),
		llb.AddEnv("CBUILD_APK_REFRESH", refresh),
		llb.AddMount("/target", llb.Scratch()),
		llb.AddMount("/archives", llb.Scratch(), llb.AsPersistentCacheDir("cbuild-apk-archives", llb.CacheMountLocked)))
	return run.GetMount("/target"), nil
}

// Selected reconstructs only packages named by packages and their installed dependency
// closure, pinned to the exact identities recorded in full's APK database.
func Selected(full llb.State, repositories, keyring, packages []string, refresh string) (llb.State, error) {
	if err := validateAPK(repositories, keyring, packages); err != nil {
		return llb.State{}, err
	}
	for _, name := range packages {
		if strings.HasPrefix(name, "!") {
			return llb.State{}, fmt.Errorf("cache-key.packages accepts installed package names only; negative selector %q is not supported", name)
		}
	}
	selected := append([]string(nil), packages...)
	selected = append(selected, "busybox-binsh")

	// Only package-owned files are projected. Changed selected hooks are allowed
	// only when a full-stage comparison finds no changed unowned paths; arbitrary
	// unowned hook outputs are not projected or declared dependencies.
	resolveScript := `set -eu -o pipefail
export LC_ALL=C
mkdir -p /selected
apk --root /stage query --installed --recursive --format yaml -- "$@" > /selected/query.yaml 2>/selected/errors
test ! -s /selected/errors
awk '/^- name: / { n=$3 } /^  version: / { print n "=" $2 }' /selected/query.yaml |
  sort -u > /selected/all
cp /selected/all /selected/packages
`
	resolveScript += packageMetadataCommand("/stage", "/selected")
	resolveScript += `
sort -u /selected/package-meta -o /selected/package-meta
cut -f2 /selected/package-meta | sort -u > /selected/from-db
diff -u /selected/packages /selected/from-db
sort -u /selected/files -o /selected/files
`
	resolveScript += selectedHookCheck
	resolveScript += `
if [ "$selected_hooks_changed" = 1 ]; then
  mkdir -p /selected/base /selected/stage
`
	resolveScript += packageListCommand("/lib/apk/db/installed", "/selected/base/packages")
	resolveScript += packageMetadataCommand("/", "/selected/base")
	resolveScript += packageListCommand("/stage/lib/apk/db/installed", "/selected/stage/packages")
	resolveScript += packageMetadataCommand("/stage", "/selected/stage")
	resolveScript += `
  cat /selected/base/files /selected/stage/files | sort -u > /selected/all-owned
  compare_unowned /stage /selected/all-owned
fi
fingerprint_root /stage /selected/files /selected/files-meta
printf '%s\n' '# selected APK identities; C: archive checksums' >> /selected/package-meta
mkdir -p /projected
while IFS="$(printf '\t')" read -r path kind mode uid gid digest; do
  source="/stage/$path" target="/projected/$path"
  mkdir -p "$(dirname "$target")"
  case "$kind" in
    directory)
      mkdir -p "$target"
      chmod "$mode" "$target"
      chown "$uid:$gid" "$target"
      ;;
    *)
      cp -a "$source" "$target"
      ;;
  esac
done < /selected/files-meta
for dir in /projected/tmp /projected/root; do
  if [ ! -e "$dir" ] && [ ! -L "$dir" ]; then
    mkdir -p "$dir"
    [ "$dir" != /projected/tmp ] || chmod 1777 "$dir"
    [ "$dir" != /projected/root ] || chmod 700 "$dir"
  fi
  [ -d "$dir" ] && [ ! -L "$dir" ] || {
    echo "selected toolchain has a non-directory $dir" >&2
    exit 1
  }
done
chmod 1777 /projected/tmp
for dir in /bin /sbin /usr/bin /usr/sbin; do
  [ -d "$dir" ] || continue
  # Bootstrap's BusyBox aliases are the allowlist; only identical stage links enter the projection.
  find "$dir" -type l | while IFS= read -r path; do
    case "$(readlink "$path")" in /bin/busybox|busybox)
      target="/projected${path}"
      if [ ! -e "$target" ] && [ ! -L "$target" ]; then
        if [ ! -L "/stage$path" ] ||
           [ "$(readlink "/stage$path")" != "$(readlink "$path")" ]; then
          echo "stage is missing or changes required BusyBox applet link $path; omit cache-key.packages to use the full toolchain" >&2
          exit 1
        fi
        mkdir -p "$(dirname "$target")"
        cp -a "/stage$path" "$target"
      fi
      ;;
    esac
  done
done
[ ! -e /projected/.cbuild-selected-packages ] && [ ! -L /projected/.cbuild-selected-packages ] || {
  echo "selected package owns reserved manifest path .cbuild-selected-packages" >&2
  exit 1
}
cp /selected/package-meta /projected/.cbuild-selected-packages
touch -d @0 /projected/.cbuild-selected-packages
find /projected -type d -exec touch -d @0 {} +
rm -f /selected/query.yaml /selected/errors /selected/all /selected/from-db
`
	resolveScript = fingerprintFunction + unownedSafetyFunctions + resolveScript
	resolveArgs := append([]string{"/bin/sh", "-c", resolveScript, "resolve"}, selected...)
	resolver := Bootstrap().Run(llb.Args(resolveArgs),
		llb.WithCustomName("cbuild: resolve selected APK projection"),
		llb.AddMount("/stage", full, llb.Readonly),
		llb.AddMount("/selected", llb.Scratch()),
		llb.AddMount("/projected", llb.Scratch()))
	projection := resolver.GetMount("/projected")
	materialized := Bootstrap().Run(llb.Args([]string{"/bin/sh", "-c", "set -eu; mkdir -p /out; cp -a /projection/. /out/"}),
		llb.WithCustomName("cbuild: materialize selected toolchain"),
		llb.AddMount("/projection", projection, llb.Readonly, llb.ContentCache(llb.MountContentCacheOn)),
		llb.AddMount("/out", llb.Scratch()))
	return materialized.GetMount("/out"), nil
}

func keyCommands(keys []string, dir string) string {
	var commands strings.Builder
	for _, key := range keys {
		name := key[strings.LastIndex(key, "/")+1:]
		commands.WriteString(" wget -q -O ")
		commands.WriteString(shq(dir + "/" + url.PathEscape(name)))
		commands.WriteByte(' ')
		commands.WriteString(shq(key))
		commands.WriteByte(';')
	}
	return commands.String()
}

func shq(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'"
}

func validateAPK(repositories, keys, packages []string) error {
	for _, repo := range repositories {
		if !strings.HasPrefix(repo, "https://") && !strings.HasPrefix(repo, "http://") {
			return fmt.Errorf("APK repository must be an HTTP(S) URL: %q", repo)
		}
	}
	for _, key := range keys {
		if !strings.HasPrefix(key, "https://") {
			return fmt.Errorf("APK key must use HTTPS: %q", key)
		}
	}
	for _, pkg := range packages {
		if err := validatePackageSelector(pkg); err != nil {
			return err
		}
	}
	return nil
}

func validPackageName(name string) bool {
	name = strings.TrimPrefix(name, "cmd:")
	name = strings.TrimPrefix(name, "so:")
	if name == "" || !strings.ContainsAny(name[:1], "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789") {
		return false
	}
	return strings.Trim(name, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789+_.-") == ""
}

const packageMetadataAWK = `
NR==FNR { wanted[$0]=1; next }
NF==0 { package(); next }
substr($0,1,2)=="P:" { p=substr($0,3); next }
substr($0,1,2)=="V:" { v=substr($0,3); next }
substr($0,1,2)=="C:" { c=substr($0,3); next }
substr($0,1,2)=="F:" { dir=substr($0,3); pathsInPackage[++n]=dir; next }
substr($0,1,2)=="R:" {
  rel=substr($0,3)
  pathsInPackage[++n]=(dir=="" ? rel : dir "/" rel)
}
END { package() }
function package( id, i, path) {
  id=p "=" v
  if (id in wanted) {
    if (c=="") { print "missing APK archive identity for " id > "/dev/stderr"; exit 1 }
    print "P\t" id "\t" c >> meta
    for (i=1; i<=n; i++) {
      path=pathsInPackage[i]
      if (path=="" || path ~ /^\// || path ~ /(^|\/)\.\.?($|\/)/ || path ~ /[[:cntrl:]]/) {
        print "unsupported APK path in selected package: " path > "/dev/stderr"
        exit 1
      }
      print path >> paths
    }
  }
  p=v=c=dir=""
  n=0
}`

func packageMetadataCommand(root, dir string) string {
	return "awk -v meta=" + shq(dir+"/package-meta") +
		" -v paths=" + shq(dir+"/files") + " " + shq(packageMetadataAWK) +
		" " + shq(dir+"/packages") + " " + shq(root+"/lib/apk/db/installed") + "\n"
}

const fingerprintFunction = `
fingerprint_root() {
  root=$1 paths=$2 output=$3 allow_missing=${4:-0}
  context=${5:-selected package file}
  : > "$output"
  while IFS= read -r rel; do
    path="$root/$rel"
    if [ ! -e "$path" ] && [ ! -L "$path" ]; then
      if [ "$allow_missing" = 1 ]; then
        printf '%s\tMISSING\n' "$rel" >> "$output"
        continue
      fi
      echo "$context is missing: $path" >&2
      return 1
    fi
    metadata=$(stat -c '%F|%a|%u|%g' "$path") || return 1
    IFS='|' read -r kind mode uid gid <<EOF
$metadata
EOF
    case "$kind" in
      'regular file'|'regular empty file') digest=$(sha256sum "$path") || return 1; digest=${digest%% *} ;;
      'symbolic link') digest=$(readlink "$path" | sha256sum) || return 1; digest=${digest%% *} ;;
      directory) digest=- ;;
      'character special file'|'block special file') digest=$(stat -c '%t:%T' "$path") || return 1 ;;
      *) echo "unsupported $context type $kind: $path" >&2; return 1 ;;
    esac
    printf '%s\t%s\t%s\t%s\t%s\t%s\n' "$rel" "$kind" "$mode" "$uid" "$gid" "$digest" >> "$output"
  done < "$paths"
}
`

const packageListAWK = `
NF==0 { emit(); next }
substr($0,1,2)=="P:" { p=substr($0,3); next }
substr($0,1,2)=="V:" { v=substr($0,3) }
END { emit() }
function emit() {
  if (p!="" && v!="") print p "=" v
  p=v=""
}`

func packageListCommand(db, output string) string {
	return "awk " + shq(packageListAWK) + " " + shq(db) + " | sort -u > " + shq(output) + "\n"
}

const selectedHookCheck = `
test -f /lib/apk/db/scripts.tar.gz && test -f /stage/lib/apk/db/scripts.tar.gz || {
  echo "cannot verify selected APK hooks/triggers; omit cache-key.packages to use the full toolchain" >&2
  exit 1
}
selected_hooks_changed=0
for package in $(cat /selected/packages); do
  name=${package%%=*}
  version=${package#*=}
  { apk --root /stage info --triggers "$name" 2>/dev/null || true; } |
    sed '1d;/^$/d' | sort -u > /selected/stage-triggers
  { apk info --triggers "$name" 2>/dev/null || true; } |
    sed '1d;/^$/d' | sort -u > /selected/bootstrap-triggers
  cmp -s /selected/bootstrap-triggers /selected/stage-triggers || selected_hooks_changed=1
  prefix="$name-$version."
  tar -tzf /lib/apk/db/scripts.tar.gz |
    awk -v prefix="$prefix" 'index($0,prefix)==1' | sort -u > /selected/bootstrap-hooks
  tar -tzf /stage/lib/apk/db/scripts.tar.gz |
    awk -v prefix="$prefix" 'index($0,prefix)==1' | sort -u > /selected/stage-hooks
  if ! cmp -s /selected/bootstrap-hooks /selected/stage-hooks; then
    selected_hooks_changed=1
    continue
  fi
  while IFS= read -r hook; do
    expected=$(tar -xOzf /lib/apk/db/scripts.tar.gz "$hook" | sha256sum)
    actual=$(tar -xOzf /stage/lib/apk/db/scripts.tar.gz "$hook" | sha256sum)
    [ "${expected%% *}" = "${actual%% *}" ] || selected_hooks_changed=1
  done < /selected/stage-hooks
done
`

const unownedSafetyFunctions = `
compare_unowned() {
  other=$1 owned=$2
  find / -mindepth 1 \( -path /stage -o -path /selected -o -path /projected -o -path /dev -o -path /proc -o -path /sys -o -path /run \) -prune -o -print0 |
    xargs -0 sh -c 'nl=$(printf "\nx"); nl=${nl%x}; tab=$(printf "\t"); cr=$(printf "\r"); for p do case "$p" in *"$nl"*|*"$tab"*|*"$cr"*) echo "cannot safely compare unowned path" >&2; exit 1;; esac; printf "%s\n" "$p"; done' sh |
    sed 's#^/##' | sort -u > /selected/base-paths
  find "$other" -mindepth 1 \( -path "$other/dev" -o -path "$other/proc" -o -path "$other/sys" -o -path "$other/run" \) -prune -o -print0 |
    xargs -0 sh -c 'nl=$(printf "\nx"); nl=${nl%x}; tab=$(printf "\t"); cr=$(printf "\r"); for p do case "$p" in *"$nl"*|*"$tab"*|*"$cr"*) echo "cannot safely compare unowned path" >&2; exit 1;; esac; printf "%s\n" "$p"; done' sh |
    sed "s#^$other/##" | sort -u > /selected/stage-paths
  cat /selected/base-paths /selected/stage-paths | sort -u > /selected/all-paths
  awk 'NR==FNR { owned[$0]=1; next }
    !($0 in owned) && $0!="etc/hosts" && $0!="etc/resolv.conf" &&
    $0!="etc/apk/world" && $0!="etc/apk/arch" && $0!="etc/apk/repositories" &&
    $0!="etc/apk/keys" && index($0,"etc/apk/keys/")!=1 &&
    $0!="lib/apk/db" && index($0,"lib/apk/db/")!=1 { print }' "$owned" /selected/all-paths > /selected/unowned
  fingerprint_root / /selected/unowned /selected/base-unowned 1 "unowned path"
  fingerprint_root "$other" /selected/unowned /selected/stage-unowned 1 "unowned path"
  if ! cmp -s /selected/base-unowned /selected/stage-unowned; then
    echo "selected APK hooks/triggers change unowned files; omit cache-key.packages to use the full toolchain" >&2
    diff -u /selected/base-unowned /selected/stage-unowned >&2 || true
    return 1
  fi
}
`

func validatePackageSelector(selector string) error {
	negative := strings.HasPrefix(selector, "!")
	name := strings.TrimPrefix(selector, "!")
	if strings.HasPrefix(name, "!") {
		return fmt.Errorf("invalid APK package selector %q", selector)
	}
	version := ""
	if i := strings.IndexByte(name, '='); i >= 0 {
		version, name = name[i+1:], name[:i]
		if negative || !validPackageVersion(version) {
			return fmt.Errorf("unsupported APK package version selector %q", selector)
		}
	}
	if !validPackageName(name) {
		return fmt.Errorf("invalid APK package selector %q", selector)
	}
	if negative && (strings.HasPrefix(name, "cmd:") || strings.HasPrefix(name, "so:")) {
		return fmt.Errorf("negative APK selector must name a package, not a capability: %q", selector)
	}
	return nil
}

func validPackageVersion(version string) bool {
	if version == "" || !strings.ContainsAny(version[:1], "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789") {
		return false
	}
	return strings.Trim(version, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789+_.~:-") == ""
}

// GitSource resolves only commit-pinned HTTPS Git URLs and uses the verified commit
// as the source identifier, allowing identical source states to share BuildKit cache.
func GitSource(source spec.Source) (llb.State, error) {
	u := strings.TrimPrefix(source.URL, "git+")
	parsed, err := url.Parse(u)
	if err != nil || parsed.Scheme != "https" || parsed.Hostname() == "" || parsed.User != nil || (source.Checksum != "" && parsed.Fragment != source.Checksum) {
		return llb.State{}, fmt.Errorf("Git source must be HTTPS-pinned with a matching optional checksum")
	}
	ref := parsed.Fragment
	checksum, decodeErr := hex.DecodeString(ref)
	if decodeErr != nil || (len(checksum) != 20 && len(checksum) != 32) {
		return llb.State{}, fmt.Errorf("Git source fragment must be a full commit ID")
	}
	opts := []llb.GitOption{llb.GitChecksum(ref), llb.WithCustomName("cbuild: " + source.URL)}
	if source.KeepGitDir {
		opts = append(opts, llb.KeepGitDir())
	}
	return llb.Git(strings.TrimSuffix(u, "#"+ref), ref, opts...), nil
}

// httpFileName is the fixed name of a fetched HTTPS file in its BuildKit state.
const httpFileName = "cbuild-source"

// FileSource lowers one contents.files entry. It returns the state and the path inside it that
// holds the bytes to copy: "/" for Git repositories and extracted trees, or the fixed download
// path for a plain HTTPS file. Checksums are verified by BuildKit before any extraction runs.
func FileSource(source spec.Source) (llb.State, string, error) {
	if strings.HasPrefix(source.URL, "git+") {
		if source.Extract != "" || source.Mode != "" {
			return llb.State{}, "", fmt.Errorf("Git source cannot use extract or mode")
		}
		state, err := GitSource(source)
		return state, "/", err
	}
	if source.KeepGitDir {
		return llb.State{}, "", fmt.Errorf("keep-git-dir requires a git source")
	}
	mode := uint64(0o644)
	if source.Mode != "" {
		var err error
		mode, err = strconv.ParseUint(source.Mode, 8, 32)
		if err != nil || mode > 0o7777 || source.Extract != "" {
			return llb.State{}, "", fmt.Errorf("invalid mode for plain HTTPS file")
		}
	}
	parsed, err := url.Parse(source.URL)
	if err != nil || parsed.Scheme != "https" || parsed.Hostname() == "" || parsed.User != nil {
		return llb.State{}, "", fmt.Errorf("file source must be an HTTPS URL without credentials")
	}
	// BuildKit fetches HTTP files as 0600 root-owned by default, which the unprivileged extractor
	// cannot read. Plain files get the same explicit 0644, so downloads are readable by workloads.
	opts := []llb.HTTPOption{llb.Filename(httpFileName), llb.Chmod(0o644), llb.WithCustomName("cbuild: " + source.URL)}
	if source.Checksum != "" {
		dgst, err := httpChecksum(source.Checksum)
		if err != nil {
			return llb.State{}, "", err
		}
		opts = append(opts, llb.Checksum(dgst))
	}
	download := llb.HTTP(source.URL, opts...)
	switch source.Extract {
	case "":
		if source.Mode != "" {
			download = llb.Scratch().File(llb.Copy(download, "/"+httpFileName, "/"+httpFileName, &llb.CopyInfo{
				Mode: &llb.ChmodOpt{Mode: os.FileMode(mode)},
			}), llb.WithCustomName("cbuild: "+source.URL))
		}
		return download, "/" + httpFileName, nil
	case "tar", "zip":
		return extractArchive(download, source.Extract, source.URL), "/", nil
	default:
		return llb.State{}, "", fmt.Errorf("unsupported extract %q", source.Extract)
	}
}

// httpChecksum accepts a SHA-256 hex digest, optionally prefixed with "sha256:".
func httpChecksum(checksum string) (digest.Digest, error) {
	value := strings.ToLower(strings.TrimPrefix(checksum, "sha256:"))
	if len(value) != 64 {
		return "", fmt.Errorf("HTTPS source checksum must be a SHA-256 digest")
	}
	if _, err := hex.DecodeString(value); err != nil {
		return "", fmt.Errorf("HTTPS source checksum must be a SHA-256 digest")
	}
	return digest.NewDigestFromEncoded(digest.SHA256, value), nil
}

// extractArchive unpacks archive into a fresh scratch output. Extraction runs as an unprivileged
// user with no network, a read-only root and a read-only input; only /out is writable.
func extractArchive(archive llb.State, format, url string) llb.State {
	prepare := Bootstrap().Network(llb.NetModeNone).Run(llb.Args([]string{"/bin/sh", "-c", "set -eu; mkdir -p /out; chown 65534:65534 /out"}),
		llb.WithCustomName("cbuild: prepare archive output"),
		llb.AddMount("/out", llb.Scratch()))
	extract := Bootstrap().User("65534:65534").Network(llb.NetModeNone).Run(
		llb.Args([]string{"/bin/sh", "-c", archiveScript, "cbuild-extract", format, "/input/" + httpFileName}),
		llb.WithCustomName("cbuild: extract "+url),
		llb.ReadonlyRootFS(),
		llb.AddMount("/input", archive, llb.Readonly),
		llb.AddMount("/out", prepare.GetMount("/out")))
	return extract.GetMount("/out")
}

// archiveScript extracts $2 by $1 format into /out, then leaves only regular files and directories.
// Symlinks and special entries are deleted, and hardlinked files become independent copies made with
// mktemp in their own directory (never overwriting an existing name). Set-ID bits are cleared; other
// modes, including executable bits, are kept. verify_out runs last and fails on anything unsafe, so
// best-effort steps that fail (for example a mode-000 hardlink) cannot leave an unsafe tree behind.
const archiveScript = `set -eu
cd /out
case "$1" in
  tar) tar -xf "$2" ;;
  zip) unzip -o "$2" ;;
  *) echo "unsupported archive format $1" >&2; exit 1 ;;
esac
find /out -mindepth 1 ! -type f ! -type d -exec rm -f {} \;
find /out -type f -links +1 -exec sh -c '
  f=$1
  tmp=$(mktemp "${f%/*}/.cbuild-copy.XXXXXX") || exit 1
  if cp -p "$f" "$tmp" && mv -f "$tmp" "$f"; then exit 0; fi
  rm -f "$tmp"
  exit 1
' sh {} \;
find /out -mindepth 1 -perm /6000 -exec chmod ug-s {} \;
verify_out() {
  bad=$(find /out -mindepth 1 \( ! -type f ! -type d -o -type f -links +1 -o -perm /6000 -o -name .. -o -path '*/../*' \) -print) || {
    echo "archive output could not be verified" >&2
    return 1
  }
  if [ -n "$bad" ]; then
    echo "archive output has unsafe entries:" >&2
    printf '%s\n' "$bad" >&2
    return 1
  fi
}
verify_out
`
