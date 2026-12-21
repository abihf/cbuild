package spec

import (
	"fmt"
	"strings"
	"testing"
)

func TestResolveMultipleAndStrictValidation(t *testing.T) {
	s, err := Decode([]byte("name: test\nimage: alpine\nvars:\n  VALUE: one\nwork-dir: /${VALUE}\n"))
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{"first", "second"} {
		r, vars, err := s.Resolve(map[string]string{"VALUE": value})
		if err != nil || r.WorkDir != "/"+value || vars["VALUE"] != value {
			t.Fatalf("Resolve(%q) = work-dir %q vars %#v err %v", value, r.WorkDir, vars, err)
		}
	}
	// Removed contract: top-level and build-scoped files, and step cache-key.
	for _, yaml := range []string{
		"name: test\nimage: alpine\ncontents:\n  files:\n    - url: https://example.org/x\n      path: /x\n",
		"name: test\nimage: alpine\ncontents:\n  builds:\n    - name: build\n      contents:\n        files:\n          - url: https://example.org/x\n            path: /x\n",
		"name: test\nimage: alpine\ncontents:\n  builds:\n    - name: build\n      work-dir: /work\n      pipeline:\n        - name: step\n          runs: echo ok\n          cache-key: {}\n",
	} {
		_, err := Decode([]byte(yaml))
		if err == nil {
			t.Fatalf("Decode accepted removed spec: %s", strings.TrimSpace(yaml))
		}
	}
}

func TestResolveImportsOnceAndValidateBuildReferences(t *testing.T) {
	s, err := Decode([]byte(`name: test
image: alpine
vars:
  VALUE: literal
  INDIRECT: ${VALUE}
contents:
  builds:
    - name: consumer
      pipeline:
        - name: step
          runs: echo ok
          imports:
            - from: producer
              source: /${INDIRECT}
              target: /$${VALUE}
    - name: producer
`))
	if err != nil {
		t.Fatal(err)
	}
	r, _, err := s.Resolve(nil)
	if err != nil {
		t.Fatal(err)
	}
	got := r.Contents.Builds[0].Pipeline[0].Imports[0]
	if got.From != "producer" || got.Source != "/${VALUE}" || got.Target != "/${VALUE}" {
		t.Fatalf("resolved import = %#v", got)
	}

	for _, tc := range []struct {
		name, from string
		wantErr    bool
	}{
		{"forward", "producer", false},
		{"missing", "absent", true},
		{"self", "consumer", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := []byte("name: test\nimage: alpine\ncontents:\n  builds:\n    - name: consumer\n      work-dir: /work\n      pipeline:\n        - name: step\n          runs: echo ok\n          imports:\n            - from: " + tc.from + "\n              source: /src\n              target: /deps\n    - name: producer\n")
			decoded, err := Decode(spec)
			if err == nil {
				_, _, err = decoded.Resolve(nil)
			}
			if (err != nil) != tc.wantErr {
				t.Fatalf("import from %q error = %v, wantErr %t", tc.from, err, tc.wantErr)
			}
		})
	}
}

// httpsSourceSpec places one named source under top-level contents.sources.
func httpsSourceSpec(item string) []byte {
	return []byte("name: test\nimage: alpine\ncontents:\n  sources:\n    - name: src\n      " + strings.ReplaceAll(item, "\n", "\n      ") + "\n")
}

func decodeAndResolve(data []byte) (*Spec, error) {
	s, err := Decode(data)
	if err != nil {
		return nil, err
	}
	r, _, err := s.Resolve(nil)
	return r, err
}

func TestHTTPSSourceValidation(t *testing.T) {
	sum := strings.Repeat("a", 64)
	gitSum := strings.Repeat("b", 40)
	valid := []string{
		"url: https://example.org/release.txt",
		"url: https://example.org/release.txt\nmode: '0755'",
		"url: https://example.org/bundle.tar.gz\nchecksum: sha256:" + sum + "\nextract: tar",
		"url: https://example.org/assets.zip\nchecksum: " + sum + "\nextract: zip",
		"url: git+https://example.org/repo.git#" + gitSum + "\nchecksum: " + gitSum,
		"url: git+https://example.org/repo.git#" + gitSum,
		"url: git+https://example.org/repo.git#" + gitSum + "\nchecksum: " + gitSum + "\nkeep-git-dir: true",
	}
	invalid := []string{
		"url: http://example.org/release.txt",
		"url: https://example.org/x\nchecksum: " + sum[1:],
		"url: https://example.org/x\nchecksum: sha256:" + strings.Repeat("g", 64),
		"url: https://example.org/x\nextract: gzip",
		"url: git+https://example.org/repo.git#main",
		"url: git+https://example.org/repo.git#" + gitSum + "\nchecksum: " + strings.Repeat("a", 40),
		"url: https://example.org/x\nmode: '888'",
		"url: https://example.org/x\nmode: '10000'",
		"url: https://example.org/x\nextract: tar\nmode: '0755'",
		"url: git+https://example.org/repo.git#" + gitSum + "\nchecksum: " + gitSum + "\nmode: '0755'",
		"url: https://example.org/x\nkeep-git-dir: true",
		"url: git+https://example.org/repo.git#" + gitSum + "\nchecksum: " + gitSum + "\nextract: tar",
	}
	for i, item := range valid {
		t.Run(fmt.Sprintf("valid/%d", i), func(t *testing.T) {
			r, err := decodeAndResolve(httpsSourceSpec(item))
			if err != nil {
				t.Fatal(err)
			}
			if got := r.Contents.Sources; len(got) != 1 {
				t.Fatalf("sources = %#v, want one", got)
			}
		})
	}
	for i, item := range invalid {
		t.Run(fmt.Sprintf("invalid/%d", i), func(t *testing.T) {
			if _, err := decodeAndResolve(httpsSourceSpec(item)); err == nil {
				t.Fatalf("accepted invalid source: %s", item)
			}
		})
	}
}

func TestHTTPSSourceCredentialsRedacted(t *testing.T) {
	item := "url: https://user:s3cret@example.org/release.txt"
	_, err := decodeAndResolve(httpsSourceSpec(item))
	if err == nil {
		t.Fatal("accepted URL with credentials")
	}
	if strings.Contains(err.Error(), "s3cret") {
		t.Fatalf("error leaks credential: %v", err)
	}
}

func TestHTTPSSourceTemplates(t *testing.T) {
	sum := strings.Repeat("a", 64)
	vars := "vars:\n  BASE: https://example.org\n  SUM: " + sum + "\n"
	item := "url: ${BASE}/release.txt\nchecksum: sha256:${SUM}"
	data := append([]byte(vars), httpsSourceSpec(item)...)
	s, err := Decode(data)
	if err != nil {
		t.Fatalf("Decode rejected templated source: %v", err)
	}
	r, _, err := s.Resolve(nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := r.Contents.Sources[0].Checksum; got != "sha256:"+sum {
		t.Fatalf("resolved checksum = %q", got)
	}
	if _, _, err := s.Resolve(map[string]string{"SUM": ""}); err == nil {
		t.Fatal("accepted empty checksum after templating sha256: prefix")
	}
	if _, _, err := s.Resolve(map[string]string{"BASE": "http://example.org"}); err == nil {
		t.Fatal("accepted non-HTTPS URL after templating")
	}
}

func TestSourceSBOMFlag(t *testing.T) {
	const url = "url: https://example.org/release.txt"
	for _, tc := range []struct {
		name string
		item string
		want bool
	}{
		{"true", url + "\nsbom: true", true},
		{"false", url + "\nsbom: false", false},
		{"omitted", url, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, err := decodeAndResolve(httpsSourceSpec(tc.item))
			if err != nil {
				t.Fatal(err)
			}
			if got := r.Contents.Sources[0].SBOM; got != tc.want {
				t.Fatalf("SBOM = %t, want %t", got, tc.want)
			}
		})
	}
	if _, err := decodeAndResolve(httpsSourceSpec(url + "\nsbom: maybe")); err == nil {
		t.Fatal("accepted non-boolean sbom value")
	}
}
