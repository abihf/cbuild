package inputs

import (
	"context"
	"strconv"
	"strings"
	"testing"

	"github.com/abihf/cbuild/internal/spec"
	"github.com/moby/buildkit/client/llb"
	"github.com/moby/buildkit/solver/pb"
)

func TestSelectedRejectsInvalidPackageSelectors(t *testing.T) {
	for _, name := range []string{"bad/name", ""} {
		_, err := Selected(Bootstrap(), nil, nil, []string{name}, "")
		if err == nil {
			t.Errorf("Selected accepted package selector %q", name)
		}
	}
}

func TestSelectedRejectsNegativeSelector(t *testing.T) {
	_, err := Selected(Bootstrap(), nil, nil, []string{"!busybox"}, "")
	if err == nil || !strings.Contains(err.Error(), "negative selector") {
		t.Fatalf("Selected error = %v, want negative-selector error", err)
	}
}

// sha256("hello")
const helloSHA256 = "2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824"

// marshalOps decodes the offline LLB definition of state into its ops.
func marshalOps(t *testing.T, state llb.State) []*pb.Op {
	t.Helper()
	def, err := state.Marshal(context.Background())
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	ops := make([]*pb.Op, 0, len(def.Def))
	for _, raw := range def.Def {
		var op pb.Op
		if err := op.Unmarshal(raw); err != nil {
			t.Fatalf("unmarshal op: %v", err)
		}
		ops = append(ops, &op)
	}
	return ops
}

func httpSources(ops []*pb.Op) []*pb.SourceOp {
	var sources []*pb.SourceOp
	for _, op := range ops {
		if s := op.GetSource(); s != nil && strings.HasPrefix(s.GetIdentifier(), "https://") {
			sources = append(sources, s)
		}
	}
	return sources
}

func TestFileSourceUnpinnedPlainFileMetadata(t *testing.T) {
	const url = "https://example.org/release.txt"
	state, path, err := FileSource(spec.Source{URL: url, Path: "/app/release.txt"})
	if err != nil {
		t.Fatalf("FileSource: %v", err)
	}
	if path != "/cbuild-source" {
		t.Errorf("path = %q, want /cbuild-source", path)
	}
	sources := httpSources(marshalOps(t, state))
	if len(sources) != 1 {
		t.Fatalf("HTTP sources = %d, want 1", len(sources))
	}
	if got := sources[0].GetIdentifier(); got != url {
		t.Errorf("identifier = %q, want %q", got, url)
	}
	attrs := sources[0].GetAttrs()
	if got := attrs[pb.AttrHTTPFilename]; got != "cbuild-source" {
		t.Errorf("filename attr = %q, want cbuild-source", got)
	}
	if got := attrs[pb.AttrHTTPPerm]; got != "0644" {
		t.Errorf("perm attr = %q, want 0644", got)
	}
	if got, ok := attrs[pb.AttrHTTPChecksum]; ok {
		t.Errorf("unpinned source has checksum attr %q", got)
	}
}

func TestFileSourceMode(t *testing.T) {
	for _, mode := range []string{"0755", "0000"} {
		state, _, err := FileSource(spec.Source{URL: "https://example.org/file", Mode: mode})
		if err != nil {
			t.Fatal(err)
		}
		var found bool
		for _, op := range marshalOps(t, state) {
			if file := op.GetFile(); file != nil {
				for _, action := range file.GetActions() {
					if copy := action.GetCopy(); copy != nil {
						want, _ := strconv.ParseInt(mode, 8, 32)
						found = copy.GetMode() == int32(want)
					}
				}
			}
		}
		if !found {
			t.Fatalf("mode %s not set on copy", mode)
		}
	}
}

func TestFileSourceNames(t *testing.T) {
	const commit = "da39a3ee5e6b4b0d3255bfef95601890afd80709"
	for _, source := range []spec.Source{
		{URL: "https://example.org/file"},
		{URL: "https://example.org/file.tar", Extract: "tar"},
		{URL: "git+https://example.org/repo.git#" + commit},
	} {
		state, _, err := FileSource(source)
		if err != nil {
			t.Fatal(err)
		}
		def, err := state.Marshal(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, meta := range def.Metadata {
			if meta.Description["llb.customname"] == "cbuild: "+source.URL {
				found = true
			}
		}
		if !found {
			t.Errorf("missing source name for %s", source.URL)
		}
	}
}

func TestFileSourcePinnedChecksumIsNormalized(t *testing.T) {
	want := "sha256:" + helloSHA256
	for _, checksum := range []string{
		helloSHA256,
		"sha256:" + helloSHA256,
		strings.ToUpper(helloSHA256),
		"sha256:" + strings.ToUpper(helloSHA256),
	} {
		t.Run(checksum, func(t *testing.T) {
			state, _, err := FileSource(spec.Source{URL: "https://example.org/release.txt", Checksum: checksum})
			if err != nil {
				t.Fatalf("FileSource: %v", err)
			}
			sources := httpSources(marshalOps(t, state))
			if len(sources) != 1 {
				t.Fatalf("HTTP sources = %d, want 1", len(sources))
			}
			if got := sources[0].GetAttrs()[pb.AttrHTTPChecksum]; got != want {
				t.Errorf("checksum attr = %q, want %q", got, want)
			}
		})
	}
}

func TestFileSourceArchiveExtractionIsolation(t *testing.T) {
	for _, format := range []string{"tar", "zip"} {
		t.Run(format, func(t *testing.T) {
			state, path, err := FileSource(spec.Source{
				URL:      "https://example.org/assets." + format,
				Checksum: helloSHA256,
				Extract:  format,
				Path:     "/app/assets",
			})
			if err != nil {
				t.Fatalf("FileSource: %v", err)
			}
			if path != "/" {
				t.Errorf("path = %q, want /", path)
			}
			ops := marshalOps(t, state)
			if sources := httpSources(ops); len(sources) != 1 || sources[0].GetAttrs()[pb.AttrHTTPChecksum] != "sha256:"+helloSHA256 {
				t.Fatalf("archive download source missing pinned checksum: %v", sources)
			}

			var extract *pb.ExecOp
			for _, op := range ops {
				if e := op.GetExec(); e != nil && e.GetMeta().GetUser() == "65534:65534" {
					if extract != nil {
						t.Fatal("found more than one unprivileged exec")
					}
					extract = e
				}
			}
			if extract == nil {
				t.Fatal("no exec runs as 65534:65534")
			}
			if extract.GetNetwork() != pb.NetMode_NONE {
				t.Errorf("extract network = %v, want NONE", extract.GetNetwork())
			}

			var root, input, out *pb.Mount
			for _, m := range extract.GetMounts() {
				switch m.GetDest() {
				case "/":
					root = m
				case "/input":
					input = m
				case "/out":
					out = m
				default:
					t.Errorf("unexpected mount %q", m.GetDest())
				}
			}
			if root == nil || !root.GetReadonly() {
				t.Errorf("root mount = %v, want readonly", root)
			}
			if input == nil || !input.GetReadonly() {
				t.Errorf("input mount = %v, want readonly", input)
			}
			if out == nil || out.GetReadonly() {
				t.Errorf("output mount = %v, want writable", out)
			}
		})
	}
}

func TestFileSourcePathSemantics(t *testing.T) {
	const gitCommit = "da39a3ee5e6b4b0d3255bfef95601890afd80709"
	for _, tc := range []struct {
		name string
		src  spec.Source
		want string
	}{
		{"plain file", spec.Source{URL: "https://example.org/a.txt", Path: "/app/a.txt"}, "/cbuild-source"},
		{"tar tree", spec.Source{URL: "https://example.org/a.tar", Extract: "tar", Path: "/app"}, "/"},
		{"zip tree", spec.Source{URL: "https://example.org/a.zip", Extract: "zip", Path: "/app"}, "/"},
		{"git tree", spec.Source{URL: "git+https://example.org/repo.git#" + gitCommit}, "/"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, path, err := FileSource(tc.src)
			if err != nil {
				t.Fatalf("FileSource: %v", err)
			}
			if path != tc.want {
				t.Errorf("path = %q, want %q", path, tc.want)
			}
		})
	}
}

func TestGitSourceKeepGitDir(t *testing.T) {
	const commit = "da39a3ee5e6b4b0d3255bfef95601890afd80709"
	for _, keep := range []bool{false, true} {
		state, _, err := FileSource(spec.Source{
			URL: "git+https://example.org/repo.git#" + commit, Checksum: commit, KeepGitDir: keep,
		})
		if err != nil {
			t.Fatal(err)
		}
		for _, op := range marshalOps(t, state) {
			if source := op.GetSource(); source != nil {
				if got := source.GetAttrs()[pb.AttrKeepGitDir] == "true"; got != keep {
					t.Fatalf("keep-git-dir = %v, want %v", got, keep)
				}
				goto found
			}
		}
		t.Fatal("Git source not found")
	found:
	}
}

func TestGitSourceWithoutChecksum(t *testing.T) {
	const commit = "da39a3ee5e6b4b0d3255bfef95601890afd80709"
	state, _, err := FileSource(spec.Source{URL: "git+https://example.org/repo.git#" + commit})
	if err != nil {
		t.Fatal(err)
	}
	for _, op := range marshalOps(t, state) {
		if source := op.GetSource(); source != nil {
			if source.GetAttrs()[pb.AttrGitChecksum] != commit {
				t.Fatalf("Git checksum = %q", source.GetAttrs()[pb.AttrGitChecksum])
			}
			return
		}
	}
	t.Fatal("Git source not found")
}

func TestFileSourceRejectsMalformedInput(t *testing.T) {
	for _, tc := range []struct {
		name string
		src  spec.Source
	}{
		{"http scheme", spec.Source{URL: "http://example.org/a.txt"}},
		{"keep git dir on https", spec.Source{URL: "https://example.org/a.txt", KeepGitDir: true}},
		{"credentials", spec.Source{URL: "https://user:pass@example.org/a.txt"}},
		{"no host", spec.Source{URL: "https:///a.txt"}},
		{"short checksum", spec.Source{URL: "https://example.org/a.txt", Checksum: "abc123"}},
		{"non-hex checksum", spec.Source{URL: "https://example.org/a.txt", Checksum: strings.Repeat("z", 64)}},
		{"short prefixed checksum", spec.Source{URL: "https://example.org/a.txt", Checksum: "sha256:" + helloSHA256[1:]}},
		{"unknown extract", spec.Source{URL: "https://example.org/a.gz", Extract: "gzip"}},
		{"invalid mode", spec.Source{URL: "https://example.org/a.txt", Mode: "888"}},
		{"archive mode", spec.Source{URL: "https://example.org/a.tar", Extract: "tar", Mode: "0755"}},
		{"git with extract", spec.Source{URL: "git+https://example.org/repo.git#" + helloSHA256[:40], Checksum: helloSHA256[:40], Extract: "tar"}},
		{"unpinned git", spec.Source{URL: "git+https://example.org/repo.git"}},
		{"git checksum mismatch", spec.Source{URL: "git+https://example.org/repo.git#" + helloSHA256[:40], Checksum: strings.Repeat("a", 40)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, err := FileSource(tc.src); err == nil {
				t.Errorf("FileSource accepted %+v", tc.src)
			}
		})
	}
}
