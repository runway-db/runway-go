package runway

import (
	"errors"
	"strings"
	"testing"
	"testing/fstest"
)

func TestLoadRejectsOtherFormats(t *testing.T) {
	for _, f := range []string{`{"format": 1, "name": "x"}`, `{"name": "x"}`, `{"format": 3, "name": "x"}`} {
		_, err := Load(fstest.MapFS{"package.json": {Data: []byte(f)}})
		if !errors.Is(err, ErrUnsupportedFormat) {
			t.Errorf("%s: got %v, want UnsupportedFormat", f, err)
		}
	}
}

func TestLoadEngineValidation(t *testing.T) {
	fsys := fstest.MapFS{
		"package.json":                           {Data: []byte(`{"format": 2, "name": "p", "release": false, "engines": ["sqlite"], "dependencies": []}`)},
		"engines/sqlite/metadata.json":           {Data: []byte(`{"sequence": [{"type": "change", "name": "a", "revision": 1, "released": false}], "verify_after": []}`)},
		"engines/sqlite/changes/a@1/change.json": {Data: []byte(`{"name": "a", "revision": 1, "hash": "h", "revert_hash": null}`)},
		"engines/sqlite/changes/a@1/deploy.json": {Data: []byte(`{"steps": [{"sql": "SELECT 1", "copy": {"table": "t", "columns": ["a"], "file": "x.csv"}, "source": {"file": "deploy.sql", "line": 1}}]}`)},
	}
	p, err := Load(fsys)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.loadEngine(EnginePostgres); !errors.Is(err, ErrEngineNotInPackage) {
		t.Errorf("postgres: got %v, want EngineNotInPackage", err)
	}
	if _, err := p.loadEngine(EngineSQLite); err == nil || !strings.Contains(err.Error(), "exactly one of sql or copy") {
		t.Errorf("sqlite: got %v, want step validation error", err)
	}
}

func TestHashMismatchWording(t *testing.T) {
	rel := (&HashMismatchError{Package: "core", Entry: Change("users", 1), Released: true}).Error()
	unrel := (&HashMismatchError{Package: "core", Entry: Change("users", 2)}).Error()
	if !strings.Contains(rel, "released change users@1") || strings.Contains(rel, "rebase") {
		t.Errorf("released: %s", rel)
	}
	if !strings.Contains(unrel, "unreleased change users@2") || !strings.Contains(unrel, "runway rebase") {
		t.Errorf("unreleased: %s", unrel)
	}
}

func TestStepFailedUnwraps(t *testing.T) {
	dbErr := errors.New("relation does not exist")
	err := error(&StepFailedError{Package: "p", Change: "c", Revision: 1, Script: ScriptDeploy, StepIndex: 2, Source: Source{"deploy.sql", 7}, Err: dbErr})
	if !errors.Is(err, ErrStepFailed) || !errors.Is(err, dbErr) {
		t.Fatal("StepFailedError should match ErrStepFailed and wrap the database error")
	}
	if !strings.Contains(err.Error(), "deploy.sql:7") {
		t.Errorf("message lacks source: %s", err)
	}
}

func TestPackageOrder(t *testing.T) {
	mk := func(name string, deps ...string) *Package {
		p := &Package{Name: name, Format: 2, Engines: []string{"sqlite"}}
		for _, d := range deps {
			p.Dependencies = append(p.Dependencies, Dependency{Name: d})
		}
		p.fsys = fstest.MapFS{"engines/sqlite/metadata.json": {Data: []byte(`{"sequence": []}`)}}
		return p
	}
	ordered, _, err := loadAll([]*Package{mk("zeta"), mk("app", "lib", "core"), mk("lib", "core"), mk("core"), mk("alpha")}, "sqlite")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, ep := range ordered {
		names = append(names, ep.pkg.Name)
	}
	if got := strings.Join(names, ","); got != "alpha,core,lib,app,zeta" {
		t.Errorf("order = %s", got)
	}
}

func TestChangeRequirementMatchesAnyRevision(t *testing.T) {
	dep := &enginePackage{byRef: map[EntryRef]*entry{}}
	for _, r := range []EntryRef{Change("users", 1), Change("users", 2), Plan("v1")} {
		e := &entry{EntryRef: r}
		dep.sequence = append(dep.sequence, e)
		dep.byRef[r] = e
	}
	for _, c := range []struct {
		req  EntryRef
		want bool
	}{
		{EntryRef{Type: EntryChange, Name: "users"}, true},
		{EntryRef{Type: EntryChange, Name: "posts"}, false},
		{EntryRef{Type: EntryPlan, Name: "v1"}, true},
		{EntryRef{Type: EntryPlan, Name: "users"}, false},
	} {
		if got := dep.meets(c.req); got != c.want {
			t.Errorf("meets(%+v) = %v, want %v", c.req, got, c.want)
		}
	}
}

func TestLoadAcceptsRequirementWithoutRevision(t *testing.T) {
	_, err := Load(fstest.MapFS{"package.json": {Data: []byte(`{"format": 2, "name": "app", "engines": ["sqlite"],
  "dependencies": [{"name": "core", "requires": [{"type": "change", "name": "add_mfa"}, {"type": "plan", "name": "v1.2"}]}]}`)}})
	if err != nil {
		t.Fatal(err)
	}
}
