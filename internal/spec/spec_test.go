package spec

import (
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
