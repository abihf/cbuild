// Package pipeline lowers build steps to gateway-independent BuildKit LLB.
package pipeline

import (
	"crypto/sha256"
	"fmt"
	"path"
	"sort"
	"strings"

	"github.com/abihf/cbuild/internal/spec"
	"github.com/moby/buildkit/client/llb"
	"github.com/moby/buildkit/solver/pb"
)

const (
	filesMount = "/__cbuild_files"
	globsMount = "/__cbuild_globs"
	priorMount = "/__cbuild_prior"

	// GlobsManifestPath is the NUL-delimited sorted manifest available to
	// selective scripts when cache-key.globs is nonempty.
	GlobsManifestPath = globsMount + "/manifest"
)

// Lower appends a build pipeline to stage. toolchain is the trusted default
// toolchain and must provide /bin/sh, find, and sort -z for glob manifests;
// selectToolchain resolves explicit per-step package selections. vars contains
// effective declared variables (after build-arg overrides).
func Lower(stage, toolchain llb.State, selectToolchain func([]string) (llb.State, error), b spec.Build, vars map[string]string, results map[string]llb.State, cacheNamespace string) (llb.State, error) {
	workDir := b.WorkDir
	if workDir == "" {
		workDir = "/"
	}
	for _, step := range b.Pipeline {
		if err := validateImports(b.WorkDir, step, step.CacheKey != nil); err != nil {
			return llb.Scratch(), fmt.Errorf("step %q: %w", step.Name, err)
		}
		for _, imp := range step.Imports {
			if _, ok := results[imp.From]; !ok {
				return llb.Scratch(), fmt.Errorf("step %q: import from build %q has no resolved result", step.Name, imp.From)
			}
		}
		if step.CacheKey == nil {
			continue
		}
		if err := validateSelectivePaths(b.WorkDir, step); err != nil {
			return llb.Scratch(), fmt.Errorf("step %q: %w", step.Name, err)
		}
		if err := validateNameGlobs(step.CacheKey.Globs); err != nil {
			return llb.Scratch(), fmt.Errorf("step %q: %w", step.Name, err)
		}
	}
	current := stage
	for _, step := range b.Pipeline {
		if step.CacheKey == nil {
			current = ordinary(current, step, b.Environment, vars, workDir, b.Name, results, cacheNamespace)
			continue
		}
		next, err := selective(current, toolchain, selectToolchain, step, b.Environment, vars, workDir, b.Name, results, cacheNamespace)
		if err != nil {
			return llb.Scratch(), fmt.Errorf("step %q: %w", step.Name, err)
		}
		current = next
	}
	return current, nil
}

func ordinary(stage llb.State, step spec.Step, buildEnv, vars map[string]string, workDir, buildName string, results map[string]llb.State, cacheNamespace string) llb.State {
	opts := []llb.RunOption{
		llb.WithCustomName("cbuild: " + step.Name),
		llb.Args([]string{"sh", "-c", "set -eux -o pipefail\n" + step.Runs}),
		llb.Dir(workDir),
		llb.Network(networkMode(step.Network)),
	}
	opts = addEnvironment(opts, buildEnv, vars)
	opts = addImports(opts, step.Imports, results)
	opts = addCaches(opts, step.Caches, buildName, step.Name, cacheNamespace)
	return stage.Run(opts...).Root()
}

func selective(stage, toolchain llb.State, selectToolchain func([]string) (llb.State, error), step spec.Step, buildEnv, vars map[string]string, workDir, buildName string, results map[string]llb.State, cacheNamespace string) (llb.State, error) {
	key := step.CacheKey
	for _, name := range key.Vars {
		if _, ok := vars[name]; !ok {
			return llb.Scratch(), fmt.Errorf("selects unknown variable %q", name)
		}
	}
	selected := toolchain
	if key.Packages != nil {
		if selectToolchain == nil {
			return llb.Scratch(), fmt.Errorf("package selection requires a toolchain selector")
		}
		var err error
		selected, err = selectToolchain(key.Packages)
		if err != nil {
			return llb.Scratch(), fmt.Errorf("select toolchain packages: %w", err)
		}
	}

	files := llb.Scratch()
	if key.Files == nil {
		files = files.File(llb.Copy(stage, workDir, "/", &llb.CopyInfo{CopyDirContentsOnly: true}))
	} else if len(key.Files) != 0 {
		files = files.File(llb.Copy(stage, workDir, "/", &llb.CopyInfo{
			CopyDirContentsOnly: true,
			IncludePatterns:     key.Files,
		}))
	}

	globs := llb.Scratch()
	hasGlobs := len(key.Globs) != 0
	if hasGlobs {
		producer := namesScript(key.Globs, workDir)
		produced := toolchain.Run(
			llb.Args([]string{"sh", "-c", producer}),
			llb.WithCustomName("cbuild: "+step.Name+" (select globs)"),
			llb.Network(llb.NetModeNone),
			llb.AddMount("/input", stage, llb.Readonly),
			llb.AddMount("/out", llb.Scratch()),
		)
		globs = produced.GetMount("/out")
	}
	optsImports := addImports(nil, step.Imports, results)

	work := shellQuote(workDir)
	copyIn := "mkdir -p " + work + "; cp -a " + filesMount + "/. " + work + "/"
	if key.Files != nil && len(key.Files) == 0 {
		// Empty declared file selections deliberately project no prior files.
		copyIn = "mkdir -p " + work
	}
	run := "set -eux -o pipefail\n" + copyIn + "\n" + step.Runs
	opts := []llb.RunOption{
		llb.WithCustomName("cbuild: " + step.Name),
		llb.Args([]string{"sh", "-c", run}),
		llb.Dir(workDir),
		llb.Network(networkMode(step.Network)),
		llb.AddMount(filesMount, files, llb.Readonly, llb.ContentCache(llb.MountContentCacheOn)),
	}
	if hasGlobs {
		opts = append(opts, llb.AddMount(globsMount, globs, llb.Readonly, llb.ContentCache(llb.MountContentCacheOn)))
	}
	opts = addEnvironment(opts, buildEnv, selectedVars(key.Vars, vars))
	opts = append(opts, optsImports...)
	opts = addCaches(opts, step.Caches, buildName, step.Name, cacheNamespace)
	result := selected.Run(opts...).Root()

	current := stage
	for _, out := range step.Outputs {
		current = current.File(llb.Rm(out.Target, llb.WithAllowNotFound(true)), llb.WithCustomName("cbuild: "+step.Name+" (outputs)"))
		current = current.File(llb.Copy(result, out.Source, out.Target,
			&llb.CopyInfo{CreateDestPath: true}, llb.WithUIDGID(out.UID, out.GID)), llb.WithCustomName("cbuild: "+step.Name+" (outputs)"))
	}
	return current, nil
}

func selectedVars(names []string, vars map[string]string) map[string]string {
	if names == nil {
		return vars
	}
	out := make(map[string]string, len(names))
	for _, name := range names {
		if value, ok := vars[name]; ok {
			out[name] = value
		}
	}
	return out
}

func addEnvironment(opts []llb.RunOption, buildEnv, vars map[string]string) []llb.RunOption {
	// Build environment is added first; selected YAML vars intentionally win
	// when both define the same name.
	for _, values := range []map[string]string{buildEnv, vars} {
		names := make([]string, 0, len(values))
		for name := range values {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			opts = append(opts, llb.AddEnv(name, values[name]))
		}
	}
	return opts
}

func addCaches(opts []llb.RunOption, caches []spec.Cache, buildName, stepName, namespace string) []llb.RunOption {
	for _, cache := range caches {
		var key []string
		if cache.ID == "" {
			key = []string{buildName, stepName, cache.Path}
		} else {
			key = []string{"named-cache-v1", namespace, cache.ID}
		}
		id := fmt.Sprintf("cbuild-%x", sha256.Sum256([]byte(strings.Join(key, "\x00"))))
		opts = append(opts, llb.AddMount(cache.Path, llb.Scratch(), llb.AsPersistentCacheDir(id, llb.CacheMountShared)))
	}
	return opts
}

func addImports(opts []llb.RunOption, imports []spec.Import, results map[string]llb.State) []llb.RunOption {
	for _, imp := range imports {
		opts = append(opts, llb.AddMount(imp.Target, results[imp.From], llb.SourcePath(imp.Source), llb.Readonly, llb.ContentCache(llb.MountContentCacheOn)))
	}
	return opts
}

func validateImports(workDir string, step spec.Step, selective bool) error {
	paths := make([]string, 0, len(step.Imports))
	reserved := []string{filesMount, globsMount, priorMount}
	for _, imp := range step.Imports {
		for _, p := range []string{imp.Source, imp.Target} {
			if !path.IsAbs(p) || path.Clean(p) != p || p == "/" {
				return fmt.Errorf("import path %q must be a clean absolute non-root path", p)
			}
		}
		if workDir != "" && workDir != "/" {
			conflicts := overlaps(imp.Target, workDir)
			if !selective {
				target, dir := path.Clean(imp.Target), path.Clean(workDir)
				conflicts = target == dir || strings.HasPrefix(dir, target+"/")
			}
			if conflicts {
				return fmt.Errorf("import target %q overlaps work-dir %q", imp.Target, workDir)
			}
		}
		for _, cache := range step.Caches {
			if overlaps(imp.Target, cache.Path) {
				return fmt.Errorf("import target %q overlaps cache mount %q", imp.Target, cache.Path)
			}
		}
		for _, out := range step.Outputs {
			if overlaps(imp.Target, out.Source) {
				return fmt.Errorf("import target %q overlaps output source %q", imp.Target, out.Source)
			}
		}
		for _, prev := range paths {
			if overlaps(imp.Target, prev) {
				return fmt.Errorf("import targets %q and %q overlap", prev, imp.Target)
			}
		}
		for _, r := range reserved {
			if overlaps(imp.Target, r) {
				return fmt.Errorf("import target %q overlaps reserved pipeline mount %q", imp.Target, r)
			}
		}
		paths = append(paths, imp.Target)
	}
	return nil
}

func networkMode(enabled bool) pb.NetMode {
	if enabled {
		return llb.NetModeSandbox
	}
	return llb.NetModeNone
}

func validateSelectivePaths(workDir string, step spec.Step) error {
	if workDir == "" || workDir == "/" || !path.IsAbs(workDir) || path.Clean(workDir) != workDir {
		return fmt.Errorf("selective steps require an explicit clean, absolute, non-root build work-dir")
	}
	caches := make([]string, 0, len(step.Caches))
	for _, cache := range step.Caches {
		for _, prev := range caches {
			if overlaps(cache.Path, prev) {
				return fmt.Errorf("cache mounts %q and %q overlap", prev, cache.Path)
			}
		}
		if overlaps(cache.Path, workDir) {
			return fmt.Errorf("cache mount %q overlaps selective work-dir %q", cache.Path, workDir)
		}
		for _, out := range step.Outputs {
			if overlaps(cache.Path, out.Source) {
				return fmt.Errorf("cache mount %q overlaps output source %q", cache.Path, out.Source)
			}
		}
		caches = append(caches, cache.Path)
	}
	reserved := []string{filesMount, globsMount, priorMount}
	paths := append([]string{workDir}, caches...)
	for _, out := range step.Outputs {
		paths = append(paths, out.Source, out.Target)
	}
	for _, p := range paths {
		for _, r := range reserved {
			if overlaps(p, r) {
				return fmt.Errorf("path %q overlaps reserved pipeline mount %q", p, r)
			}
		}
	}
	return nil
}

func overlaps(a, b string) bool {
	a, b = path.Clean(a), path.Clean(b)
	return a == b || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}

func validateNameGlobs(patterns []string) error {
	for _, pattern := range patterns {
		if strings.ContainsAny(pattern, "[]") {
			return fmt.Errorf("names-only glob %q uses unsupported character classes; '[' and ']' are not supported", pattern)
		}
	}
	return nil
}

// namesScript emits sorted stage-root paths, NUL-delimited. Matching is
// component-aware: wildcards operate within one path component and ** consumes
// zero or more complete components. LC_ALL=C makes ? match one filename byte.
func namesScript(patterns []string, workDir string) string {
	matcher := `match_components() {
  local pat="$1" name="$2" phead prest nhead nrest
  pat=${pat#/}; name=${name#/}
  if [ -z "$pat" ] && [ -z "$name" ]; then return 0; fi
  [ -n "$pat" ] || return 1
  case "$pat" in */*) phead=${pat%%/*}; prest=${pat#*/};; *) phead=$pat; prest=;; esac
  if [ "$phead" = "**" ]; then
    match_components "$prest" "$name" && return 0
    [ -n "$name" ] || return 1
    case "$name" in */*) nrest=${name#*/};; *) nrest=;; esac
    match_components "$pat" "$nrest"
  else
    [ -n "$name" ] || return 1
    case "$name" in */*) nhead=${name%%/*}; nrest=${name#*/};; *) nhead=$name; nrest=;; esac
    case "$nhead" in $phead) match_components "$prest" "$nrest";; *) return 1;; esac
  fi
	}`
	var script strings.Builder
	script.WriteString("set -eu\nexport LC_ALL=C\nmkdir -p /out\n: > /out/raw\n")
	for _, p := range patterns {
		base := ""
		if !strings.HasPrefix(p, "/") {
			base = workDir
		} else {
			p = strings.TrimPrefix(p, "/")
		}
		script.WriteString("find /input -exec /bin/sh -c ")
		script.WriteString(shellQuote(matcher + `
base=$1
pattern=$2
shift 2
for file do
  stage_path=${file#/input}
  if [ -n "$base" ]; then
    case "$stage_path" in
      "$base") rel=;;
      "$base"/*) rel=${stage_path#"$base"/};;
      *) continue;;
    esac
  else
    rel=${stage_path#/}
  fi
  if match_components "$pattern" "$rel"; then
    [ -n "$stage_path" ] || stage_path=/
    printf '%s\0' "$stage_path" >> /out/raw
  fi
done
:`))
		script.WriteString(" sh ")
		script.WriteString(shellQuote(base))
		script.WriteByte(' ')
		script.WriteString(shellQuote(p))
		script.WriteString(" {} +\n")
	}
	script.WriteString("LC_ALL=C sort -zu /out/raw > /out/manifest\nrm /out/raw\n")
	return script.String()
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
}
