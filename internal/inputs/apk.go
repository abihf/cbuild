package inputs

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/moby/buildkit/client/llb"
	"github.com/moby/buildkit/frontend/gateway/client"
)

// apkPackage is one entry of the native solver's closure output.
type apkPackage struct {
	Name        string `json:"name"`
	Version     string `json:"version"`
	DownloadURL string `json:"download-url"`
}

// apkArchive is one archive that apk add downloads. download is keyed by URL only.
type apkArchive struct {
	url, cacheName string
	download       llb.State
}

// apkPlan is the solver's staging output (signed indexes, keys) and the archives to install.
type apkPlan struct {
	staging  llb.State
	archives []apkArchive
}

// simulatedAdd matches apk's commit reporter lines that imply an archive download:
// "(i/n) Installing|Upgrading|Downgrading|Replacing|Reinstalling name[@tag] (version or old -> new)".
var simulatedAdd = regexp.MustCompile(`^\(\s*\d+/\d+\) (Installing|Upgrading|Downgrading|Replacing|Reinstalling) (\S+) \((.+)\)$`)

// Stage installs signed APKs into an existing Alpine build root. refresh is an explicit
// cache-busting input (for example CBUILD_APK_REFRESH) for mutable repositories.
func Stage(ctx context.Context, gw client.Client, imports []client.CacheOptionsEntry, base llb.State, repositories, keyring, packages []string, refresh string) (llb.State, error) {
	if err := validateAPK(repositories, keyring, packages); err != nil {
		return llb.State{}, err
	}
	if len(packages) == 0 {
		return llb.State{}, fmt.Errorf("APK package list must not be empty")
	}
	plan, err := planAPK(ctx, gw, imports, base, false, repositories, keyring, packages, refresh)
	if err != nil {
		return llb.State{}, err
	}
	return installAPK(base, false, plan, repositories, packages), nil
}

// Runtime installs signed APKs into a clean /target root and returns that root filesystem.
// APK archives and bootstrap tools remain outside /target.
func Runtime(ctx context.Context, gw client.Client, imports []client.CacheOptionsEntry, repositories, keyring, packages []string, refresh string) (llb.State, error) {
	if err := validateAPK(repositories, keyring, packages); err != nil {
		return llb.State{}, err
	}
	if len(packages) == 0 {
		return llb.State{}, fmt.Errorf("APK package list must not be empty")
	}
	plan, err := planAPK(ctx, gw, imports, Bootstrap(), true, repositories, keyring, packages, refresh)
	if err != nil {
		return llb.State{}, err
	}
	return installAPK(Bootstrap(), true, plan, repositories, packages), nil
}

// planAPK runs the native solver against the repositories without downloading archives, then
// reads its simulated transaction and closure. Only the archives that transaction downloads are
// planned; each becomes an independent URL-keyed download.
func planAPK(ctx context.Context, gw client.Client, imports []client.CacheOptionsEntry, rootfs llb.State, fresh bool, repositories, keys, packages []string, refresh string) (apkPlan, error) {
	opts := []llb.RunOption{
		llb.Args([]string{"/bin/sh", "-c", resolveScript(fresh, keys, repositories, packages)}),
		llb.WithCustomName("cbuild: resolve APK packages"),
		llb.AddEnv("CBUILD_APK_REFRESH", refresh),
		llb.AddMount("/resolve", llb.Scratch()),
	}
	if fresh {
		opts = append(opts, llb.AddMount("/target", llb.Scratch()))
	}
	staging := rootfs.Run(opts...).GetMount("/resolve")
	def, err := staging.Marshal(ctx)
	if err != nil {
		return apkPlan{}, fmt.Errorf("marshal APK resolve graph: %w", err)
	}
	solved, err := gw.Solve(ctx, client.SolveRequest{Definition: def.ToPB(), Evaluate: true, CacheImports: imports})
	if err != nil {
		return apkPlan{}, fmt.Errorf("resolve APK packages: %w", err)
	}
	ref, err := solved.SingleRef()
	if err != nil {
		return apkPlan{}, fmt.Errorf("get APK resolve reference: %w", err)
	}
	readFile := func(name string) ([]byte, error) {
		data, err := ref.ReadFile(ctx, client.ReadRequest{Filename: name})
		if err != nil {
			return nil, fmt.Errorf("read resolved %s: %w", name, err)
		}
		return data, nil
	}
	simulate, err := readFile("/simulate")
	if err != nil {
		return apkPlan{}, err
	}
	closure, err := readFile("/query.json")
	if err != nil {
		return apkPlan{}, err
	}
	archives, err := planArchives(simulate, closure, func(name string) ([]byte, error) {
		return readFile("/cache/" + name)
	})
	if err != nil {
		return apkPlan{}, err
	}
	for i := range archives {
		archives[i].download = llb.HTTP(archives[i].url, llb.Filename(httpFileName), llb.WithCustomName("cbuild: "+archives[i].url))
	}
	return apkPlan{staging: staging, archives: archives}, nil
}

// planArchives returns the archives that the simulated add downloads, sorted by cache name.
// The simulated transaction is authoritative for (name, version); closure entries outside it
// are dropped. A simulated download with no closure URL or signed identity is an error.
func planArchives(simulate, closure []byte, index func(name string) ([]byte, error)) ([]apkArchive, error) {
	want := make(map[string]bool)
	for _, line := range strings.Split(string(simulate), "\n") {
		if strings.Contains(line, "unavailable") {
			return nil, fmt.Errorf("apk add reports an unavailable package: %s", line)
		}
		m := simulatedAdd.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		name, _, _ := strings.Cut(m[2], "@")
		version := m[3]
		if _, to, ok := strings.Cut(version, " -> "); ok {
			version = to
		}
		want[name+"="+version] = true
	}
	var pkgs []apkPackage
	if err := json.Unmarshal(closure, &pkgs); err != nil {
		return nil, fmt.Errorf("decode APK closure: %w", err)
	}

	seen := make(map[string]bool, len(want))
	identities := make(map[string]map[string]string)
	var archives []apkArchive
	for _, p := range pkgs {
		id := p.Name + "=" + p.Version
		if !want[id] || seen[id] {
			continue
		}
		seen[id] = true
		if p.DownloadURL == "" {
			return nil, fmt.Errorf("apk add would download %s but the solver closure has no URL", id)
		}
		indexName := indexFileName(p.DownloadURL)
		ids, ok := identities[indexName]
		if !ok {
			data, err := index(indexName)
			if err != nil {
				return nil, err
			}
			if ids, err = indexIdentities(data); err != nil {
				return nil, fmt.Errorf("read signed index %s: %w", indexName, err)
			}
			identities[indexName] = ids
		}
		checksum := ids[id]
		if checksum == "" {
			return nil, fmt.Errorf("APK package %s is missing from its signed index", id)
		}
		cacheName, err := archiveCacheName(p.Name, p.Version, checksum)
		if err != nil {
			return nil, err
		}
		archives = append(archives, apkArchive{url: p.DownloadURL, cacheName: cacheName})
	}
	var missing []string
	for id := range want {
		if !seen[id] {
			missing = append(missing, id)
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return nil, fmt.Errorf("apk add would install %s but the solver closure has no archive for it", strings.Join(missing, ", "))
	}
	sort.Slice(archives, func(i, j int) bool { return archives[i].cacheName < archives[j].cacheName })
	return archives, nil
}

// installAPK runs one network-disabled apk add with the original selectors. Index and archive
// staging lives in scratch mounts; only the root filesystem is returned.
func installAPK(rootfs llb.State, fresh bool, plan apkPlan, repositories, packages []string) llb.State {
	opts := []llb.RunOption{
		llb.Args([]string{"/bin/sh", "-c", installScript(fresh, repositories, packages, plan.archives)}),
		llb.WithCustomName("cbuild: install APK packages"),
		llb.Network(llb.NetModeNone),
		llb.AddMount("/resolve", plan.staging, llb.Readonly),
	}
	for i, a := range plan.archives {
		opts = append(opts, llb.AddMount("/dl/"+strconv.Itoa(i), a.download, llb.Readonly))
	}
	if fresh {
		opts = append(opts, llb.AddMount("/target", llb.Scratch()))
	} else {
		opts = append(opts, llb.AddMount("/cache", llb.Scratch()))
	}
	run := rootfs.Run(opts...)
	if fresh {
		return run.GetMount("/target")
	}
	return run.Root()
}

// resolveScript writes the signed indexes, keys, the simulated add and the solver closure to
// /resolve. A failing apk command prints its stderr and fails the step, even for query, which
// can exit 0 after an error. The simulated add runs before the world edit, which only feeds
// query. A fresh root is initialized at /target; a relative --cache-dir resolves under that root,
// so its indexes are copied out.
func resolveScript(fresh bool, keys, repositories, packages []string) string {
	root, cache, apkCache := "/", "/resolve/cache", "/resolve/cache"
	var s strings.Builder
	s.WriteString(`set -eu; run_apk() { out=$1; shift; if ! "$@" >"$out" 2>/tmp/apk.err; then cat /tmp/apk.err >&2; return 1; fi; if [ -s /tmp/apk.err ]; then cat /tmp/apk.err >&2; return 1; fi; }; `)
	if fresh {
		root, cache, apkCache = "/target", "/target/cache", "cache"
		s.WriteString("mkdir -p /resolve/cache /resolve/keys /target/cache /target/etc/apk/keys; cp -a /etc/apk/keys/. /target/etc/apk/keys/;")
		s.WriteString(" apk --root /target --network=no --repositories-file /dev/null add --initdb;")
	} else {
		s.WriteString("mkdir -p /resolve/cache /resolve/keys " + path.Join(root, "etc/apk/keys") + ";")
	}
	s.WriteString(keyCommands(keys, path.Join(root, "etc/apk/keys")))
	s.WriteString(" apk" + apkArgs(fresh, apkCache, repositories) + " update;")
	if fresh {
		s.WriteString(" cp -a " + cache + "/. /resolve/cache/;")
	}
	s.WriteString(" cp -a " + path.Join(root, "etc/apk/keys") + "/. /resolve/keys/;")
	s.WriteString(" run_apk /resolve/simulate apk" + apkArgs(fresh, apkCache, repositories) + " add --simulate --")
	for _, name := range packages {
		s.WriteString(" " + shq(name))
	}
	s.WriteString(";")
	world := shq(path.Join(root, "etc/apk/world"))
	s.WriteString(" touch " + world + "; sed -i '/^$/d' " + world + ";")
	s.WriteString(" printf '%s\\n'")
	for _, name := range packages {
		s.WriteString(" " + shq(name))
	}
	s.WriteString(" >> " + world + ";")
	s.WriteString(" run_apk /resolve/query.json apk" + apkArgs(fresh, apkCache, repositories) + " query --recursive --world --format json --fields name,version,download-url\n")
	return s.String()
}

// installScript stages the signed indexes, keys and the per-URL archives under their apk cache
// names, then runs one offline add with the original selectors.
func installScript(fresh bool, repositories, packages []string, archives []apkArchive) string {
	root, cache, apkCache := "/", "/cache", "/cache"
	if fresh {
		root, cache, apkCache = "/target", "/target/cache", "cache"
	}
	var s strings.Builder
	s.WriteString("set -eu; mkdir -p " + path.Join(root, "etc/apk/keys") + " " + cache + ";")
	s.WriteString(" cp -a /resolve/keys/. " + path.Join(root, "etc/apk/keys") + "/;")
	s.WriteString(" cp -a /resolve/cache/. " + cache + "/;")
	for i, a := range archives {
		s.WriteString(fmt.Sprintf(" cp /dl/%d/%s %s;", i, httpFileName, shq(cache+"/"+a.cacheName)))
	}
	s.WriteString(" apk" + apkArgs(fresh, apkCache, repositories) + " --no-network add")
	if fresh {
		s.WriteString(" --initdb")
	}
	s.WriteString(" --")
	for _, name := range packages {
		s.WriteString(" " + shq(name))
	}
	if fresh {
		s.WriteString("; rm -rf /target/cache")
	}
	return s.String()
}

// apkArgs returns apk's global options. Fresh roots use --root /target with a relative cache
// (absolute paths would be host-root relative) and never read a repositories file.
func apkArgs(fresh bool, cache string, repositories []string) string {
	var b strings.Builder
	if fresh {
		b.WriteString(" --root /target --repositories-file /dev/null")
	}
	b.WriteString(" --cache-dir " + shq(cache))
	for _, repo := range repositories {
		b.WriteString(" --repository " + shq(repo))
	}
	return b.String()
}

// indexFileName is apk's cache name for the signed index of the repository that serves url:
// APKINDEX.<first 4 bytes of SHA-1 of the index URL, hex>.tar.gz.
func indexFileName(url string) string {
	indexURL := url[:strings.LastIndex(url, "/")] + "/APKINDEX.tar.gz"
	sum := sha1.Sum([]byte(indexURL))
	return "APKINDEX." + hex.EncodeToString(sum[:4]) + ".tar.gz"
}

// indexIdentities maps name=version to the C: identity of each package in a signed index.
func indexIdentities(gz []byte) (map[string]string, error) {
	zr, err := gzip.NewReader(bytes.NewReader(gz))
	if err != nil {
		return nil, err
	}
	tr := tar.NewReader(zr)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil, fmt.Errorf("index has no APKINDEX entry")
		}
		if err != nil {
			return nil, err
		}
		if hdr.Name == "APKINDEX" {
			return packageStanzas(tr)
		}
	}
}

// packageStanzas maps name=version to the C: identity of each stanza in an APK index.
// A package without a C: line maps to "".
func packageStanzas(r io.Reader) (map[string]string, error) {
	ids := make(map[string]string)
	var name, version, checksum string
	flush := func() {
		if name != "" && version != "" {
			ids[name+"="+version] = checksum
		}
		name, version, checksum = "", "", ""
	}
	sc := bufio.NewScanner(r)
	// Alpine community packages such as rocq have provides lines over 64 KiB.
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		line := sc.Text()
		switch {
		case line == "":
			flush()
		case strings.HasPrefix(line, "P:"):
			name = line[2:]
		case strings.HasPrefix(line, "V:"):
			version = line[2:]
		case strings.HasPrefix(line, "C:"):
			checksum = line[2:]
		}
	}
	flush()
	return ids, sc.Err()
}

// archiveCacheName is apk's cache file name: name-version.<first 4 bytes of the decoded C:
// identity, hex>.apk. The identity is Q1 followed by base64 of a SHA-1 digest.
func archiveCacheName(name, version, checksum string) (string, error) {
	if !strings.HasPrefix(checksum, "Q1") {
		return "", fmt.Errorf("unsupported APK identity for %s-%s", name, version)
	}
	raw, err := base64.StdEncoding.DecodeString(checksum[2:])
	if err != nil || len(raw) < 4 {
		return "", fmt.Errorf("invalid APK identity for %s-%s", name, version)
	}
	return name + "-" + version + "." + hex.EncodeToString(raw[:4]) + ".apk", nil
}
