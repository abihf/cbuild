package pipeline

import (
	"context"
	"testing"

	"github.com/abihf/cbuild/internal/spec"
	"github.com/moby/buildkit/client/llb"
)

func TestPipelineStepNames(t *testing.T) {
	state, err := Lower(llb.Scratch(), spec.Build{
		Name: "app", WorkDir: "/work", Pipeline: []spec.Step{{Name: "compile app", Runs: "true"}},
	}, nil, "")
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
		t.Fatal("missing pipeline name")
	}
}

func TestLowerImportMountConflicts(t *testing.T) {
	for _, tc := range []struct {
		name    string
		imports []spec.Import
		wantErr bool
	}{
		{name: "ordinary work-dir child allowed", imports: []spec.Import{{From: "deps", Source: "/src", Target: "/work/deps"}}},
		{name: "overlapping imports rejected", imports: []spec.Import{{From: "deps", Source: "/one", Target: "/deps"}, {From: "deps", Source: "/two", Target: "/deps/child"}}, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := spec.Build{Name: "build", WorkDir: "/work", Pipeline: []spec.Step{{Name: "step", Runs: "true", Imports: tc.imports}}}
			_, err := Lower(llb.Scratch(), b, map[string]Input{"deps": {State: llb.Scratch()}}, "")
			if (err != nil) != tc.wantErr {
				t.Fatalf("Lower error = %v, wantErr %t", err, tc.wantErr)
			}
		})
	}
}
