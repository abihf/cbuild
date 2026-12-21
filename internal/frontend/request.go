// Package frontend contains the BuildKit gateway request handling shared by
// the executable frontend and its graph implementation.
package frontend

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/abihf/cbuild/internal/spec"
	"github.com/containerd/platforms"
	"github.com/moby/buildkit/frontend/dockerui"
	"github.com/moby/buildkit/frontend/gateway/client"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
)

// APKRefreshArg is deliberately separate from declared spec variables: callers
// pass it to APK resolution as a cache input, not as a YAML interpolation.
const APKRefreshArg = "CBUILD_APK_REFRESH"

type Request struct {
	Spec         *spec.Spec
	Platform     ocispecs.Platform
	APKRefresh   string
	CacheImports []client.CacheOptionsEntry
	// SBOM is the requested scanner, nil when no SBOM was requested.
	SBOM            *dockerui.SBOM
	ScannerPlatform ocispecs.Platform
	ResolveMode     string
}

// Load reads the YAML named by BuildKit's "filename" frontend option (default
// Dockerfile), resolves declared build args, and validates the single target
// platform supported by cbuild v1.
func Load(ctx context.Context, gw client.Client) (*Request, error) {
	ui, err := dockerui.NewClient(gw)
	if err != nil {
		return nil, fmt.Errorf("invalid BuildKit request: %w", err)
	}
	source, err := ui.ReadEntrypoint(ctx, "yaml")
	if err != nil {
		return nil, fmt.Errorf("load build definition: %w", err)
	}
	decoded, err := spec.Decode(source.Data)
	if err != nil {
		return nil, fmt.Errorf("decode %s: %w", source.Filename, err)
	}

	opts := ui.BuildOpts().Opts
	platform, err := requestPlatform(ui.BuildOpts(), opts)
	if err != nil {
		return nil, err
	}
	args := make(map[string]string, len(decoded.Vars))
	for name := range decoded.Vars {
		if value, ok := opts["build-arg:"+name]; ok {
			args[name] = value
		}
	}
	resolved, _, err := decoded.Resolve(args)
	if err != nil {
		return nil, fmt.Errorf("resolve build args: %w", err)
	}
	req := &Request{
		Spec: resolved, Platform: platform,
		APKRefresh: opts["build-arg:"+APKRefreshArg], CacheImports: ui.CacheImports,
		SBOM: ui.SBOM, ResolveMode: ui.ImageResolveMode.String(),
	}
	if ui.SBOM != nil {
		if len(ui.BuildPlatforms) == 0 {
			return nil, fmt.Errorf("sbom request has no build platform")
		}
		req.ScannerPlatform = ui.BuildPlatforms[0]
	}
	return req, nil
}

func requestPlatform(opts client.BuildOpts, frontendOpts map[string]string) (ocispecs.Platform, error) {
	for _, key := range []string{"multi-platform", "build-arg:BUILDKIT_MULTI_PLATFORM"} {
		if value := frontendOpts[key]; value != "" {
			multi, err := strconv.ParseBool(value)
			if err != nil {
				return ocispecs.Platform{}, fmt.Errorf("invalid %s value %q: %w", key, value, err)
			}
			if multi {
				return ocispecs.Platform{}, fmt.Errorf("cbuild v1 does not support multi-platform builds")
			}
		}
	}
	var target ocispecs.Platform
	if value := frontendOpts["platform"]; value != "" {
		if strings.Contains(value, ",") {
			return target, fmt.Errorf("cbuild v1 accepts exactly one target platform")
		}
		var err error
		target, err = platforms.Parse(value)
		if err != nil {
			return target, fmt.Errorf("invalid target platform %q: %w", value, err)
		}
	} else {
		if len(opts.Workers) > 0 && len(opts.Workers[0].Platforms) > 0 {
			target = opts.Workers[0].Platforms[0]
		} else {
			target = platforms.DefaultSpec()
		}
	}
	target = platforms.Normalize(target)
	if target.OS != "linux" || target.Architecture != "amd64" || target.Variant != "" && target.Variant != "v1" {
		return target, fmt.Errorf("unsupported target platform %s; cbuild v1 supports linux/amd64", platforms.Format(target))
	}
	// Publish the canonical v1 target regardless of the worker's omitted variant.
	target.Variant = "v1"
	return target, nil
}
