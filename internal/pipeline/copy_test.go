package pipeline

import (
	"bytes"
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/abihf/cbuild/internal/spec"
	"github.com/moby/buildkit/client/llb"
	"github.com/moby/buildkit/solver/pb"
)

// marshalOps marshals st and decodes its operations in definition order.
func marshalOps(t *testing.T, st llb.State) ([][]byte, []*pb.Op) {
	t.Helper()
	def, err := st.Marshal(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var ops []*pb.Op
	for _, raw := range def.Def {
		if len(raw) == 0 {
			continue
		}
		op := &pb.Op{}
		if err := op.UnmarshalVT(raw); err != nil {
			t.Fatal(err)
		}
		ops = append(ops, op)
	}
	return def.Def, ops
}

func fileActions(ops []*pb.Op) []*pb.FileAction {
	var out []*pb.FileAction
	for _, op := range ops {
		if f := op.GetFile(); f != nil {
			out = append(out, f.GetActions()...)
		}
	}
	return out
}

func hasMerge(ops []*pb.Op) bool {
	for _, op := range ops {
		if op.GetMerge() != nil {
			return true
		}
	}
	return false
}

// ownerIDs reads a chown option; a missing owner means root.
func ownerIDs(o *pb.ChownOpt) (uint32, uint32) {
	return o.GetUser().GetByID(), o.GetGroup().GetByID()
}

// testBase is a non-scratch destination, so a linked copy keeps its Merge.
func testBase() llb.State { return llb.Scratch().File(llb.Mkdir("/base", 0o755)) }

func testInput() Input { return Input{State: llb.Scratch().File(llb.Mkdir("/src", 0o755))} }

func TestCopyLinkModes(t *testing.T) {
	yes, no := true, false
	for _, tc := range []struct {
		name      string
		link      *bool
		wantMerge bool
	}{
		{"omitted links", nil, true},
		{"explicit true links", &yes, true},
		{"explicit false applies in place", &no, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, err := Copy(testBase(), testInput(), spec.Copy{Source: "/src", Target: "/app/bin", Link: tc.link}, "cbuild: copy")
			if err != nil {
				t.Fatal(err)
			}
			_, ops := marshalOps(t, st)
			if got := hasMerge(ops); got != tc.wantMerge {
				t.Fatalf("merge = %t, want %t", got, tc.wantMerge)
			}
		})
	}

	omitted, err := Copy(testBase(), testInput(), spec.Copy{Source: "/src", Target: "/app/bin"}, "cbuild: copy")
	if err != nil {
		t.Fatal(err)
	}
	explicit, err := Copy(testBase(), testInput(), spec.Copy{Source: "/src", Target: "/app/bin", Link: &yes}, "cbuild: copy")
	if err != nil {
		t.Fatal(err)
	}
	a, _ := marshalOps(t, omitted)
	b, _ := marshalOps(t, explicit)
	if !slices.EqualFunc(a, b, bytes.Equal) {
		t.Fatal("omitted link and explicit true marshal differently")
	}
}

func TestCopyActionFields(t *testing.T) {
	for _, tc := range []struct {
		name           string
		from           Input
		copy           spec.Copy
		wantSrc        string
		wantDest       string
		wantDirContent bool
		wantInclude    []string
		wantExclude    []string
	}{
		{
			name:           "tree contents with filters",
			from:           testInput(),
			copy:           spec.Copy{Source: "/client", Include: []string{"package*.json"}, Exclude: []string{"node_modules"}, Target: "/app"},
			wantSrc:        "/client",
			wantDest:       "/app",
			wantDirContent: true,
			wantInclude:    []string{"package*.json"},
			wantExclude:    []string{"node_modules"},
		},
		{
			name:           "whole tree from root",
			from:           testInput(),
			copy:           spec.Copy{Target: "/app"},
			wantSrc:        "/",
			wantDest:       "/app",
			wantDirContent: true,
		},
		{
			name:     "plain file renamed by target",
			from:     Input{State: testInput().State, File: "tool-linux"},
			copy:     spec.Copy{Target: "/usr/local/bin/tool"},
			wantSrc:  "/tool-linux", // BuildKit normalizes the file path to absolute
			wantDest: "/usr/local/bin/tool",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, err := Copy(testBase(), tc.from, tc.copy, "cbuild: copy")
			if err != nil {
				t.Fatal(err)
			}
			_, ops := marshalOps(t, st)
			var cp *pb.FileActionCopy
			for _, a := range fileActions(ops) {
				if c := a.GetCopy(); c != nil {
					cp = c
				}
			}
			if cp == nil {
				t.Fatal("no copy action")
			}
			if cp.Src != tc.wantSrc || cp.Dest != tc.wantDest || cp.DirCopyContents != tc.wantDirContent ||
				!slices.Equal(cp.IncludePatterns, tc.wantInclude) || !slices.Equal(cp.ExcludePatterns, tc.wantExclude) {
				t.Fatalf("copy = src %q dest %q dirContents %t include %v exclude %v", cp.Src, cp.Dest, cp.DirCopyContents, cp.IncludePatterns, cp.ExcludePatterns)
			}
		})
	}
}

func TestCopyModeAndOwnership(t *testing.T) {
	yes, no := true, false
	for _, link := range []struct {
		name string
		link *bool
	}{{"linked", &yes}, {"direct", &no}} {
		for _, tc := range []struct {
			name     string
			copy     spec.Copy
			wantMode int32
			wantUID  uint32
			wantGID  uint32
		}{
			{"omitted mode keeps source permissions", spec.Copy{Source: "/src/tool", Target: "/a"}, -1, 0, 0},
			{"explicit zero mode overrides source", spec.Copy{Source: "/src/tool", Target: "/a", Mode: "0000"}, 0, 0, 0},
			{"explicit mode and ids", spec.Copy{Source: "/src/tool", Target: "/a", Mode: "0640", UID: 1000, GID: 2000}, 0o640, 1000, 2000},
		} {
			t.Run(link.name+"/"+tc.name, func(t *testing.T) {
				c := tc.copy
				c.Link = link.link
				st, err := Copy(testBase(), testInput(), c, "cbuild: copy")
				if err != nil {
					t.Fatal(err)
				}
				_, ops := marshalOps(t, st)
				var cp *pb.FileActionCopy
				for _, a := range fileActions(ops) {
					if x := a.GetCopy(); x != nil {
						cp = x
					}
				}
				if cp == nil {
					t.Fatal("no copy action")
				}
				uid, gid := ownerIDs(cp.Owner)
				if cp.Mode != tc.wantMode || uid != tc.wantUID || gid != tc.wantGID {
					t.Fatalf("mode %o owner %d:%d, want mode %o owner %d:%d", cp.Mode, uid, gid, tc.wantMode, tc.wantUID, tc.wantGID)
				}
			})
		}
	}
}

// Parent directories that copy creates are root-owned 0755 regardless of the
// copy's mode and ownership; a tree copied from "/" keeps its requested owner.
func TestCopyCreatesRootOwnedParents(t *testing.T) {
	yes, no := true, false
	for _, link := range []struct {
		name string
		link *bool
	}{{"linked", &yes}, {"direct", &no}} {
		t.Run(link.name, func(t *testing.T) {
			st, err := Copy(testBase(), testInput(), spec.Copy{
				Source: "/src/tool", Target: "/usr/bin/tool", Mode: "0640", UID: 1000, GID: 1000, Link: link.link,
			}, "cbuild: copy")
			if err != nil {
				t.Fatal(err)
			}
			_, ops := marshalOps(t, st)
			dirs := mkdirs(fileActions(ops))
			parent := dirs["/usr/bin"]
			if parent == nil || !parent.MakeParents || parent.Mode != 0o755 {
				t.Fatalf("parent mkdir = %#v", parent)
			}
			if uid, gid := ownerIDs(parent.Owner); uid != 0 || gid != 0 {
				t.Fatalf("parent owner = %d:%d, want root", uid, gid)
			}
		})

		t.Run(link.name+"/tree from root", func(t *testing.T) {
			st, err := Copy(testBase(), testInput(), spec.Copy{
				Source: "/", Target: "/opt/app", UID: 1000, GID: 1000, Link: link.link,
			}, "cbuild: copy")
			if err != nil {
				t.Fatal(err)
			}
			_, ops := marshalOps(t, st)
			dirs := mkdirs(fileActions(ops))
			if parent := dirs["/opt"]; parent == nil || !parent.MakeParents {
				t.Fatalf("parent mkdir = %#v", parent)
			}
			target := dirs["/opt/app"]
			if target == nil || target.MakeParents {
				t.Fatalf("target mkdir = %#v", target)
			}
			if uid, gid := ownerIDs(target.Owner); uid != 1000 || gid != 1000 {
				t.Fatalf("target owner = %d:%d, want 1000:1000", uid, gid)
			}
		})
	}
}

func mkdirs(actions []*pb.FileAction) map[string]*pb.FileActionMkDir {
	out := map[string]*pb.FileActionMkDir{}
	for _, a := range actions {
		if m := a.GetMkdir(); m != nil {
			out[m.Path] = m
		}
	}
	return out
}

func TestStepEnvironmentOverridesBuildForOneCommand(t *testing.T) {
	b := spec.Build{
		Name:        "app",
		WorkDir:     "/work",
		Environment: map[string]string{"A": "build", "B": "build"},
		Pipeline: []spec.Step{
			{Name: "first", Runs: "echo first", Environment: map[string]string{"A": "step"}},
			{Name: "second", Runs: "echo second"},
		},
	}
	st, err := Lower(llb.Scratch(), b, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	_, ops := marshalOps(t, st)
	first, second := execFor(t, ops, "echo first"), execFor(t, ops, "echo second")
	if got := envMap(first.Meta.Env); got["A"] != "step" || got["B"] != "build" {
		t.Fatalf("first step env = %v", got)
	}
	if got := envMap(second.Meta.Env); got["A"] != "build" || got["B"] != "build" {
		t.Fatalf("second step env = %v, want step override gone", got)
	}
}

func execFor(t *testing.T, ops []*pb.Op, marker string) *pb.ExecOp {
	t.Helper()
	for _, op := range ops {
		if e := op.GetExec(); e != nil && strings.Contains(strings.Join(e.Meta.Args, " "), marker) {
			return e
		}
	}
	t.Fatalf("no exec op containing %q", marker)
	return nil
}

func envMap(list []string) map[string]string {
	out := map[string]string{}
	for _, kv := range list {
		k, v, _ := strings.Cut(kv, "=")
		out[k] = v
	}
	return out
}

func cacheIDs(t *testing.T, b spec.Build, namespace string) []string {
	t.Helper()
	st, err := Lower(llb.Scratch(), b, nil, namespace)
	if err != nil {
		t.Fatal(err)
	}
	_, ops := marshalOps(t, st)
	var ids []string
	for _, op := range ops {
		if e := op.GetExec(); e != nil {
			for _, m := range e.Mounts {
				if m.CacheOpt != nil {
					ids = append(ids, m.CacheOpt.ID)
				}
			}
		}
	}
	return ids
}

func TestCacheIDsScopedByNamespaceAndStep(t *testing.T) {
	named := func(build, step string) spec.Build {
		return spec.Build{Name: build, Pipeline: []spec.Step{{Name: step, Runs: "true", Caches: []spec.Cache{{Path: "/cache", ID: "npm"}}}}}
	}
	unnamed := func(build, step string) spec.Build {
		return spec.Build{Name: build, Pipeline: []spec.Step{{Name: step, Runs: "true", Caches: []spec.Cache{{Path: "/cache"}}}}}
	}
	id := func(b spec.Build, namespace string) string {
		ids := cacheIDs(t, b, namespace)
		if len(ids) != 1 {
			t.Fatalf("cache mounts = %v, want one", ids)
		}
		return ids[0]
	}
	if id(named("a", "s1"), "img") != id(named("b", "s2"), "img") {
		t.Error("same named cache in one image should share an ID across builds")
	}
	if id(named("a", "s1"), "img") == id(named("a", "s1"), "other") {
		t.Error("named cache ID is not scoped by namespace")
	}
	if id(unnamed("a", "s1"), "img") == id(unnamed("a", "s2"), "img") {
		t.Error("unnamed cache ID is not scoped by step")
	}
	if id(unnamed("a", "s1"), "img") == id(unnamed("b", "s1"), "img") {
		t.Error("unnamed cache ID is not scoped by build")
	}
}
