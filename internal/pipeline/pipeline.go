// Package pipeline lowers build steps and copies to gateway-independent BuildKit LLB.
package pipeline

import (
	"crypto/sha256"
	"fmt"
	"maps"
	"os"
	"path"
	"sort"
	"strconv"
	"strings"

	"github.com/abihf/cbuild/internal/spec"
	"github.com/moby/buildkit/client/llb"
	"github.com/moby/buildkit/solver/pb"
)

// Input is a materialized filesystem that copies and imports read from. File is
// set when the input is one plain HTTPS file, which is copied by its path.
type Input struct {
	State llb.State
	File  string
}

// Lower appends a build pipeline to stage. inputs maps every source and every
// build that the pipeline reads to its filesystem; callers lower dependencies first.
// cacheNamespace scopes named cache IDs to the image.
func Lower(stage llb.State, b spec.Build, inputs map[string]Input, cacheNamespace string) (llb.State, error) {
	workDir := b.WorkDir
	if workDir == "" {
		workDir = "/"
	}
	current := stage
	for _, step := range b.Pipeline {
		if step.Copy != nil {
			from, ok := inputs[step.Copy.From]
			if !ok {
				return llb.Scratch(), fmt.Errorf("step %q: copy from %q has no resolved input", step.Name, step.Copy.From)
			}
			next, err := Copy(current, from, *step.Copy, "cbuild: "+step.Name)
			if err != nil {
				return llb.Scratch(), fmt.Errorf("step %q: %w", step.Name, err)
			}
			current = next
			continue
		}
		if err := validateImports(b.WorkDir, step); err != nil {
			return llb.Scratch(), fmt.Errorf("step %q: %w", step.Name, err)
		}
		for _, imp := range step.Imports {
			if _, ok := inputs[imp.From]; !ok {
				return llb.Scratch(), fmt.Errorf("step %q: import from build %q has no resolved result", step.Name, imp.From)
			}
		}
		current = run(current, step, b.Environment, workDir, b.Name, inputs, cacheNamespace)
	}
	return current, nil
}

// Copy lowers one copy onto dst. Linked copies (the default) are prepared on an
// empty filesystem and merged over dst; unlinked copies apply directly to dst.
func Copy(dst llb.State, from Input, c spec.Copy, name string) (llb.State, error) {
	tree := from.File == ""
	src := from.File
	if tree {
		src = c.Source
		if src == "" {
			src = "/"
		}
	}
	info := &llb.CopyInfo{
		CopyDirContentsOnly: tree,
		CreateDestPath:      true,
		IncludePatterns:     c.Include,
		ExcludePatterns:     c.Exclude,
		ChownOpt: &llb.ChownOpt{
			User:  &llb.UserOpt{UID: c.UID},
			Group: &llb.UserOpt{UID: c.GID},
		},
	}
	if c.Mode != "" {
		mode, err := strconv.ParseUint(c.Mode, 8, 32)
		if err != nil || mode > 07777 {
			return llb.Scratch(), fmt.Errorf("invalid mode %q", c.Mode)
		}
		info.Mode = &llb.ChmodOpt{Mode: os.FileMode(mode)}
	}
	// fsutil creates missing destination parents with the copy mode and ownership,
	// so an explicit 0640 or a non-root uid would make /usr and /usr/bin unusable.
	// Create missing parents first as root 0755; WithParents leaves existing
	// directories untouched, and buildkit's Mkdir follows symlinks in the root path.
	// A tree copied from "/" is itself a directory: create that target with the
	// requested ownership (without WithParents, so an existing target is kept).
	stage := dst
	linked := c.Link == nil || *c.Link
	if linked {
		stage = llb.Scratch()
	}
	if parent := path.Dir(c.Target); parent != "/" {
		stage = stage.File(llb.Mkdir(parent, 0o755, llb.WithParents(true)), llb.WithCustomName(name))
	}
	if tree && src == "/" {
		stage = stage.File(llb.Mkdir(c.Target, 0o755, llb.WithUIDGID(c.UID, c.GID)), llb.WithCustomName(name))
	}
	stage = stage.File(llb.Copy(from.State, src, c.Target, info), llb.WithCustomName(name))
	if linked {
		return llb.Merge([]llb.State{dst, stage}), nil
	}
	return stage, nil
}

func run(stage llb.State, step spec.Step, buildEnv map[string]string, workDir, buildName string, inputs map[string]Input, cacheNamespace string) llb.State {
	opts := []llb.RunOption{
		llb.WithCustomName("cbuild: " + step.Name),
		llb.Args([]string{"sh", "-c", "set -eux -o pipefail\n" + step.Runs}),
		llb.Dir(workDir),
		llb.Network(networkMode(step.Network)),
	}
	opts = addEnvironment(opts, buildEnv, step.Environment)
	opts = addImports(opts, step.Imports, inputs)
	opts = addCaches(opts, step.Caches, buildName, step.Name, cacheNamespace)
	return stage.Run(opts...).Root()
}

// addEnvironment sets build environment, then step environment for this command only.
func addEnvironment(opts []llb.RunOption, buildEnv, stepEnv map[string]string) []llb.RunOption {
	env := make(map[string]string, len(buildEnv)+len(stepEnv))
	maps.Copy(env, buildEnv)
	maps.Copy(env, stepEnv)
	names := make([]string, 0, len(env))
	for name := range env {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		opts = append(opts, llb.AddEnv(name, env[name]))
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

func addImports(opts []llb.RunOption, imports []spec.Import, inputs map[string]Input) []llb.RunOption {
	for _, imp := range imports {
		opts = append(opts, llb.AddMount(imp.Target, inputs[imp.From].State, llb.SourcePath(imp.Source), llb.Readonly, llb.ContentCache(llb.MountContentCacheOn)))
	}
	return opts
}

func validateImports(workDir string, step spec.Step) error {
	paths := make([]string, 0, len(step.Imports))
	for _, imp := range step.Imports {
		for _, p := range []string{imp.Source, imp.Target} {
			if !path.IsAbs(p) || path.Clean(p) != p || p == "/" {
				return fmt.Errorf("import path %q must be a clean absolute non-root path", p)
			}
		}
		if workDir != "" && workDir != "/" {
			target, dir := path.Clean(imp.Target), path.Clean(workDir)
			if target == dir || strings.HasPrefix(dir, target+"/") {
				return fmt.Errorf("import target %q overlaps work-dir %q", imp.Target, workDir)
			}
		}
		for _, cache := range step.Caches {
			if overlaps(imp.Target, cache.Path) {
				return fmt.Errorf("import target %q overlaps cache mount %q", imp.Target, cache.Path)
			}
		}
		for _, prev := range paths {
			if overlaps(imp.Target, prev) {
				return fmt.Errorf("import targets %q and %q overlap", prev, imp.Target)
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

func overlaps(a, b string) bool {
	a, b = path.Clean(a), path.Clean(b)
	return a == b || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}
