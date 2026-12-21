package spec

import (
	"os"
	"strings"
	"testing"
)

func decodeFile(t *testing.T, name string) *Spec {
	t.Helper()
	data, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	s, err := Decode(data)
	if err != nil {
		t.Fatalf("Decode(%s): %v", name, err)
	}
	return s
}

func buildNamed(t *testing.T, s *Spec, name string) Build {
	t.Helper()
	for _, b := range s.Contents.Builds {
		if b.Name == name {
			return b
		}
	}
	t.Fatalf("no build %q", name)
	return Build{}
}

func stepNamed(t *testing.T, b Build, name string) Step {
	t.Helper()
	for _, st := range b.Pipeline {
		if st.Name == name {
			return st
		}
	}
	t.Fatalf("build %q has no step %q", b.Name, name)
	return Step{}
}

func TestAdGuardExampleDecodesAndResolves(t *testing.T) {
	s := decodeFile(t, "../../example/adguardhome/image.yaml")
	r, _, err := s.Resolve(nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Contents.Copy) != 1 || r.Contents.Copy[0].From != "backend" || r.Contents.Copy[0].Link == nil || !*r.Contents.Copy[0].Link {
		t.Fatalf("runtime copy = %#v", r.Contents.Copy)
	}
	frontend, backend := buildNamed(t, r, "frontend"), buildNamed(t, r, "backend")
	// Omitted link on pipeline copies must stay nil so it means the default.
	if got := stepNamed(t, frontend, "copy npm manifests").Copy; got.Link != nil || got.Target != "/app/client_v2" || len(got.Include) != 2 {
		t.Fatalf("npm manifest copy = %#v", got)
	}
	if got := stepNamed(t, frontend, "copy translation metadata").Copy; got.Source != "/.twosky.json" {
		t.Fatalf("translation copy = %#v", got)
	}
	if got := stepNamed(t, backend, "copy backend source").Copy; len(got.Exclude) != 1 || got.Exclude[0] != "client_v2" {
		t.Fatalf("backend copy = %#v", got)
	}

	next := strings.Repeat("c", 40)
	r, _, err = s.Resolve(map[string]string{"ADGUARDHOME_COMMIT": next})
	if err != nil {
		t.Fatal(err)
	}
	src := r.Contents.Sources[0]
	if src.URL != "git+https://github.com/AdguardTeam/AdGuardHome.git#"+next || src.Checksum != next {
		t.Fatalf("overridden source = %#v", src)
	}
	build := stepNamed(t, buildNamed(t, r, "backend"), "build backend")
	if build.Environment["ADGUARDHOME_COMMIT"] != next || !strings.Contains(build.Runs, "${ADGUARDHOME_COMMIT:0:12}") {
		t.Fatalf("overridden build step = env %v runs %q", build.Environment, build.Runs)
	}
}

func TestCacheMatrixDecodesAndResolves(t *testing.T) {
	s := decodeFile(t, "../../test/integration/cache-matrix.yaml")
	r, _, err := s.Resolve(nil)
	if err != nil {
		t.Fatal(err)
	}
	if c := r.Contents.Copy[0]; c.From != "consumer" || c.Link == nil || !*c.Link {
		t.Fatalf("runtime copy = %#v", c)
	}
	consumer := buildNamed(t, r, "consumer")
	if got := stepNamed(t, consumer, "copy manifests").Copy; got.Link != nil {
		t.Fatalf("omitted link resolved to %v", *got.Link)
	}
	cfg := stepNamed(t, consumer, "copy config").Copy
	if cfg.Link == nil || *cfg.Link || cfg.UID != 1000 || cfg.GID != 1000 || cfg.Mode != "0640" || cfg.Target != "/app/current/config.txt" {
		t.Fatalf("explicit unlinked copy = %#v", cfg)
	}

	r, _, err = s.Resolve(map[string]string{"KEY": "changed"})
	if err != nil {
		t.Fatal(err)
	}
	if got := stepNamed(t, buildNamed(t, r, "producer"), "prepare").Environment; got["KEY"] != "changed" || got["IGNORED"] != "ignored-v1" {
		t.Fatalf("producer environment = %v", got)
	}
}
