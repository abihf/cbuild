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
