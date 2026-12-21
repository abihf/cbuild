// Package spec decodes and validates cbuild's declarative image specification.
package spec

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"path"
	"reflect"
	"regexp"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

type Spec struct {
	Name        string            `yaml:"name"`
	Image       string            `yaml:"image"`
	Vars        map[string]string `yaml:"vars"`
	Contents    Contents          `yaml:"contents"`
	Accounts    Accounts          `yaml:"accounts"`
	Paths       []Path            `yaml:"paths"`
	Environment map[string]string `yaml:"environment"`
	WorkDir     string            `yaml:"work-dir"`
	Ports       []string          `yaml:"ports"`
	Entrypoint  []string          `yaml:"entrypoint"`
	Cmd         []string          `yaml:"cmd"`
}
type Contents struct {
	Repositories []string `yaml:"repositories"`
	Keyring      []string `yaml:"keyring"`
	Packages     []string `yaml:"packages"`
	Sources      []Source `yaml:"sources"`
	Copy         []Copy   `yaml:"copy"`
	Builds       []Build  `yaml:"builds"`
}
type Build struct {
	Name        string            `yaml:"name"`
	WorkDir     string            `yaml:"work-dir"`
	Environment map[string]string `yaml:"environment"`
	Contents    BuildContents     `yaml:"contents"`
	Pipeline    []Step            `yaml:"pipeline"`
	Outputs     []Output          `yaml:"outputs"`
}
type BuildContents struct {
	Packages []string `yaml:"packages"`
}

// Source is a named, pinned input. Placement happens through Copy.
type Source struct {
	Name       string `yaml:"name"`
	URL        string `yaml:"url"`
	Checksum   string `yaml:"checksum"`
	Extract    string `yaml:"extract"`
	KeepGitDir bool   `yaml:"keep-git-dir"`
	Mode       string `yaml:"mode"`
	SBOM       bool   `yaml:"sbom"`
}

// Copy places a source or build's filesystem (or part of it) into the image or stage.
type Copy struct {
	From    string   `yaml:"from"`
	Source  string   `yaml:"source"`
	Target  string   `yaml:"target"`
	Include []string `yaml:"include"`
	Exclude []string `yaml:"exclude"`
	Mode    string   `yaml:"mode"`
	UID     int      `yaml:"uid"`
	GID     int      `yaml:"gid"`
	Link    *bool    `yaml:"link"`
}
type Step struct {
	Name        string            `yaml:"name"`
	Runs        string            `yaml:"runs"`
	Copy        *Copy             `yaml:"copy"`
	Network     bool              `yaml:"network"`
	Environment map[string]string `yaml:"environment"`
	Caches      []Cache           `yaml:"caches"`
	Imports     []Import          `yaml:"imports"`
}
type Cache struct {
	Path string `yaml:"path"`
	ID   string `yaml:"id,omitempty"`
}
type Import struct {
	From   string `yaml:"from"`
	Source string `yaml:"source"`
	Target string `yaml:"target"`
}
type Output struct {
	Source string `yaml:"source"`
	Target string `yaml:"target"`
	UID    int    `yaml:"uid"`
	GID    int    `yaml:"gid"`
}
type Accounts struct {
	RunAs  string  `yaml:"run-as"`
	Users  []User  `yaml:"users"`
	Groups []Group `yaml:"groups"`
}
type User struct {
	Name string `yaml:"name"`
	UID  int    `yaml:"uid"`
	GID  int    `yaml:"gid"`
}
type Group struct {
	Name    string   `yaml:"name"`
	GID     int      `yaml:"gid"`
	Members []string `yaml:"members"`
}
type Path struct {
	Type    string `yaml:"type"`
	Path    string `yaml:"path"`
	Content string `yaml:"content"`
	UID     int    `yaml:"uid"`
	GID     int    `yaml:"gid"`
	Mode    string `yaml:"mode"`
}

// Decode strictly rejects unknown YAML keys and trailing documents.
func Decode(data []byte) (*Spec, error) {
	d := yaml.NewDecoder(bytes.NewReader(data))
	d.KnownFields(true)
	var s Spec
	if err := d.Decode(&s); err != nil {
		return nil, err
	}
	var extra any
	if err := d.Decode(&extra); err != io.EOF {
		return nil, fmt.Errorf("expected one YAML document")
	}
	if err := s.Validate(); err != nil {
		return nil, err
	}
	return &s, nil
}

var varName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
var accountName = regexp.MustCompile(`^[a-z_][a-z0-9_-]*$`)
var interpolation = regexp.MustCompile(`\$\$\{([A-Za-z_][A-Za-z0-9_]*)\}|\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)
var cacheID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)

func (s *Spec) Validate() error {
	return s.validate(true)
}

func (s *Spec) validate(allowTemplates bool) error {
	if s.Name == "" || s.Image == "" {
		return fmt.Errorf("name and image are required")
	}
	for k := range s.Vars {
		if !varName.MatchString(k) {
			return fmt.Errorf("invalid variable name %q", k)
		}
	}
	if err := validateEnvironment(s.Environment); err != nil {
		return err
	}
	for _, repository := range s.Contents.Repositories {
		if err := validateHTTPS(repository, allowTemplates); err != nil {
			return fmt.Errorf("repository: %w", err)
		}
	}
	for _, key := range s.Contents.Keyring {
		if err := validateHTTPS(key, allowTemplates); err != nil {
			return fmt.Errorf("keyring: %w", err)
		}
	}
	if err := validateAccounts(s.Accounts, allowTemplates); err != nil {
		return err
	}
	for _, port := range s.Ports {
		if allowTemplates && interpolation.MatchString(port) {
			continue
		}
		parts := strings.Split(port, "/")
		if len(parts) != 2 || parts[1] != "tcp" && parts[1] != "udp" {
			return fmt.Errorf("invalid port %q", port)
		}
		n, err := strconv.Atoi(parts[0])
		if err != nil || n < 1 || n > 65535 {
			return fmt.Errorf("invalid port %q", port)
		}
	}
	// Source and build names share one namespace, so copies can name either.
	names := map[string]bool{}
	for _, src := range s.Contents.Sources {
		if src.Name == "" || names[src.Name] {
			return fmt.Errorf("source and build names must be nonempty and unique: %q", src.Name)
		}
		names[src.Name] = true
		if err := validateSource(src, allowTemplates); err != nil {
			return fmt.Errorf("source %q: %w", src.Name, err)
		}
	}
	for _, b := range s.Contents.Builds {
		if b.Name == "" || names[b.Name] {
			return fmt.Errorf("source and build names must be nonempty and unique: %q", b.Name)
		}
		names[b.Name] = true
		if err := validateEnvironment(b.Environment); err != nil {
			return err
		}
		if b.WorkDir != "" {
			if err := absPath(b.WorkDir, allowTemplates); err != nil {
				return fmt.Errorf("build %q work-dir: %w", b.Name, err)
			}
		}
		steps := map[string]bool{}
		for _, st := range b.Pipeline {
			if st.Name == "" || steps[st.Name] {
				return fmt.Errorf("build %q step names must be nonempty and unique: %q", b.Name, st.Name)
			}
			steps[st.Name] = true
			if err := validateStep(b.Name, st, allowTemplates); err != nil {
				return fmt.Errorf("build %q step %q: %w", b.Name, st.Name, err)
			}
		}
		if err := validateOutputs(b.Outputs, allowTemplates); err != nil {
			return err
		}
	}
	for i, c := range s.Contents.Copy {
		if err := validateCopy(c, allowTemplates); err != nil {
			return fmt.Errorf("contents copy %d: %w", i, err)
		}
	}
	for _, p := range s.Paths {
		if p.Type != "file" && p.Type != "directory" {
			return fmt.Errorf("unsupported path type %q", p.Type)
		}
		if err := absPath(p.Path, allowTemplates); err != nil {
			return err
		}
		if err := validOwnership(p.UID, p.GID); err != nil {
			return fmt.Errorf("path %q ownership: %w", p.Path, err)
		}
		if p.Mode != "" && !(allowTemplates && interpolation.MatchString(p.Mode)) {
			mode, err := strconv.ParseUint(p.Mode, 8, 32)
			if err != nil || mode > 07777 {
				return fmt.Errorf("invalid mode %q", p.Mode)
			}
		}
	}
	if s.WorkDir != "" {
		if err := absPath(s.WorkDir, allowTemplates); err != nil {
			return err
		}
	}
	return nil
}

// validateStep requires exactly one of runs or copy. Run-only fields are
// rejected on copy steps, and copies cannot read from their own build.
func validateStep(build string, st Step, allowTemplates bool) error {
	switch {
	case st.Runs != "" && st.Copy != nil:
		return fmt.Errorf("cannot set both runs and copy")
	case st.Runs == "" && st.Copy == nil:
		return fmt.Errorf("must set runs or copy")
	case st.Copy != nil:
		if st.Network || len(st.Caches) != 0 || len(st.Imports) != 0 || len(st.Environment) != 0 {
			return fmt.Errorf("copy step cannot set network, caches, imports or environment")
		}
		if st.Copy.From == build {
			return fmt.Errorf("cannot copy from itself")
		}
		return validateCopy(*st.Copy, allowTemplates)
	}
	if err := validateEnvironment(st.Environment); err != nil {
		return err
	}
	for _, c := range st.Caches {
		if err := absPath(c.Path, allowTemplates); err != nil {
			return fmt.Errorf("cache path: %w", err)
		}
		if c.ID != "" && !(allowTemplates && interpolation.MatchString(c.ID)) && !cacheID.MatchString(c.ID) {
			return fmt.Errorf("invalid cache id %q", c.ID)
		}
	}
	for _, imp := range st.Imports {
		if imp.From == "" {
			return fmt.Errorf("import from must be nonempty")
		}
		if imp.From == build {
			return fmt.Errorf("cannot import from itself")
		}
		if err := absPath(imp.Source, allowTemplates); err != nil {
			return fmt.Errorf("import source: %w", err)
		}
		if err := absPath(imp.Target, allowTemplates); err != nil {
			return fmt.Errorf("import target: %w", err)
		}
	}
	return nil
}

// validateCopy checks one copy; source-kind rules (plain files take no filters)
// need the resolved references and live in Resolve.
func validateCopy(c Copy, allowTemplates bool) error {
	if c.From == "" {
		return fmt.Errorf("copy from must be nonempty")
	}
	if err := absPath(c.Target, allowTemplates); err != nil {
		return fmt.Errorf("copy target: %w", err)
	}
	// "/" equals omitting source for trees; plain-file rules reject any source.
	if c.Source != "" && c.Source != "/" {
		if err := absPath(c.Source, allowTemplates); err != nil {
			return fmt.Errorf("copy source: %w", err)
		}
	}
	for _, p := range append(append([]string{}, c.Include...), c.Exclude...) {
		if err := relPattern(p, allowTemplates); err != nil {
			return fmt.Errorf("copy filter: %w", err)
		}
	}
	if err := validOwnership(c.UID, c.GID); err != nil {
		return fmt.Errorf("copy ownership: %w", err)
	}
	return validMode(c.Mode, allowTemplates)
}

// validMode accepts an empty mode (unset) or quoted octal up to 07777.
func validMode(m string, allowTemplates bool) error {
	if m == "" || allowTemplates && interpolation.MatchString(m) {
		return nil
	}
	mode, err := strconv.ParseUint(m, 8, 32)
	if err != nil || mode > 07777 {
		return fmt.Errorf("invalid mode %q", m)
	}
	return nil
}

func absPath(p string, allowTemplates bool) error {
	if allowTemplates && interpolation.MatchString(p) {
		return nil
	}
	if !strings.HasPrefix(p, "/") || path.Clean(p) != p || p == "/" {
		return fmt.Errorf("must be a clean absolute non-root path: %q", p)
	}
	return nil
}

// validateSource checks a pinned Git source or an HTTPS file source, which may
// carry an optional SHA-256 checksum and an explicit extract mode. Errors never
// echo the raw URL, since it may be malformed or carry credentials.
func validateSource(f Source, allowTemplates bool) error {
	if !(allowTemplates && interpolation.MatchString(f.URL)) {
		u, err := url.Parse(strings.TrimPrefix(f.URL, "git+"))
		if err != nil {
			return fmt.Errorf("source URL is malformed")
		}
		if u.User != nil {
			return fmt.Errorf("source URL must not contain credentials")
		}
		if u.Scheme != "https" || u.Hostname() == "" {
			return fmt.Errorf("source URL must be an HTTPS URL with a host")
		}
	}
	if strings.HasPrefix(f.URL, "git+") {
		if f.Mode != "" {
			return fmt.Errorf("mode is only allowed for plain HTTPS files")
		}
		if f.Extract != "" {
			return fmt.Errorf("git source cannot use extract")
		}
		ref := ""
		if i := strings.LastIndexByte(f.URL, '#'); i >= 0 {
			ref = f.URL[i+1:]
		}
		if allowTemplates && (interpolation.MatchString(ref) || interpolation.MatchString(f.Checksum)) {
			return nil
		}
		sum, err := hex.DecodeString(ref)
		if (len(sum) != 20 && len(sum) != 32) || err != nil || (f.Checksum != "" && ref != f.Checksum) {
			return fmt.Errorf("must be a commit-pinned git URL with matching optional checksum")
		}
		return nil
	}
	if f.KeepGitDir && !(allowTemplates && interpolation.MatchString(f.URL)) {
		return fmt.Errorf("keep-git-dir requires a git source")
	}
	if f.Mode != "" {
		if f.Extract != "" && !(allowTemplates && interpolation.MatchString(f.Extract)) {
			return fmt.Errorf("mode is only allowed for plain HTTPS files")
		}
		if !(allowTemplates && interpolation.MatchString(f.Mode)) {
			mode, err := strconv.ParseUint(f.Mode, 8, 32)
			if err != nil || mode > 07777 {
				return fmt.Errorf("invalid mode %q", f.Mode)
			}
		}
	}
	if f.Extract != "" && f.Extract != "tar" && f.Extract != "zip" && !(allowTemplates && interpolation.MatchString(f.Extract)) {
		return fmt.Errorf("unsupported extract %q", f.Extract)
	}
	if f.Checksum != "" && !(allowTemplates && interpolation.MatchString(f.Checksum)) {
		sum, err := hex.DecodeString(strings.TrimPrefix(f.Checksum, "sha256:"))
		if err != nil || len(sum) != sha256.Size {
			return fmt.Errorf("checksum must be 64 hex characters, optionally prefixed with sha256:")
		}
	}
	return nil
}

func validateHTTPS(raw string, allowTemplates bool) error {
	if allowTemplates && interpolation.MatchString(raw) {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return fmt.Errorf("must be an HTTPS URL: %q", raw)
	}
	return nil
}
func relPattern(p string, allowTemplates bool) error {
	if p == "" || strings.HasPrefix(p, "/") {
		return fmt.Errorf("must be a nonempty relative pattern: %q", p)
	}
	return pattern(p, allowTemplates)
}
func pattern(p string, allowTemplates bool) error {
	if allowTemplates && interpolation.MatchString(p) {
		return nil
	}
	if p == "" || strings.Contains(p, "\\") || path.Clean(p) != p || p == ".." || strings.HasPrefix(p, "../") {
		return fmt.Errorf("invalid or escaping pattern %q", p)
	}
	if _, err := path.Match(p, ""); err != nil {
		return err
	}
	return nil
}
func validateOutputs(out []Output, allowTemplates bool) error {
	targets := []string{}
	for _, o := range out {
		if err := validOwnership(o.UID, o.GID); err != nil {
			return fmt.Errorf("output ownership: %w", err)
		}
		if err := absPath(o.Source, allowTemplates); err != nil {
			return fmt.Errorf("output source: %w", err)
		}
		if err := absPath(o.Target, allowTemplates); err != nil {
			return fmt.Errorf("output target: %w", err)
		}
		for _, t := range targets {
			if o.Target == t || strings.HasPrefix(o.Target, t+"/") || strings.HasPrefix(t, o.Target+"/") {
				return fmt.Errorf("overlapping output targets %q and %q", t, o.Target)
			}
		}
		targets = append(targets, o.Target)
	}
	return nil
}

func validOwnership(uid, gid int) error {
	if err := validID(uid); err != nil {
		return fmt.Errorf("uid: %w", err)
	}
	if err := validID(gid); err != nil {
		return fmt.Errorf("gid: %w", err)
	}
	return nil
}

// Resolve applies declared build-arg overrides and declaratively expands ${NAME}.
// Write $${NAME} to preserve a literal ${NAME}; step scripts remain unchanged.
func (s *Spec) Resolve(overrides map[string]string) (*Spec, map[string]string, error) {
	vars := map[string]string{}
	for k, v := range s.Vars {
		vars[k] = v
	}
	for k, v := range overrides {
		if _, ok := vars[k]; !ok {
			return nil, nil, fmt.Errorf("unknown build arg %q", k)
		}
		vars[k] = v
	}
	data, err := json.Marshal(s)
	if err != nil {
		return nil, nil, err
	}
	var r Spec
	if err := json.Unmarshal(data, &r); err != nil {
		return nil, nil, err
	}
	for bi := range r.Contents.Builds {
		b := &r.Contents.Builds[bi]
		for si := range b.Pipeline {
			st := &b.Pipeline[si]
			for ii := range st.Imports {
				imp := &st.Imports[ii]
				for _, field := range []*string{&imp.From, &imp.Source, &imp.Target} {
					if err := expand(field, vars); err != nil {
						return nil, nil, fmt.Errorf("build %q step %q import: %w", b.Name, st.Name, err)
					}
				}
			}
		}
	}
	if err := expandSpec(&r, vars); err != nil {
		return nil, nil, err
	}
	if err := r.validate(false); err != nil {
		return nil, nil, err
	}
	builds := map[string]bool{}
	for _, b := range r.Contents.Builds {
		builds[b.Name] = true
	}
	for _, b := range r.Contents.Builds {
		for _, st := range b.Pipeline {
			for _, imp := range st.Imports {
				if !builds[imp.From] {
					return nil, nil, fmt.Errorf("build %q step %q import references unknown build %q", b.Name, st.Name, imp.From)
				}
			}
		}
	}
	sources := map[string]Source{}
	for _, src := range r.Contents.Sources {
		sources[src.Name] = src
	}
	for _, c := range r.Contents.Copy {
		if err := resolveCopy("contents", c, sources, builds); err != nil {
			return nil, nil, err
		}
	}
	for _, b := range r.Contents.Builds {
		for _, st := range b.Pipeline {
			if st.Copy != nil {
				if err := resolveCopy(fmt.Sprintf("build %q step %q", b.Name, st.Name), *st.Copy, sources, builds); err != nil {
					return nil, nil, err
				}
			}
		}
	}
	return &r, vars, nil
}

// resolveCopy checks that from names a source or build. A plain HTTPS file is
// one file, so it takes no source path or filters.
func resolveCopy(owner string, c Copy, sources map[string]Source, builds map[string]bool) error {
	if src, ok := sources[c.From]; ok {
		plain := !strings.HasPrefix(src.URL, "git+") && src.Extract == ""
		if plain && (c.Source != "" || len(c.Include) != 0 || len(c.Exclude) != 0) {
			return fmt.Errorf("%s copy from plain file %q cannot set source, include or exclude", owner, c.From)
		}
		return nil
	}
	if !builds[c.From] {
		return fmt.Errorf("%s copy references unknown source or build %q", owner, c.From)
	}
	return nil
}

func expand(s *string, vars map[string]string) error {
	var missing string
	*s = interpolation.ReplaceAllStringFunc(*s, func(m string) string {
		literal := strings.HasPrefix(m, "$$")
		start := 2
		if literal {
			start = 3
		}
		k := m[start : len(m)-1]
		if literal {
			return "${" + k + "}"
		}
		v, ok := vars[k]
		if !ok {
			missing = k
		}
		return v
	})
	if missing != "" {
		return fmt.Errorf("unknown variable %q", missing)
	}
	return nil
}
func expandSpec(s *Spec, vars map[string]string) error {
	return walk(reflect.ValueOf(s), vars)
}

func walk(v reflect.Value, vars map[string]string) error {
	switch v.Kind() {
	case reflect.Pointer:
		if !v.IsNil() {
			return walk(v.Elem(), vars)
		}
	case reflect.Interface:
		if !v.IsNil() {
			return walk(v.Elem(), vars)
		}
	case reflect.Struct:
		t := v.Type()
		if t == reflect.TypeOf(Import{}) {
			return nil
		}
		for i := 0; i < v.NumField(); i++ {
			if !v.Field(i).CanAddr() {
				continue
			}
			if t.Field(i).Name == "Runs" || (v.Type() == reflect.TypeOf(Spec{}) && t.Field(i).Name == "Vars") {
				continue
			}
			if err := walk(v.Field(i), vars); err != nil {
				return err
			}
		}
	case reflect.Slice:
		for i := 0; i < v.Len(); i++ {
			if err := walk(v.Index(i), vars); err != nil {
				return err
			}
		}
	case reflect.Map:
		iter := v.MapRange()
		for iter.Next() {
			value := reflect.New(iter.Value().Type()).Elem()
			value.Set(iter.Value())
			if err := walk(value, vars); err != nil {
				return err
			}
			v.SetMapIndex(iter.Key(), value)
		}
	case reflect.String:
		s := v.String()
		if err := expand(&s, vars); err != nil {
			return err
		}
		v.SetString(s)
	}
	return nil
}

func validateEnvironment(env map[string]string) error {
	for k := range env {
		if !varName.MatchString(k) {
			return fmt.Errorf("invalid environment variable name %q", k)
		}
	}
	return nil
}

func validateAccounts(a Accounts, allowTemplates bool) error {
	// Root is supplied by the base image and is implicit unless the image task
	// changes that contract; declarations must not duplicate its name or ID.
	users := map[string]bool{"root": true}
	userIDs := map[int]string{0: "root"}
	for _, u := range a.Users {
		if !accountName.MatchString(u.Name) && !(allowTemplates && interpolation.MatchString(u.Name)) {
			return fmt.Errorf("invalid user name %q", u.Name)
		}
		if err := validID(u.UID); err != nil {
			return fmt.Errorf("user %q uid: %w", u.Name, err)
		}
		if err := validID(u.GID); err != nil {
			return fmt.Errorf("user %q gid: %w", u.Name, err)
		}
		if users[u.Name] {
			return fmt.Errorf("duplicate user name %q", u.Name)
		}
		if prev, ok := userIDs[u.UID]; ok {
			return fmt.Errorf("duplicate user uid %d (%s and %s)", u.UID, prev, u.Name)
		}
		users[u.Name], userIDs[u.UID] = true, u.Name
	}
	groups := map[string]bool{"root": true}
	groupIDs := map[int]string{0: "root"}
	for _, g := range a.Groups {
		if !accountName.MatchString(g.Name) && !(allowTemplates && interpolation.MatchString(g.Name)) {
			return fmt.Errorf("invalid group name %q", g.Name)
		}
		if err := validID(g.GID); err != nil {
			return fmt.Errorf("group %q gid: %w", g.Name, err)
		}
		if groups[g.Name] {
			return fmt.Errorf("duplicate group name %q", g.Name)
		}
		if prev, ok := groupIDs[g.GID]; ok {
			return fmt.Errorf("duplicate group gid %d (%s and %s)", g.GID, prev, g.Name)
		}
		groups[g.Name], groupIDs[g.GID] = true, g.Name
		for _, member := range g.Members {
			if !users[member] && !(allowTemplates && interpolation.MatchString(member)) {
				return fmt.Errorf("group %q references unknown user %q", g.Name, member)
			}
		}
	}
	if a.RunAs != "" && !users[a.RunAs] && !(allowTemplates && interpolation.MatchString(a.RunAs)) {
		return fmt.Errorf("run-as references unknown user %q", a.RunAs)
	}
	for _, u := range a.Users {
		if _, ok := groupIDs[u.GID]; !ok {
			return fmt.Errorf("user %q references unknown primary gid %d", u.Name, u.GID)
		}
	}
	return nil
}

func validID(id int) error {
	if id < 0 || uint64(id) > uint64(^uint32(0)) {
		return fmt.Errorf("must be in range 0..%d", uint64(^uint32(0)))
	}
	return nil
}
