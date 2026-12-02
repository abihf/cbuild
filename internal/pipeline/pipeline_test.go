package pipeline

import (
	"testing"

	"github.com/abihf/cbuild/internal/spec"
	"github.com/moby/buildkit/client/llb"
)

func TestLowerRejectsUnsafeSelectivePaths(t *testing.T) {
	for _, tc := range []struct {
		name string
		dir  string
		out  spec.Output
	}{
		{"missing root", "", spec.Output{}},
		{"reserved mount", "/__cbuild_files/child", spec.Output{}},
		{"output reserved mount", "/work", spec.Output{Source: "/work/out", Target: "/__cbuild_prior"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := spec.Build{Name: "build", WorkDir: tc.dir, Pipeline: []spec.Step{{Name: "step", CacheKey: &spec.CacheKey{}, Outputs: []spec.Output{tc.out}}}}
			_, err := Lower(llb.Scratch(), llb.Scratch(), nil, b, nil)
			if err == nil {
				t.Fatal("Lower accepted unsafe selective paths")
			}
		})
	}
}
