package frontend

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/abihf/cbuild/internal/image"
	"github.com/abihf/cbuild/internal/inputs"
	"github.com/abihf/cbuild/internal/pipeline"
	"github.com/abihf/cbuild/internal/spec"
	"github.com/moby/buildkit/client/llb"
	exptypes "github.com/moby/buildkit/exporter/containerimage/exptypes"
	"github.com/moby/buildkit/frontend/gateway/client"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
)

// Build loads the request, lowers every named source and build to LLB, and returns
// the assembled image root and OCI config to the gateway exporter.
func Build(ctx context.Context, gw client.Client) (*client.Result, error) {
	req, err := Load(ctx, gw)
	if err != nil {
		return nil, err
	}
	s := req.Spec
	bootstrap := inputs.Bootstrap()
	root := llb.Scratch()
	if len(s.Contents.Packages) != 0 {
		root, err = inputs.Runtime(ctx, gw, req.CacheImports, s.Contents.Repositories, s.Contents.Keyring, s.Contents.Packages, req.APKRefresh)
		if err != nil {
			return nil, fmt.Errorf("prepare runtime packages: %w", err)
		}
	}

	// lowered holds every source and every lowered build; copies and imports read from it.
	lowered := make(map[string]pipeline.Input, len(s.Contents.Sources)+len(s.Contents.Builds))
	for _, src := range s.Contents.Sources {
		state, file, err := inputs.FileSource(src)
		if err != nil {
			return nil, fmt.Errorf("source %q: %w", src.Name, err)
		}
		in := pipeline.Input{State: state}
		if file != "/" {
			in.File = file
		}
		lowered[src.Name] = in
	}

	builds := make(map[string]spec.Build, len(s.Contents.Builds))
	for _, b := range s.Contents.Builds {
		builds[b.Name] = b
	}
	visiting := make(map[string]int, len(builds))
	var buildStack []string
	var lowerBuild func(string) error
	lowerBuild = func(name string) error {
		if _, ok := lowered[name]; ok {
			return nil
		}
		if start, ok := visiting[name]; ok {
			return fmt.Errorf("build cycle: %s", strings.Join(append(append([]string(nil), buildStack[start:]...), name), " -> "))
		}
		b, ok := builds[name]
		if !ok {
			return fmt.Errorf("reference to missing build %q", name)
		}
		visiting[name] = len(buildStack)
		buildStack = append(buildStack, name)
		defer func() {
			delete(visiting, name)
			buildStack = buildStack[:len(buildStack)-1]
		}()
		for _, dep := range buildDependencies(b) {
			if _, isBuild := builds[dep]; !isBuild {
				continue
			}
			if err := lowerBuild(dep); err != nil {
				return fmt.Errorf("build %q: %w", b.Name, err)
			}
		}
		stage := inputs.Bootstrap()
		if len(b.Contents.Packages) != 0 {
			stage, err = inputs.Stage(ctx, gw, req.CacheImports, stage, s.Contents.Repositories, s.Contents.Keyring, b.Contents.Packages, req.APKRefresh)
			if err != nil {
				return fmt.Errorf("prepare build %q packages: %w", b.Name, err)
			}
		}
		result, err := pipeline.Lower(stage, b, lowered, s.Image)
		if err != nil {
			return fmt.Errorf("lower build %q: %w", b.Name, err)
		}
		lowered[b.Name] = pipeline.Input{State: result}
		return nil
	}
	for _, b := range s.Contents.Builds {
		if err := lowerBuild(b.Name); err != nil {
			return nil, err
		}
	}

	// Runtime copies follow packages and precede build outputs, paths and accounts.
	for i, c := range s.Contents.Copy {
		from, ok := lowered[c.From]
		if !ok {
			return nil, fmt.Errorf("contents copy %d: unknown source or build %q", i, c.From)
		}
		root, err = pipeline.Copy(root, from, c, "cbuild: copy "+c.Target)
		if err != nil {
			return nil, fmt.Errorf("contents copy %d: %w", i, err)
		}
	}

	results := make(map[string]llb.State, len(s.Contents.Builds))
	for _, b := range s.Contents.Builds {
		results[b.Name] = lowered[b.Name].State
	}
	root, config, err := image.Assemble(root, results, s, bootstrap)
	if err != nil {
		return nil, fmt.Errorf("assemble runtime image: %w", err)
	}
	imageConfig := ocispecs.Image{
		Platform: req.Platform,
		Config: ocispecs.ImageConfig{
			User: config.User, Env: config.Env, WorkingDir: config.WorkingDir,
			Entrypoint: config.Entrypoint, Cmd: config.Cmd, ExposedPorts: config.ExposedPorts,
		},
		RootFS: ocispecs.RootFS{Type: "layers"},
	}
	configJSON, err := json.Marshal(imageConfig)
	if err != nil {
		return nil, fmt.Errorf("encode OCI image config: %w", err)
	}
	def, err := root.Marshal(ctx, llb.Platform(req.Platform))
	if err != nil {
		return nil, fmt.Errorf("marshal image graph: %w", err)
	}
	solved, err := gw.Solve(ctx, client.SolveRequest{
		Definition: def.ToPB(), Evaluate: true, CacheImports: req.CacheImports,
	})
	if err != nil {
		return nil, fmt.Errorf("solve image graph: %w", err)
	}
	ref, err := solved.SingleRef()
	if err != nil {
		return nil, fmt.Errorf("get image root reference: %w", err)
	}
	result := client.NewResult()
	result.SetRef(ref)
	result.AddMeta(exptypes.ExporterImageConfigKey, configJSON)
	// Without marked sources, BuildKit's native processor scans the final image.
	if req.SBOM != nil {
		if extras := sbomSources(s.Contents.Sources, lowered); len(extras) > 0 {
			if err := attachSBOM(ctx, gw, req, root, extras, result); err != nil {
				return nil, err
			}
		}
	}
	return result, nil
}

// buildDependencies returns the names a build reads from, through copy steps and imports.
func buildDependencies(b spec.Build) []string {
	var deps []string
	for _, step := range b.Pipeline {
		if step.Copy != nil {
			deps = append(deps, step.Copy.From)
		}
		for _, imp := range step.Imports {
			deps = append(deps, imp.From)
		}
	}
	return deps
}
