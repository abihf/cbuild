package spec

import (
	"fmt"
	"strings"
	"testing"
)

func TestResolveSelectorsAndVariables(t *testing.T) {
	for _, tc := range []struct {
		name string
		yaml string
		want []string
	}{
		{"omitted", "cache-key: {}\n", nil},
		{"empty", "cache-key:\n            files: []\n", []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := Decode([]byte("name: test\nimage: alpine\nvars:\n  VALUE: one\ncontents:\n  builds:\n    - name: build\n      work-dir: /work\n      pipeline:\n        - name: step\n          runs: echo unchanged\n          " + tc.yaml))
			if err != nil {
				t.Fatal(err)
			}
			r, vars, err := s.Resolve(map[string]string{"VALUE": "two"})
			if err != nil {
				t.Fatal(err)
			}
			key := r.Contents.Builds[0].Pipeline[0].CacheKey
			if key.Files == nil != (tc.want == nil) {
				t.Fatalf("files nil = %t, want nil = %t", key.Files == nil, tc.want == nil)
			}
			if len(key.Files) != len(tc.want) || vars["VALUE"] != "two" || r.Vars["VALUE"] != "one" {
				t.Fatalf("resolved selectors/vars: %#v %#v", key.Files, vars)
			}
		})
	}
}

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
	for _, yaml := range []string{
		"name: test\nimage: alpine\ncontents:\n  builds:\n    - name: build\n      work-dir: /work\n      pipeline:\n        - name: step\n          cache-key:\n            vars: [MISSING]\n",
		"name: test\nimage: alpine\ncontents:\n  builds:\n    - name: build\n      work-dir: /work\n      pipeline:\n        - name: step\n          cache-key:\n            files: [../escape]\n",
	} {
		_, err := Decode([]byte(yaml))
		if err == nil {
			t.Fatalf("Decode accepted invalid spec: %s", strings.TrimSpace(yaml))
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

// httpsSourceSpec places one files item in the top-level or build-scoped list.
func httpsSourceSpec(build bool, item string) []byte {
	head, indent := "name: test\nimage: alpine\ncontents:\n  files:\n", "    "
	if build {
		head, indent = "name: test\nimage: alpine\ncontents:\n  builds:\n    - name: build\n      contents:\n        files:\n", "          "
	}
	return []byte(head + indent + "- " + strings.ReplaceAll(item, "\n", "\n"+indent+"  ") + "\n")
}

func sourcesOf(s *Spec, build bool) []Source {
	if build {
		return s.Contents.Builds[0].Contents.Files
	}
	return s.Contents.Files
}

func decodeAndResolve(data []byte) (*Spec, error) {
	s, err := Decode(data)
	if err != nil {
		return nil, err
	}
	r, _, err := s.Resolve(nil)
	return r, err
}

var httpsScopes = []struct {
	name  string
	build bool
}{{"top", false}, {"build", true}}

func TestHTTPSSourceValidation(t *testing.T) {
	sum := strings.Repeat("a", 64)
	gitSum := strings.Repeat("b", 40)
	valid := []string{
		"url: https://example.org/release.txt\npath: /app/release.txt",
		"url: https://example.org/release.txt\nmode: '0755'\npath: /app/release.txt",
		"url: https://example.org/bundle.tar.gz\nchecksum: sha256:" + sum + "\nextract: tar\npath: /src/bundle",
		"url: https://example.org/assets.zip\nchecksum: " + sum + "\nextract: zip\npath: /app/assets",
		"url: git+https://example.org/repo.git#" + gitSum + "\nchecksum: " + gitSum + "\npath: /src/repo",
		"url: git+https://example.org/repo.git#" + gitSum + "\npath: /src/repo",
		"url: git+https://example.org/repo.git#" + gitSum + "\nchecksum: " + gitSum + "\nkeep-git-dir: true\npath: /src/repo",
	}
	invalid := []string{
		"url: http://example.org/release.txt\npath: /app/release.txt",
		"url: https://example.org/x\nchecksum: " + sum[1:] + "\npath: /x",
		"url: https://example.org/x\nchecksum: sha256:" + strings.Repeat("g", 64) + "\npath: /x",
		"url: https://example.org/x\nextract: gzip\npath: /x",
		"url: git+https://example.org/repo.git#main\npath: /src/repo",
		"url: git+https://example.org/repo.git#" + gitSum + "\nchecksum: " + strings.Repeat("a", 40) + "\npath: /src/repo",
		"url: https://example.org/x\nmode: '888'\npath: /x",
		"url: https://example.org/x\nmode: '10000'\npath: /x",
		"url: https://example.org/x\nextract: tar\nmode: '0755'\npath: /x",
		"url: git+https://example.org/repo.git#" + gitSum + "\nchecksum: " + gitSum + "\nmode: '0755'\npath: /src/repo",
		"url: https://example.org/x\nkeep-git-dir: true\npath: /x",
		"url: git+https://example.org/repo.git#" + gitSum + "\nchecksum: " + gitSum + "\nextract: tar\npath: /src/repo",
	}
	for _, sc := range httpsScopes {
		for i, item := range valid {
			t.Run(fmt.Sprintf("%s/valid/%d", sc.name, i), func(t *testing.T) {
				r, err := decodeAndResolve(httpsSourceSpec(sc.build, item))
				if err != nil {
					t.Fatal(err)
				}
				if got := sourcesOf(r, sc.build); len(got) != 1 {
					t.Fatalf("sources = %#v, want one", got)
				}
			})
		}
		for i, item := range invalid {
			t.Run(fmt.Sprintf("%s/invalid/%d", sc.name, i), func(t *testing.T) {
				if _, err := decodeAndResolve(httpsSourceSpec(sc.build, item)); err == nil {
					t.Fatalf("accepted invalid source: %s", item)
				}
			})
		}
	}
}

func TestHTTPSSourceCredentialsRedacted(t *testing.T) {
	item := "url: https://user:s3cret@example.org/release.txt\npath: /app/release.txt"
	for _, sc := range httpsScopes {
		t.Run(sc.name, func(t *testing.T) {
			_, err := decodeAndResolve(httpsSourceSpec(sc.build, item))
			if err == nil {
				t.Fatal("accepted URL with credentials")
			}
			if strings.Contains(err.Error(), "s3cret") {
				t.Fatalf("error leaks credential: %v", err)
			}
		})
	}
}

func TestHTTPSSourceTemplates(t *testing.T) {
	sum := strings.Repeat("a", 64)
	vars := "vars:\n  BASE: https://example.org\n  SUM: " + sum + "\n"
	item := "url: ${BASE}/release.txt\nchecksum: sha256:${SUM}\npath: /app/release.txt"
	for _, sc := range httpsScopes {
		t.Run(sc.name, func(t *testing.T) {
			data := append([]byte(vars), httpsSourceSpec(sc.build, item)...)
			s, err := Decode(data)
			if err != nil {
				t.Fatalf("Decode rejected templated source: %v", err)
			}
			r, _, err := s.Resolve(nil)
			if err != nil {
				t.Fatal(err)
			}
			if got := sourcesOf(r, sc.build)[0].Checksum; got != "sha256:"+sum {
				t.Fatalf("resolved checksum = %q", got)
			}
			if _, _, err := s.Resolve(map[string]string{"SUM": ""}); err == nil {
				t.Fatal("accepted empty checksum after templating sha256: prefix")
			}
			if _, _, err := s.Resolve(map[string]string{"BASE": "http://example.org"}); err == nil {
				t.Fatal("accepted non-HTTPS URL after templating")
			}
		})
	}
}
