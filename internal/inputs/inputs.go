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

// FileSource lowers one named source entry. It returns the state and the path inside it that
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
