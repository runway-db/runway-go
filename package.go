package runway

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"slices"
)

// FormatVersion is the only package format this library understands.
const FormatVersion = 2

// EntryType distinguishes changes from plan markers.
type EntryType string

const (
	EntryChange EntryType = "change"
	EntryPlan   EntryType = "plan"
)

// EntryRef identifies a change revision or a plan marker. Revision is 0 for plans.
type EntryRef struct {
	Type     EntryType `json:"type"`
	Name     string    `json:"name"`
	Revision int       `json:"revision,omitempty"`
}

// Change returns a reference to revision rev of change name.
func Change(name string, rev int) EntryRef {
	return EntryRef{Type: EntryChange, Name: name, Revision: rev}
}

// Plan returns a reference to the plan marker name.
func Plan(name string) EntryRef { return EntryRef{Type: EntryPlan, Name: name} }

func (r EntryRef) String() string {
	if r.Type == EntryPlan {
		return "@" + r.Name
	}
	if r.Revision == 0 {
		return r.Name // a requirement: any revision
	}
	return fmt.Sprintf("%s@%d", r.Name, r.Revision)
}

// Dependency is another package this one depends on, and what it requires
// from it. Change requirements have no revision: any revision of the change
// in the dependency's sequence meets them.
type Dependency struct {
	Name     string     `json:"name"`
	Requires []EntryRef `json:"requires"`
}

// Package is a loaded format 2 package. Engine data is read on demand by the
// migrator, so loading a package is cheap and never touches other engines.
type Package struct {
	Name          string       `json:"name"`
	Format        int          `json:"format"`
	Release       bool         `json:"release"`
	Engines       []string     `json:"engines"`
	Dependencies  []Dependency `json:"dependencies"`
	Vars          []Var        `json:"vars"`
	RunwayVersion string       `json:"runway_version"`

	fsys fs.FS
}

// Load reads package.json from the root of fsys. fsys may be an exploded
// directory (os.DirFS, embed.FS via fs.Sub) or a zip archive (*zip.Reader).
func Load(fsys fs.FS) (*Package, error) {
	var p Package
	if err := readJSON(fsys, "package.json", &p); err != nil {
		return nil, err
	}
	if p.Format != FormatVersion {
		return nil, &UnsupportedFormatError{Package: p.Name, Format: p.Format}
	}
	if p.Name == "" {
		return nil, errors.New("runway: package.json: missing name")
	}
	for i, d := range p.Dependencies {
		for j, r := range d.Requires {
			if r.Name == "" || (r.Type != EntryChange && r.Type != EntryPlan) {
				return nil, fmt.Errorf("runway: package %q: dependencies[%d].requires[%d]: invalid requirement %+v", p.Name, i, j, r)
			}
		}
	}
	for i, v := range p.Vars {
		if v.Name == "" || slices.ContainsFunc(p.Vars[:i], func(d Var) bool { return d.Name == v.Name }) {
			return nil, fmt.Errorf("runway: package %q: vars[%d]: missing or duplicate name %q", p.Name, i, v.Name)
		}
	}
	p.fsys = fsys
	return &p, nil
}

// FS returns the filesystem the package was loaded from.
func (p *Package) FS() fs.FS { return p.fsys }

// HasEngine reports whether the package was compiled for engine.
func (p *Package) HasEngine(engine string) bool { return slices.Contains(p.Engines, engine) }

func (r EntryRef) validate() error {
	switch r.Type {
	case EntryChange:
		if r.Name == "" || r.Revision < 1 {
			return fmt.Errorf("invalid change reference %q (revision %d)", r.Name, r.Revision)
		}
	case EntryPlan:
		if r.Name == "" || r.Revision != 0 {
			return fmt.Errorf("invalid plan reference %q", r.Name)
		}
	default:
		return fmt.Errorf("unknown entry type %q", r.Type)
	}
	return nil
}

// --- engine data ---------------------------------------------------------

type sequenceEntry struct {
	EntryRef
	Released bool `json:"released"`
}

type metadata struct {
	Sequence    []sequenceEntry `json:"sequence"`
	VerifyAfter []EntryRef      `json:"verify_after"`
}

// Step is one compiled script step: exactly one of SQL or Copy is set.
type Step struct {
	SQL    SQL       `json:"sql,omitempty"`
	Copy   *CopySpec `json:"copy,omitempty"`
	Source Source    `json:"source"`
}

// Source points at the original project file a step came from.
type Source struct {
	File string `json:"file"`
	Line int    `json:"line"`
}

func (s Source) String() string { return fmt.Sprintf("%s:%d", s.File, s.Line) }

// CopySpec describes a bulk load of a CSV data file into a table.
type CopySpec struct {
	Table     string   `json:"table"`
	Columns   []string `json:"columns"`
	File      string   `json:"file"`
	Format    string   `json:"format"`
	Header    bool     `json:"header"`
	Delimiter string   `json:"delimiter"`
	Quote     string   `json:"quote"`
	Null      *string  `json:"null"`
}

// NullString returns the unquoted field value that means SQL NULL.
func (c *CopySpec) NullString() string {
	if c.Null == nil {
		return ""
	}
	return *c.Null
}

// DelimiterRune returns the field delimiter (default ',').
func (c *CopySpec) DelimiterRune() rune { return firstRune(c.Delimiter, ',') }

// QuoteRune returns the quote character (default '"').
func (c *CopySpec) QuoteRune() rune { return firstRune(c.Quote, '"') }

func firstRune(s string, def rune) rune {
	for _, r := range s {
		return r
	}
	return def
}

type script struct {
	Steps []Step `json:"steps"`
}

// entry is a sequence entry with everything loaded that's needed to run it.
type entry struct {
	EntryRef
	released   bool
	hash       string
	revertHash *string
	dir        string // change directory, relative to the package root
	deploy     []Step
	revert     []Step // nil if there is no revert script
	hasRevert  bool
	verify     []Step
	// requires: the changes of this package right before this one, from
	// change.json. requiresKnown is false for packages built by runway
	// 0.1.x, which don't record it.
	requires      []EntryRef
	requiresKnown bool
}

// enginePackage is a package's data for one engine.
type enginePackage struct {
	pkg         *Package
	sequence    []*entry
	byRef       map[EntryRef]*entry
	verifyAfter []EntryRef
	vars        map[string]string // resolved run-time variable values
}

func (p *Package) loadEngine(engine string) (*enginePackage, error) {
	if !p.HasEngine(engine) {
		return nil, &EngineNotInPackageError{Package: p.Name, Engine: engine}
	}
	base := path.Join("engines", engine)
	var md metadata
	if err := readJSON(p.fsys, path.Join(base, "metadata.json"), &md); err != nil {
		return nil, p.wrap(err)
	}
	ep := &enginePackage{pkg: p, byRef: make(map[EntryRef]*entry, len(md.Sequence)), verifyAfter: md.VerifyAfter}
	for i, se := range md.Sequence {
		if err := se.validate(); err != nil {
			return nil, fmt.Errorf("runway: package %q: %s sequence[%d]: %w", p.Name, engine, i, err)
		}
		if _, dup := ep.byRef[se.EntryRef]; dup {
			return nil, fmt.Errorf("runway: package %q: %s sequence lists %s twice", p.Name, engine, se.EntryRef)
		}
		e := &entry{EntryRef: se.EntryRef, released: se.Released}
		if err := p.loadEntry(base, e); err != nil {
			return nil, p.wrap(err)
		}
		ep.sequence = append(ep.sequence, e)
		ep.byRef[e.EntryRef] = e
	}
	for _, e := range ep.sequence {
		for _, r := range e.requires {
			if _, ok := ep.byRef[r]; !ok {
				return nil, &UnknownChangeError{Package: p.Name, Engine: engine, By: &e.EntryRef, Change: r}
			}
		}
	}
	for _, v := range md.VerifyAfter {
		ref := Change(v.Name, v.Revision)
		if _, ok := ep.byRef[ref]; !ok {
			return nil, &UnknownChangeError{Package: p.Name, Engine: engine, Change: ref}
		}
	}
	return ep, nil
}

func (p *Package) loadEntry(base string, e *entry) error {
	if e.Type == EntryPlan {
		var plan struct {
			Name string `json:"name"`
			Hash string `json:"hash"`
		}
		if err := readJSON(p.fsys, path.Join(base, "plans", e.Name, "plan.json"), &plan); err != nil {
			return err
		}
		e.hash = plan.Hash
		return nil
	}
	e.dir = path.Join(base, "changes", fmt.Sprintf("%s@%d", e.Name, e.Revision))
	var ch struct {
		Hash       string  `json:"hash"`
		RevertHash *string `json:"revert_hash"`
		Requires   *[]struct {
			Name     string `json:"name"`
			Revision int    `json:"revision"`
		} `json:"requires"`
	}
	if err := readJSON(p.fsys, path.Join(e.dir, "change.json"), &ch); err != nil {
		return err
	}
	e.hash, e.revertHash = ch.Hash, ch.RevertHash
	if ch.Requires != nil {
		e.requiresKnown = true
		for _, r := range *ch.Requires {
			e.requires = append(e.requires, Change(r.Name, r.Revision))
		}
	}
	var err error
	if e.deploy, _, err = p.loadScript(e.dir, "deploy.json", true); err != nil {
		return err
	}
	if e.revert, e.hasRevert, err = p.loadScript(e.dir, "revert.json", false); err != nil {
		return err
	}
	if e.verify, _, err = p.loadScript(e.dir, "verify.json", false); err != nil {
		return err
	}
	return nil
}

func (p *Package) loadScript(dir, name string, required bool) ([]Step, bool, error) {
	file := path.Join(dir, name)
	if !required {
		if _, err := fs.Stat(p.fsys, file); errors.Is(err, fs.ErrNotExist) {
			return nil, false, nil
		}
	}
	var s script
	if err := readJSON(p.fsys, file, &s); err != nil {
		return nil, false, err
	}
	for i, st := range s.Steps {
		if (st.SQL == nil) == (st.Copy == nil) {
			return nil, false, fmt.Errorf("%s: step %d must have exactly one of sql or copy", file, i)
		}
		for _, v := range st.SQL.Vars() {
			if !slices.ContainsFunc(p.Vars, func(d Var) bool { return d.Name == v }) {
				return nil, false, fmt.Errorf("%s: step %d uses variable %q, which package.json does not declare", file, i, v)
			}
		}
		if st.Copy != nil {
			if st.Copy.Format != "" && st.Copy.Format != "csv" {
				return nil, false, fmt.Errorf("%s: step %d: unsupported copy format %q", file, i, st.Copy.Format)
			}
			if st.Copy.Table == "" || st.Copy.File == "" || len(st.Copy.Columns) == 0 {
				return nil, false, fmt.Errorf("%s: step %d: copy needs table, columns and file", file, i)
			}
			if _, err := fs.Stat(p.fsys, path.Join(dir, st.Copy.File)); err != nil {
				return nil, false, fmt.Errorf("%s: step %d: %w", file, i, err)
			}
		}
	}
	return s.Steps, true, nil
}

func (p *Package) wrap(err error) error { return fmt.Errorf("runway: package %q: %w", p.Name, err) }

func readJSON(fsys fs.FS, name string, v any) error {
	b, err := fs.ReadFile(fsys, name)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(b, v); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	return nil
}

// resolve gives a change named without a revision (revision 0) the newest
// revision of that name in the sequence: the change as it is now.
func (ep *enginePackage) resolve(ref EntryRef) EntryRef {
	if ref.Type != EntryChange || ref.Revision != 0 {
		return ref
	}
	for _, e := range slices.Backward(ep.sequence) {
		if e.Type == EntryChange && e.Name == ref.Name {
			return e.EntryRef
		}
	}
	return ref
}
