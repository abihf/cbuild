package inputs

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/moby/buildkit/client/llb"
	"github.com/moby/buildkit/frontend/gateway/client"
	"github.com/moby/buildkit/solver/pb"
	"github.com/opencontainers/go-digest"
)

// fakeRef serves resolve outputs from memory, standing in for the solver's reference.
type fakeRef struct {
	client.Reference
	files map[string][]byte
}

func (r fakeRef) ReadFile(_ context.Context, req client.ReadRequest) ([]byte, error) {
	data, ok := r.files[req.Filename]
	if !ok {
		return nil, fmt.Errorf("no file %s", req.Filename)
	}
	return data, nil
}

// fakeGateway answers Solve with a single reference over files.
type fakeGateway struct {
	client.Client
	files  map[string][]byte
	solves int
}

func (g *fakeGateway) Solve(_ context.Context, _ client.SolveRequest) (*client.Result, error) {
	g.solves++
	res := client.NewResult()
	res.SetRef(fakeRef{files: g.files})
	return res, nil
}

func TestLongProvidesLine(t *testing.T) {
	index := "P:rocq\nV:1\np:" + strings.Repeat("cmd:tool ", 9000) + "\nC:checksum\n"
	ids, err := packageStanzas(strings.NewReader(index))
	if err != nil || ids["rocq=1"] != "checksum" {
		t.Fatalf("got %v, %v", ids, err)
	}
}

// apkIndex returns a gzipped APKINDEX tar holding the given stanzas.
func apkIndex(t *testing.T, stanzas ...string) []byte {
	t.Helper()
	body := []byte(strings.Join(stanzas, "\n\n") + "\n")
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: "APKINDEX", Mode: 0644, Size: int64(len(body))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(body); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// resolveFiles builds the gateway reference contents planAPK reads.
func resolveFiles(simulate, closure string, indexes map[string][]byte) map[string][]byte {
	files := map[string][]byte{"/simulate": []byte(simulate), "/query.json": []byte(closure)}
	for name, data := range indexes {
		files["/cache/"+name] = data
	}
	return files
}

const (
	testRepo  = "https://repo.example.org/alpine/v3.24/main"
	testURL   = testRepo + "/x86_64/busybox-1.37.0-r0.apk"
	testIndex = "APKINDEX.78651d73.tar.gz" // sha1 of the x86_64 index URL, first 4 bytes
	// C: identity for sha1("hello"), so the cache name is busybox-1.37.0-r0.aaf4c61d.apk.
	testIdentity = "Q1qvTGHdzF6KLavt4PO0gs2a6pQ00="
	testSimLine  = "(1/1) Installing busybox (1.37.0-r0)"
	testClosure  = `[{"name":"busybox","version":"1.37.0-r0","download-url":"` + testURL + `"}]`
)

// downloadDigest is the digest of the HTTP source op in state's definition.
func downloadDigest(t *testing.T, state llb.State) digest.Digest {
	t.Helper()
	def, err := state.Marshal(context.Background())
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	for _, raw := range def.Def {
		var op pb.Op
		if err := op.Unmarshal(raw); err != nil {
			t.Fatal(err)
		}
		if s := op.GetSource(); s != nil && s.GetIdentifier() == testURL {
			return digest.FromBytes(raw)
		}
	}
	t.Fatal("no HTTP source for archive URL")
	return ""
}

func TestPlanArchivesSimulatedTransactions(t *testing.T) {
	index := apkIndex(t, "P:busybox\nV:1.37.0-r0\nC:"+testIdentity)
	indexes := map[string][]byte{testIndex: index}
	for _, tc := range []struct {
		name     string
		simulate string
		closure  string
		want     []string
	}{
		{"padded counter", "(  1/10) Installing busybox (1.37.0-r0)\n", testClosure, []string{"busybox-1.37.0-r0.aaf4c61d.apk"}},
		{"upgrade keeps new version", "(1/1) Upgrading busybox (1.36.0-r0 -> 1.37.0-r0)\n", testClosure, []string{"busybox-1.37.0-r0.aaf4c61d.apk"}},
		{"replace", "(1/1) Replacing busybox (1.36.0-r0 -> 1.37.0-r0)\n", testClosure, []string{"busybox-1.37.0-r0.aaf4c61d.apk"}},
		{"tagged install", "(1/1) Installing busybox@edge (1.37.0-r0)\n", testClosure, []string{"busybox-1.37.0-r0.aaf4c61d.apk"}},
		{"extra closure entry ignored", testSimLine + "\n", `[` + testClosure[1:len(testClosure)-1] + `,{"name":"unused","version":"1.0-r0","download-url":"https://other.example.org/main/x86_64/unused-1.0-r0.apk"}]`, []string{"busybox-1.37.0-r0.aaf4c61d.apk"}},
		{"duplicate closure entry once", testSimLine + "\n", `[` + testClosure[1:len(testClosure)-1] + `,` + testClosure[1:len(testClosure)-1] + `]`, []string{"busybox-1.37.0-r0.aaf4c61d.apk"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			archives, err := planArchives([]byte(tc.simulate), []byte(tc.closure), func(name string) ([]byte, error) {
				data, ok := indexes[name]
				if !ok {
					return nil, fmt.Errorf("unexpected index %s", name)
				}
				return data, nil
			})
			if err != nil {
				t.Fatalf("planArchives: %v", err)
			}
			var got []string
			for _, a := range archives {
				got = append(got, a.cacheName)
			}
			if strings.Join(got, ",") != strings.Join(tc.want, ",") {
				t.Errorf("cache names = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestPlanArchivesRejectsBadInputs(t *testing.T) {
	goodIndex := apkIndex(t, "P:busybox\nV:1.37.0-r0\nC:"+testIdentity)
	for _, tc := range []struct {
		name     string
		simulate string
		closure  string
		index    []byte
		err      string
	}{
		{"unavailable package", "ERROR: busybox: unavailable\n", testClosure, goodIndex, "unavailable"},
		{"closure lacks archive", testSimLine + "\n", `[]`, goodIndex, "no archive for it"},
		{"closure without URL", testSimLine + "\n", `[{"name":"busybox","version":"1.37.0-r0"}]`, goodIndex, "no URL"},
		{"package missing from index", testSimLine + "\n", testClosure, apkIndex(t, "P:other\nV:1.0-r0\nC:"+testIdentity), "missing from its signed index"},
		{"stanza without identity", testSimLine + "\n", testClosure, apkIndex(t, "P:busybox\nV:1.37.0-r0"), "missing from its signed index"},
		{"unsupported identity", testSimLine + "\n", testClosure, apkIndex(t, "P:busybox\nV:1.37.0-r0\nC:Q2"+testIdentity[2:]), "unsupported APK identity"},
		{"malformed identity", testSimLine + "\n", testClosure, apkIndex(t, "P:busybox\nV:1.37.0-r0\nC:Q1!!!"), "invalid APK identity"},
		{"index not gzip", testSimLine + "\n", testClosure, []byte("not gzip"), "read signed index"},
		{"malformed closure", testSimLine + "\n", `[`, goodIndex, "decode APK closure"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := planArchives([]byte(tc.simulate), []byte(tc.closure), func(string) ([]byte, error) {
				return tc.index, nil
			})
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Fatalf("planArchives error = %v, want %q", err, tc.err)
			}
		})
	}
}

func TestPlanArchivesReadsEachIndexOnce(t *testing.T) {
	const url2 = testRepo + "/x86_64/zlib-1.3-r0.apk"
	index := apkIndex(t,
		"P:busybox\nV:1.37.0-r0\nC:"+testIdentity,
		"P:zlib\nV:1.3-r0\nC:"+testIdentity)
	closure := `[{"name":"busybox","version":"1.37.0-r0","download-url":"` + testURL + `"},` +
		`{"name":"zlib","version":"1.3-r0","download-url":"` + url2 + `"}]`
	simulate := testSimLine + "\n(2/2) Installing zlib (1.3-r0)\n"
	calls := 0
	archives, err := planArchives([]byte(simulate), []byte(closure), func(string) ([]byte, error) {
		calls++
		return index, nil
	})
	if err != nil {
		t.Fatalf("planArchives: %v", err)
	}
	if calls != 1 {
		t.Errorf("index reads = %d, want 1", calls)
	}
	if len(archives) != 2 {
		t.Errorf("archives = %d, want 2", len(archives))
	}
}

func TestArchiveNamesKnownVectors(t *testing.T) {
	if got := indexFileName(testURL); got != testIndex {
		t.Errorf("indexFileName = %q, want %q", got, testIndex)
	}
	got, err := archiveCacheName("busybox", "1.37.0-r0", testIdentity)
	if err != nil {
		t.Fatal(err)
	}
	if want := "busybox-1.37.0-r0.aaf4c61d.apk"; got != want {
		t.Errorf("archiveCacheName = %q, want %q", got, want)
	}
}

// TestAPKDownloadDigestStableAcrossResolveState pins the llb.HTTP download vertex for one URL:
// its digest must not change with index identity, refresh, or unrelated closure entries.
func TestAPKDownloadDigestStableAcrossResolveState(t *testing.T) {
	type variant struct {
		name    string
		refresh string
		index   []byte
		closure string
	}
	otherIndex := apkIndex(t, "P:busybox\nV:1.37.0-r0\nC:Q1EfatjsUqKYSrqv18O1FlA3hcIHI=")
	extra := `,{"name":"zlib","version":"1.3-r0","download-url":"` + testRepo + `/x86_64/zlib-1.3-r0.apk"}]`
	variants := []variant{
		{"baseline", "", apkIndex(t, "P:busybox\nV:1.37.0-r0\nC:"+testIdentity), testClosure},
		{"refreshed", "2026-12-05", apkIndex(t, "P:busybox\nV:1.37.0-r0\nC:"+testIdentity), testClosure},
		{"new identity", "", otherIndex, testClosure},
		{"extra closure", "", apkIndex(t, "P:busybox\nV:1.37.0-r0\nC:"+testIdentity), testClosure[:len(testClosure)-1] + extra},
	}
	var want digest.Digest
	for i, v := range variants {
		gw := &fakeGateway{files: resolveFiles(testSimLine+"\n", v.closure, map[string][]byte{testIndex: v.index})}
		plan, err := planAPK(context.Background(), gw, nil, Bootstrap(), false, []string{testRepo}, nil, []string{"busybox"}, v.refresh)
		if err != nil {
			t.Fatalf("%s: planAPK: %v", v.name, err)
		}
		if len(plan.archives) != 1 {
			t.Fatalf("%s: archives = %d, want 1", v.name, len(plan.archives))
		}
		got := downloadDigest(t, plan.archives[0].download)
		if i == 0 {
			want = got
			continue
		}
		if got != want {
			t.Errorf("%s: download digest = %s, want %s", v.name, got, want)
		}
	}
}

// TestAPKOfflineInstallWiring checks the install exec runs with NONE network, reads archives only
// from read-only /dl mounts, and has no bypass flags. A plain downstream Run must stay UNSET.
func TestAPKOfflineInstallWiring(t *testing.T) {
	gw := &fakeGateway{files: resolveFiles(testSimLine+"\n", testClosure, map[string][]byte{testIndex: apkIndex(t, "P:busybox\nV:1.37.0-r0\nC:"+testIdentity)})}
	for _, fresh := range []bool{false, true} {
		t.Run(fmt.Sprintf("fresh=%v", fresh), func(t *testing.T) {
			plan, err := planAPK(context.Background(), gw, nil, Bootstrap(), fresh, []string{testRepo}, nil, []string{"busybox"}, "")
			if err != nil {
				t.Fatalf("planAPK: %v", err)
			}
			state := installAPK(Bootstrap(), fresh, plan, []string{testRepo}, []string{"busybox"})
			ops := marshalOps(t, state)
			var install *pb.ExecOp
			for _, op := range ops {
				if e := op.GetExec(); e != nil && e.GetMeta().GetArgs()[0] == "/bin/sh" && strings.Contains(e.GetMeta().GetArgs()[2], "--no-network") {
					install = e
				}
			}
			if install == nil {
				t.Fatal("install exec not found")
			}
			if install.GetNetwork() != pb.NetMode_NONE {
				t.Errorf("install network = %v, want NONE", install.GetNetwork())
			}
			script := install.GetMeta().GetArgs()[2]
			if strings.Contains(script, " --network") || strings.Contains(script, "--allow-untrusted") {
				t.Errorf("install script enables network or untrusted archives: %s", script)
			}
			if !strings.Contains(script, "--no-network") || !strings.Contains(script, "cp /dl/0/"+httpFileName) {
				t.Errorf("install script does not stage /dl archive: %s", script)
			}
			var dl bool
			for _, m := range install.GetMounts() {
				if m.GetDest() == "/dl/0" {
					dl = true
					if !m.GetReadonly() {
						t.Errorf("/dl/0 mount is writable")
					}
					if src := ops[m.GetInput()].GetSource(); src == nil || src.GetIdentifier() != testURL {
						t.Errorf("/dl/0 input is not the archive HTTP source")
					}
				}
			}
			if !dl {
				t.Error("no /dl/0 mount")
			}
			if fresh && !strings.Contains(script, "--initdb") {
				t.Errorf("fresh install script missing --initdb: %s", script)
			}
		})
	}
}

// TestStageOutputDownstreamNetworkUnset: Stage's returned state is ordinary LLB. A plain Run on it
// must marshal as NetMode_UNSET, not inherit the install's NONE.
func TestStageOutputDownstreamNetworkUnset(t *testing.T) {
	gw := &fakeGateway{files: resolveFiles(testSimLine+"\n", testClosure, map[string][]byte{testIndex: apkIndex(t, "P:busybox\nV:1.37.0-r0\nC:"+testIdentity)})}
	staged, err := Stage(context.Background(), gw, nil, Bootstrap(), []string{testRepo}, nil, []string{"busybox"}, "")
	if err != nil {
		t.Fatalf("Stage: %v", err)
	}
	if gw.solves != 1 {
		t.Errorf("solves = %d, want 1", gw.solves)
	}
	downstream := staged.Run(llb.Args([]string{"/bin/sh", "-c", "true"}), llb.WithCustomName("downstream probe"))
	var found bool
	for _, op := range marshalOps(t, downstream.Root()) {
		if e := op.GetExec(); e != nil && e.GetMeta().GetArgs()[2] == "true" {
			found = true
			if e.GetNetwork() != pb.NetMode_UNSET {
				t.Errorf("downstream network = %v, want UNSET", e.GetNetwork())
			}
		}
	}
	if !found {
		t.Fatal("downstream exec not found")
	}
}
