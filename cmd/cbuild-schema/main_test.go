package main

import (
	"bytes"
	"encoding/json"
	"os"
	"reflect"
	"regexp"
	"testing"

	"github.com/abihf/cbuild/internal/spec"
	"github.com/invopop/jsonschema"
)

// schemaDoc holds only the generated fields these tests assert on.
type schemaDoc struct {
	Required             []string `json:"required"`
	AdditionalProperties *bool    `json:"additionalProperties"`
	Defs                 map[string]struct {
		AdditionalProperties *bool `json:"additionalProperties"`
		Properties           map[string]struct {
			Pattern string `json:"pattern"`
		} `json:"properties"`
		OneOf []struct {
			Required []string `json:"required"`
		} `json:"oneOf"`
		AllOf []struct {
			If struct {
				Required []string `json:"required"`
			} `json:"if"`
		} `json:"allOf"`
	} `json:"$defs"`
}

func TestSchemaMatchesCheckedInAndEmitsConstraints(t *testing.T) {
	var buf bytes.Buffer
	if err := run(&buf); err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile("../../schema/image.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(buf.Bytes(), want) {
		t.Fatal("schema/image.schema.json is stale; regenerate with: go run ./cmd/cbuild-schema > schema/image.schema.json")
	}

	var s schemaDoc
	if err := json.Unmarshal(buf.Bytes(), &s); err != nil {
		t.Fatal(err)
	}
	if want := []string{"name", "image"}; !reflect.DeepEqual(s.Required, want) {
		t.Errorf("root required = %v, want %v", s.Required, want)
	}
	if s.AdditionalProperties == nil || *s.AdditionalProperties {
		t.Error("root object is not closed")
	}

	step := s.Defs["Step"]
	if step.AdditionalProperties == nil || *step.AdditionalProperties {
		t.Error("Step object is not closed")
	}
	if len(step.OneOf) != 2 || !reflect.DeepEqual(step.OneOf[0].Required, []string{"runs"}) || !reflect.DeepEqual(step.OneOf[1].Required, []string{"copy"}) {
		t.Errorf("Step oneOf = %+v, want exactly one of runs or copy", step.OneOf)
	}
	if len(step.AllOf) == 0 || !reflect.DeepEqual(step.AllOf[0].If.Required, []string{"copy"}) {
		t.Errorf("Step has no copy conditional rule")
	}

	// Portability sample: the emitted work-dir pattern must be valid RE2 and keep its shape.
	re, err := regexp.Compile(s.Defs["Build"].Properties["work-dir"].Pattern)
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range []string{"", "/work", "/${DIR}"} {
		if !re.MatchString(v) {
			t.Errorf("work-dir %q rejected", v)
		}
	}
	for _, v := range []string{"work", "/a/..", "//a"} {
		if re.MatchString(v) {
			t.Errorf("work-dir %q accepted", v)
		}
	}
}

func TestApplyRulesMissingStepReturnsError(t *testing.T) {
	r := &jsonschema.Reflector{
		Anonymous:                  true,
		ExpandedStruct:             true,
		FieldNameTag:               "yaml",
		RequiredFromJSONSchemaTags: true,
	}
	root := r.Reflect(&spec.Spec{})
	delete(root.Definitions, "Step")

	err := applyRules(root)
	if err == nil || err.Error() != `schema rules: definition "Step" not found; was the type renamed?` {
		t.Fatalf("applyRules error = %v, want missing Step definition", err)
	}
}
