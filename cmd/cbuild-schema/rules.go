package main

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/invopop/jsonschema"
)

// Regex fragments mirror internal/spec. Patterns avoid lookaheads so they work
// in RE2-based validators (jv) as well as ECMA ones (Ajv). A template is any
// value containing ${NAME} or $${NAME}; the Go decoder defers those values.
const (
	tmplRef     = `\$\{[A-Za-z_][A-Za-z0-9_]*\}`
	tmplAny     = `[\s\S]*` + tmplRef + `[\s\S]*`
	varName     = `[A-Za-z_][A-Za-z0-9_]*`
	accountName = `[a-z_][a-z0-9_-]*`
	cacheID     = `[A-Za-z0-9][A-Za-z0-9_.-]*`
	scheme      = `[Hh][Tt][Tt][Pp][Ss]`

	// A path segment is non-empty and not "." or "..". segNoBS also rejects
	// backslash, which Go rejects for relative copy filters.
	seg     = `(?:[^/.][^/]*|\.[^/.][^/]*|\.\.[^/]+)`
	segNoBS = `(?:[^/.\\][^/\\]*|\.[^/.\\][^/\\]*|\.\.[^/\\]+)`

	absPath    = `/` + seg + `(?:/` + seg + `)*`
	relPattern = `\.|` + segNoBS + `(?:/` + segNoBS + `)*`

	// Repository and keyring URLs keep the lowercase https:// prefix that
	// inputs.validateAPK checks case-sensitively, and may carry userinfo.
	repoURL = `https://[^/?#]+(?:[/?#].*)?`
	// Source URLs must be HTTPS without userinfo; url.Parse ignores scheme case.
	sourceURL = scheme + `://[^/?#@]+(?:[/?#].*)?`
	gitBase   = `git\+` + scheme + `://[^/?#@]+[^#]*`
	// gitURL is HTTPS-shaped; gitPin additionally requires a 40- or 64-hex commit fragment.
	gitURL   = gitBase + `(?:#.*)?`
	gitPin   = gitBase + `#(?:[0-9a-fA-F]{40}|[0-9a-fA-F]{64})`
	gitSum   = `[0-9a-fA-F]{40}|[0-9a-fA-F]{64}`
	httpsSum = `(?:sha256:)?[0-9a-fA-F]{64}`
	modeBody = `0*[0-7]{1,4}`
	portBody = `\+?[0-9]+/(?:tcp|udp)`
)

// filesPattern is a copy include/exclude filter. It rejects a leading slash before the template allowance, as Go does.
const filesPattern = `^(?:` + relPattern + `|(?:[^/][\s\S]*)?` + tmplRef + `[\s\S]*)$`

// pattern anchors body. tmpl also accepts any template value, and empty also accepts "".
func pattern(body string, tmpl, empty bool) string {
	alts := []string{body}
	if tmpl {
		alts = append(alts, tmplAny)
	}
	if empty {
		alts = append(alts, "")
	}
	return `^(?:` + strings.Join(alts, "|") + `)$`
}

func match(body string, tmpl, empty bool) *jsonschema.Schema {
	return &jsonschema.Schema{Type: "string", Pattern: pattern(body, tmpl, empty)}
}

func u64(n uint64) *uint64 { return &n }

// idRange bounds a uid or gid to the 32-bit range accepted by validID.
func idRange(s *jsonschema.Schema, minimum int) {
	s.Minimum = json.Number(strconv.Itoa(minimum))
	s.Maximum = json.Number("4294967295")
}

type field struct {
	name   string
	schema *jsonschema.Schema
}

func on(name string, s *jsonschema.Schema) field { return field{name, s} }

// props builds a schema that constrains only the named properties, optionally requiring some.
func props(required []string, fields ...field) *jsonschema.Schema {
	s := &jsonschema.Schema{Properties: jsonschema.NewProperties(), Required: required}
	for _, f := range fields {
		s.Properties.Set(f.name, f.schema)
	}
	return s
}

func maxLen0() *jsonschema.Schema {
	return &jsonschema.Schema{Type: "string", MaxLength: u64(0)}
}

// editor looks up reflected definitions and properties. A missing target is
// recorded as the first error and replaced by an empty placeholder, so rule
// code keeps running without touching nil maps.
type editor struct {
	defs jsonschema.Definitions
	err  error
}

func placeholder() *jsonschema.Schema {
	return &jsonschema.Schema{Properties: jsonschema.NewProperties()}
}

func (e *editor) fail(format string, args ...any) {
	if e.err == nil {
		e.err = fmt.Errorf("schema rules: "+format, args...)
	}
}

func (e *editor) def(name string) *jsonschema.Schema {
	if d := e.defs[name]; d != nil {
		return d
	}
	e.fail("definition %q not found; was the type renamed?", name)
	return placeholder()
}

func (e *editor) prop(s *jsonschema.Schema, name string) *jsonschema.Schema {
	if s.Properties != nil {
		if p, ok := s.Properties.Get(name); ok {
			return p
		}
	}
	e.fail("property %q not found; was the field renamed?", name)
	return placeholder()
}

func (e *editor) items(s *jsonschema.Schema) *jsonschema.Schema {
	if s.Items != nil {
		return s.Items
	}
	e.fail("property is not an array")
	return placeholder()
}

// applyRules adds the authoring constraints that reflection cannot derive from
// cbuild's Go types. Go validation remains authoritative for the rest.
func applyRules(root *jsonschema.Schema) error {
	e := &editor{defs: root.Definitions}

	root.Required = []string{"name", "image"}
	e.prop(root, "name").MinLength = u64(1)
	e.prop(root, "image").MinLength = u64(1)
	e.prop(root, "vars").PropertyNames = match(varName, false, false)
	e.prop(root, "environment").PropertyNames = match(varName, false, false)
	e.prop(root, "work-dir").Pattern = pattern(absPath, true, true)
	e.items(e.prop(root, "ports")).Pattern = pattern(portBody, true, false)

	contents := e.def("Contents")
	e.items(e.prop(contents, "repositories")).Pattern = pattern(repoURL, true, false)
	e.items(e.prop(contents, "keyring")).Pattern = pattern(repoURL, true, false)

	accounts := e.def("Accounts")
	e.prop(accounts, "run-as").Pattern = pattern(accountName, true, true)

	user := e.def("User")
	user.Required = []string{"name", "uid"}
	e.prop(user, "name").Pattern = pattern(accountName, true, false)
	idRange(e.prop(user, "uid"), 1) // uid 0 duplicates the implicit root account.
	idRange(e.prop(user, "gid"), 0) // gid defaults to root's group.

	group := e.def("Group")
	group.Required = []string{"name", "gid"}
	e.prop(group, "name").Pattern = pattern(accountName, true, false)
	idRange(e.prop(group, "gid"), 1) // gid 0 duplicates the implicit root group.
	e.items(e.prop(group, "members")).Pattern = pattern(accountName, true, false)

	path := e.def("Path")
	path.Required = []string{"type", "path"}
	e.prop(path, "type").Enum = []any{"file", "directory"}
	e.prop(path, "path").Pattern = pattern(absPath, true, false)
	e.prop(path, "mode").Pattern = pattern(modeBody, true, true)
	idRange(e.prop(path, "uid"), 0)
	idRange(e.prop(path, "gid"), 0)

	build := e.def("Build")
	build.Required = []string{"name"}
	e.prop(build, "name").MinLength = u64(1)
	e.prop(build, "environment").PropertyNames = match(varName, false, false)
	e.prop(build, "work-dir").Pattern = pattern(absPath, true, true)

	source := e.def("Source")
	source.Required = []string{"name", "url"}
	e.prop(source, "name").MinLength = u64(1)
	e.prop(source, "extract").AnyOf = []*jsonschema.Schema{
		{Enum: []any{"", "tar", "zip"}},
		{Type: "string", Pattern: tmplAny},
	}
	e.prop(source, "mode").Pattern = pattern(modeBody, true, true)
	source.AllOf = []*jsonschema.Schema{
		{ // Git sources take no mode or extract; their URL is HTTPS-shaped.
			If: props([]string{"url"}, on("url", &jsonschema.Schema{Type: "string", Pattern: `^git\+`})),
			Then: props(nil,
				on("url", match(gitURL, true, false)),
				on("checksum", match(gitSum, true, true)),
				on("mode", maxLen0()),
				on("extract", maxLen0()),
			),
			Else: props(nil,
				on("url", match(sourceURL, true, false)),
				on("checksum", match(httpsSum, true, true)),
			),
		},
		{ // Without a templated checksum, a Git URL must pin a commit in its fragment.
			If: props([]string{"url"},
				on("url", &jsonschema.Schema{Type: "string", Pattern: `^git\+`}),
				on("checksum", &jsonschema.Schema{Not: &jsonschema.Schema{Type: "string", Pattern: tmplRef}}),
			),
			Then: props(nil, on("url", match(gitPin, true, false))),
		},
		{ // A literal archive extract unpacks the file, so mode must stay empty.
			If:   props([]string{"extract"}, on("extract", &jsonschema.Schema{Enum: []any{"tar", "zip"}})),
			Then: props(nil, on("mode", maxLen0())),
		},
		{ // keep-git-dir needs a Git source unless the URL is a template.
			If:   props([]string{"keep-git-dir"}, on("keep-git-dir", &jsonschema.Schema{Const: true})),
			Then: props(nil, on("url", match(`git\+.*`, true, false))),
		},
	}

	step := e.def("Step")
	step.Required = []string{"name"}
	e.prop(step, "name").MinLength = u64(1)
	e.prop(step, "runs").MinLength = u64(1)
	e.prop(step, "environment").PropertyNames = match(varName, false, false)
	// Exactly one of runs or copy.
	step.OneOf = []*jsonschema.Schema{props([]string{"runs"}), props([]string{"copy"})}
	step.AllOf = []*jsonschema.Schema{
		{ // Copy steps take none of the run-only fields.
			If: props([]string{"copy"}),
			Then: props(nil,
				on("network", &jsonschema.Schema{Const: false}),
				on("caches", &jsonschema.Schema{MaxItems: u64(0)}),
				on("imports", &jsonschema.Schema{MaxItems: u64(0)}),
				on("environment", &jsonschema.Schema{MaxProperties: u64(0)}),
			),
		},
	}

	copyDef := e.def("Copy")
	copyDef.Required = []string{"from", "target"}
	e.prop(copyDef, "from").MinLength = u64(1)
	e.prop(copyDef, "source").Pattern = pattern(`/|`+absPath, true, true) // "/" equals omitting source for trees
	e.prop(copyDef, "target").Pattern = pattern(absPath, true, false)
	e.items(e.prop(copyDef, "include")).Pattern = filesPattern
	e.items(e.prop(copyDef, "exclude")).Pattern = filesPattern
	e.prop(copyDef, "mode").Pattern = pattern(modeBody, true, true)
	idRange(e.prop(copyDef, "uid"), 0)
	idRange(e.prop(copyDef, "gid"), 0)

	cache := e.def("Cache")
	cache.Required = []string{"path"}
	e.prop(cache, "path").Pattern = pattern(absPath, true, false)
	e.prop(cache, "id").Pattern = pattern(cacheID, true, true)

	imp := e.def("Import")
	imp.Required = []string{"from", "source", "target"}
	e.prop(imp, "from").MinLength = u64(1)
	e.prop(imp, "source").Pattern = pattern(absPath, true, false)
	e.prop(imp, "target").Pattern = pattern(absPath, true, false)

	output := e.def("Output")
	output.Required = []string{"source", "target"}
	e.prop(output, "source").Pattern = pattern(absPath, true, false)
	e.prop(output, "target").Pattern = pattern(absPath, true, false)
	idRange(e.prop(output, "uid"), 0)
	idRange(e.prop(output, "gid"), 0)

	return e.err
}
