package frontend

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/abihf/cbuild/internal/image"
	"github.com/abihf/cbuild/internal/inputs"
	"github.com/abihf/cbuild/internal/pipeline"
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
		root, err = inputs.Runtime(s.Contents.Repositories, s.Contents.Keyring, s.Contents.Packages, req.APKRefresh)
		if err != nil {
			return nil, fmt.Errorf("prepare runtime packages: %w", err)
		}
	}

	sources := make(map[string]llb.State)
	results := make(map[string]llb.State, len(s.Contents.Builds))
	for _, b := range s.Contents.Builds {
		toolchain := inputs.Bootstrap()
		if len(b.Contents.Packages) != 0 {
			toolchain, err = inputs.Stage(toolchain, s.Contents.Repositories, s.Contents.Keyring, b.Contents.Packages, req.APKRefresh)
			if err != nil {
				return nil, fmt.Errorf("prepare build %q packages: %w", b.Name, err)
			}
		}
		stage := toolchain
		for _, source := range b.Contents.Files {
			key := source.URL + "\x00" + source.Checksum
			state, ok := sources[key]
			if !ok {
				state, err = inputs.GitSource(source)
				if err != nil {
					return nil, fmt.Errorf("build %q source %q: %w", b.Name, source.URL, err)
				}
				sources[key] = state
			}
			stage = stage.File(llb.Copy(state, "/", source.Path, &llb.CopyInfo{
				CopyDirContentsOnly: true,
				CreateDestPath:      true,
				ChownOpt: &llb.ChownOpt{
					User:  &llb.UserOpt{UID: source.UID},
					Group: &llb.UserOpt{UID: source.GID},
				},
			}))
		}
		selectToolchain := func(packages []string) (llb.State, error) {
			return inputs.Selected(toolchain, s.Contents.Repositories, s.Contents.Keyring, packages, req.APKRefresh)
		}
		result, err := pipeline.Lower(stage, toolchain, selectToolchain, b, req.Vars)
		if err != nil {
			return nil, fmt.Errorf("lower build %q: %w", b.Name, err)
		}
		results[b.Name] = result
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
	def, err := root.Marshal(ctx, llb.Platform(req.Platform), llb.WithCustomName("cbuild: "+s.Name))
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
