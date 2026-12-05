package pipeline

import (
	"context"
	"testing"

	"github.com/abihf/cbuild/internal/spec"
	"github.com/moby/buildkit/client/llb"
)

func TestPipelineStepNames(t *testing.T) {
	for _, selective := range []bool{false, true} {
		step := spec.Step{Name: "compile app", Runs: "true"}
		if selective {
			step.CacheKey = &spec.CacheKey{}
			step.Outputs = []spec.Output{{Source: "/work/out", Target: "/out"}}
		}
		state, err := Lower(llb.Scratch(), llb.Scratch(), nil, spec.Build{
			Name: "app", WorkDir: "/work", Pipeline: []spec.Step{step},
		}, nil, nil, "")
		if err != nil {
			t.Fatal(err)
		}
		def, err := state.Marshal(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, meta := range def.Metadata {
			if meta.Description["llb.customname"] == "cbuild: compile app" {
				found = true
			}
		}
		if !found {
			t.Fatalf("selective=%t: missing pipeline name", selective)
		}
	}
}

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
			_, err := Lower(llb.Scratch(), llb.Scratch(), nil, b, nil, nil, "")
			if err == nil {
				t.Fatal("Lower accepted unsafe selective paths")
			}
		})
	}
}

func TestLowerImportMountConflicts(t *testing.T) {
	for _, tc := range []struct {
		name      string
		selective bool
		imports   []spec.Import
		wantErr   bool
	}{
		{name: "ordinary work-dir child allowed", imports: []spec.Import{{From: "deps", Source: "/src", Target: "/work/deps"}}},
		{name: "selective work-dir child rejected", selective: true, imports: []spec.Import{{From: "deps", Source: "/src", Target: "/work/deps"}}, wantErr: true},
		{name: "overlapping imports rejected", imports: []spec.Import{{From: "deps", Source: "/one", Target: "/deps"}, {From: "deps", Source: "/two", Target: "/deps/child"}}, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			step := spec.Step{Name: "step", Runs: "true", Imports: tc.imports}
			if tc.selective {
				step.CacheKey = &spec.CacheKey{}
			}
			b := spec.Build{Name: "build", WorkDir: "/work", Pipeline: []spec.Step{step}}
			_, err := Lower(llb.Scratch(), llb.Scratch(), nil, b, nil, map[string]llb.State{"deps": llb.Scratch()}, "")
			if (err != nil) != tc.wantErr {
				t.Fatalf("Lower error = %v, wantErr %t", err, tc.wantErr)
			}
		})
	}
}
