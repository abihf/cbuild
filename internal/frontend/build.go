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

// Build loads the request, lowers every named build to LLB, and returns the
// assembled image root and OCI config to the gateway exporter.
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

	// sources memoizes materialized file sources shared by the root and every build.
	type fileSource struct {
		state llb.State
		from  string
	}
	sources := make(map[string]fileSource)
	copySources := func(dst llb.State, files []spec.Source, owner string) (llb.State, error) {
		for i, source := range files {
			key := fmt.Sprintf("%s\x00%s\x00%s\x00%t\x00%s", source.URL, source.Checksum, source.Extract, source.KeepGitDir, source.Mode)
			src, ok := sources[key]
			if !ok {
				state, from, err := inputs.FileSource(source)
				if err != nil {
					return llb.Scratch(), fmt.Errorf("%s files[%d]: %w", owner, i, err)
				}
				src = fileSource{state: state, from: from}
				sources[key] = src
			}
			dst = dst.File(llb.Copy(src.state, src.from, source.Path, &llb.CopyInfo{
				CopyDirContentsOnly: true,
				CreateDestPath:      true,
				ChownOpt: &llb.ChownOpt{
					User:  &llb.UserOpt{UID: source.UID},
					Group: &llb.UserOpt{UID: source.GID},
				},
			}), llb.WithCustomName("cbuild: "+source.URL))
		}
		return dst, nil
	}
	root, err = copySources(root, s.Contents.Files, "contents")
	if err != nil {
		return nil, err
	}

	results := make(map[string]llb.State, len(s.Contents.Builds))
	builds := make(map[string]spec.Build, len(s.Contents.Builds))
	for _, b := range s.Contents.Builds {
		builds[b.Name] = b
	}
	visiting := make(map[string]int, len(builds))
	var buildStack []string
	var lowerBuild func(string) (llb.State, error)
	lowerBuild = func(name string) (llb.State, error) {
		if result, ok := results[name]; ok {
			return result, nil
		}
		if start, ok := visiting[name]; ok {
			return llb.Scratch(), fmt.Errorf("import cycle: %s", strings.Join(append(append([]string(nil), buildStack[start:]...), name), " -> "))
		}
		b, ok := builds[name]
		if !ok {
			return llb.Scratch(), fmt.Errorf("import references missing build %q", name)
		}
		visiting[name] = len(buildStack)
		buildStack = append(buildStack, name)
		defer func() {
			delete(visiting, name)
			buildStack = buildStack[:len(buildStack)-1]
		}()
		for _, step := range b.Pipeline {
			for _, imp := range step.Imports {
				if _, err := lowerBuild(imp.From); err != nil {
					return llb.Scratch(), fmt.Errorf("build %q step %q import from %q: %w", b.Name, step.Name, imp.From, err)
				}
			}
		}
		toolchain := inputs.Bootstrap()
		if len(b.Contents.Packages) != 0 {
			toolchain, err = inputs.Stage(ctx, gw, req.CacheImports, toolchain, s.Contents.Repositories, s.Contents.Keyring, b.Contents.Packages, req.APKRefresh)
			if err != nil {
				return llb.Scratch(), fmt.Errorf("prepare build %q packages: %w", b.Name, err)
			}
		}
		stage, err := copySources(toolchain, b.Contents.Files, fmt.Sprintf("build %q", b.Name))
		if err != nil {
			return llb.Scratch(), err
		}
		selectToolchain := func(packages []string) (llb.State, error) {
			return inputs.Selected(toolchain, s.Contents.Repositories, s.Contents.Keyring, packages, req.APKRefresh)
		}
		result, err := pipeline.Lower(stage, toolchain, selectToolchain, b, req.Vars, results, s.Image)
		if err != nil {
			return llb.Scratch(), fmt.Errorf("lower build %q: %w", b.Name, err)
		}
		results[b.Name] = result
		return result, nil
	}
	for _, b := range s.Contents.Builds {
		if _, err := lowerBuild(b.Name); err != nil {
			return nil, err
		}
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
	return result, nil
}
