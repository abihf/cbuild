package spec

import (
	"strings"
	"testing"
)

var copyCommit = strings.Repeat("b", 40)

// copyFixture declares a git source, a plain HTTPS file, and a build, then the
// given copy entries (flow mappings) under contents.copy.
func copyFixture(copies ...string) []byte {
	var b strings.Builder
	b.WriteString("name: test\nimage: alpine\ncontents:\n  sources:\n")
	b.WriteString("    - {name: repo, url: \"git+https://example.org/repo.git#" + copyCommit + "\"}\n")
	b.WriteString("    - {name: file, url: \"https://example.org/tool\"}\n")
	b.WriteString("  builds:\n    - name: app\n      pipeline:\n        - {name: step, runs: echo ok}\n")
	b.WriteString("  copy:\n")
	for _, c := range copies {
		b.WriteString("    - " + c + "\n")
	}
	return []byte(b.String())
}

// stepFixture declares a git source and one build whose pipeline is the given step.
func stepFixture(step string) []byte {
	return []byte("name: test\nimage: alpine\ncontents:\n  sources:\n    - {name: repo, url: \"git+https://example.org/repo.git#" + copyCommit + "\"}\n  builds:\n    - name: app\n      pipeline:\n        - " + step + "\n")
}

func TestCopyValidation(t *testing.T) {
	for _, tc := range []struct{ name, copy string }{
		{"empty from", `{from: "", target: /x}`},
		{"unknown reference", `{from: missing, target: /x}`},
		{"root target", `{from: repo, target: /}`},
		{"relative target", `{from: repo, target: x}`},
		{"unclean target", `{from: repo, target: /a/../b}`},
		{"relative source", `{from: repo, source: src, target: /x}`},
		{"absolute include", `{from: repo, target: /x, include: ["/etc"]}`},
		{"escaping exclude", `{from: repo, target: /x, exclude: ["../up"]}`},
		{"backslash pattern", `{from: repo, target: /x, include: ['a\b']}`},
		{"malformed pattern", `{from: repo, target: /x, include: ["["]}`},
		{"non-octal mode", `{from: repo, target: /x, mode: "0999"}`},
		{"mode above 07777", `{from: repo, target: /x, mode: "10000"}`},
		{"negative uid", `{from: repo, target: /x, uid: -1}`},
		{"gid above uint32", `{from: repo, target: /x, gid: 4294967296}`},
		{"plain file with source", `{from: file, target: /x, source: /a}`},
		{"plain file with include", `{from: file, target: /x, include: [a]}`},
		{"plain file with exclude", `{from: file, target: /x, exclude: [a]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := decodeAndResolve(copyFixture(tc.copy)); err == nil {
				t.Fatalf("accepted invalid copy %s", tc.copy)
			}
		})
	}
}

func TestCopyAcceptsSourceAndBuildReferences(t *testing.T) {
	for _, c := range []string{
		`{from: repo, target: /src}`,
		`{from: repo, source: /client, include: [package.json, package-lock.json], target: /app}`,
		`{from: repo, exclude: [client_v2, "**/*.md"], target: /app}`,
		`{from: repo, target: /usr/bin/tool, mode: "0000", uid: 1000, gid: 1000, link: false}`,
		`{from: file, target: /usr/bin/tool, mode: "0755"}`,
		`{from: app, target: /out}`,
	} {
		if _, err := decodeAndResolve(copyFixture(c)); err != nil {
			t.Errorf("%s: %v", c, err)
		}
	}
}

func TestCopyStepValidation(t *testing.T) {
	for _, tc := range []struct {
		name, step string
		wantErr    bool
	}{
		{"copy only", `{name: s, copy: {from: repo, target: /x}}`, false},
		{"runs and copy", `{name: s, runs: echo, copy: {from: repo, target: /x}}`, true},
		{"neither runs nor copy", `{name: s}`, true},
		{"network", `{name: s, network: true, copy: {from: repo, target: /x}}`, true},
		{"caches", `{name: s, caches: [{path: /c}], copy: {from: repo, target: /x}}`, true},
		{"environment", `{name: s, environment: {A: b}, copy: {from: repo, target: /x}}`, true},
		{"copy from own build", `{name: s, copy: {from: app, target: /x}}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := decodeAndResolve(stepFixture(tc.step))
			if (err != nil) != tc.wantErr {
				t.Fatalf("step %s error = %v, wantErr %t", tc.step, err, tc.wantErr)
			}
		})
	}
}

// Variables are YAML-only: they expand copy fields, build and step environment,
// and top-level environment, but never shell text, and never leak into env maps.
func TestCopyInterpolationStaysYAMLOnly(t *testing.T) {
	data := []byte(strings.Join([]string{
		"name: test",
		"image: alpine",
		"vars:",
		"  DEST: /opt",
		"  MODE: '0755'",
		"  VALUE: one",
		"environment:",
		"  TOP: \"${VALUE}\"",
		"contents:",
		"  sources:",
		"    - {name: repo, url: \"git+https://example.org/repo.git#" + copyCommit + "\"}",
		"  builds:",
		"    - name: app",
		"      environment: {BUILD: \"${VALUE}\"}",
		"      pipeline:",
		"        - name: step",
		"          runs: echo ${VALUE} $${VALUE}",
		"          environment: {STEP: \"${VALUE}\"}",
		"  copy:",
		"    - {from: repo, source: \"/src/$${VALUE}\", target: \"${DEST}/tool\", mode: \"${MODE}\", uid: 1000}",
		"",
	}, "\n"))
	s, err := Decode(data)
	if err != nil {
		t.Fatal(err)
	}
	r, vars, err := s.Resolve(nil)
	if err != nil {
		t.Fatal(err)
	}
	c := r.Contents.Copy[0]
	if c.Target != "/opt/tool" || c.Mode != "0755" || c.UID != 1000 || c.Source != "/src/${VALUE}" {
		t.Fatalf("resolved copy = %#v", c)
	}
	build := r.Contents.Builds[0]
	if got := build.Pipeline[0].Runs; got != "echo ${VALUE} $${VALUE}" {
		t.Fatalf("runs were templated: %q", got)
	}
	if build.Environment["BUILD"] != "one" || build.Pipeline[0].Environment["STEP"] != "one" || r.Environment["TOP"] != "one" {
		t.Fatalf("environment not expanded: build=%v step=%v top=%v", build.Environment, build.Pipeline[0].Environment, r.Environment)
	}
	if vars["DEST"] != "/opt" {
		t.Fatalf("vars = %v", vars)
	}
	for _, k := range []string{"DEST", "MODE", "VALUE"} {
		if _, ok := build.Environment[k]; ok {
			t.Fatalf("variable %s leaked into build environment", k)
		}
		if _, ok := r.Environment[k]; ok {
			t.Fatalf("variable %s leaked into top-level environment", k)
		}
	}

	r, _, err = s.Resolve(map[string]string{"DEST": "/srv", "VALUE": "two"})
	if err != nil {
		t.Fatal(err)
	}
	if got := r.Contents.Copy[0].Target; got != "/srv/tool" {
		t.Fatalf("override target = %q", got)
	}
	if got := r.Contents.Builds[0].Environment["BUILD"]; got != "two" {
		t.Fatalf("override build env = %q", got)
	}
	if _, _, err := s.Resolve(map[string]string{"NOPE": "x"}); err == nil {
		t.Fatal("accepted unknown build arg")
	}
	if _, _, err := s.Resolve(map[string]string{"MODE": "9999"}); err == nil {
		t.Fatal("accepted invalid mode after interpolation")
	}
	if _, _, err := s.Resolve(map[string]string{"DEST": "relative"}); err == nil {
		t.Fatal("accepted relative target after interpolation")
	}
}
