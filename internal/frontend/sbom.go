package frontend

import (
	"context"
	"fmt"

	"github.com/abihf/cbuild/internal/pipeline"
	"github.com/abihf/cbuild/internal/spec"
	"github.com/moby/buildkit/client/llb"
	"github.com/moby/buildkit/client/llb/sourceresolver"
	exptypes "github.com/moby/buildkit/exporter/containerimage/exptypes"
	"github.com/moby/buildkit/frontend/attestations/sbom"
	"github.com/moby/buildkit/frontend/gateway/client"
	"github.com/moby/buildkit/solver/result"
)

// sbomSources returns the materialized states of marked sources, keyed by a
// bounded ID from the 1-based YAML position so scanner mount names stay safe.
func sbomSources(sources []spec.Source, lowered map[string]pipeline.Input) map[string]llb.State {
	extras := make(map[string]llb.State)
	for i, src := range sources {
		if src.SBOM {
			extras[fmt.Sprintf("source-%d", i+1)] = lowered[src.Name].State
		}
	}
	return extras
}

// attachSBOM scans the final image root with the marked sources as extras and
// attaches the SPDX bundle to each exporter platform of res.
func attachSBOM(ctx context.Context, gw client.Client, req *Request, core llb.State, extras map[string]llb.State, res *client.Result) error {
	scanner, err := sbom.CreateSBOMScanner(ctx, gw, req.SBOM.Generator, req.ScannerPlatform, sourceresolver.Opt{
		ImageOpt: &sourceresolver.ResolveImageOpt{
			ResolveMode: req.ResolveMode,
			Platform:    &req.ScannerPlatform,
		},
	}, req.SBOM.Parameters)
	if err != nil {
		return fmt.Errorf("resolve sbom scanner %s: %w", req.SBOM.Generator, err)
	}
	ps, err := exptypes.ParsePlatforms(res.Metadata)
	if err != nil {
		return fmt.Errorf("read exporter platforms: %w", err)
	}
	for _, p := range ps.Platforms {
		att, err := scanner(ctx, p.ID, core, extras)
		if err != nil {
			return fmt.Errorf("generate sbom for %s: %w", p.ID, err)
		}
		attSolve, err := result.ConvertAttestation(&att, func(st *llb.State) (client.Reference, error) {
			def, err := st.Marshal(ctx)
			if err != nil {
				return nil, fmt.Errorf("marshal sbom graph: %w", err)
			}
			solved, err := gw.Solve(ctx, client.SolveRequest{Definition: def.ToPB(), CacheImports: req.CacheImports})
			if err != nil {
				return nil, fmt.Errorf("solve sbom graph: %w", err)
			}
			return solved.SingleRef()
		})
		if err != nil {
			return fmt.Errorf("convert sbom attestation for %s: %w", p.ID, err)
		}
		res.AddAttestation(p.ID, *attSolve)
	}
	return nil
}
