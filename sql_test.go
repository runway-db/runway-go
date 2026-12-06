package runway

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"testing/fstest"
)

func TestSQLStringOrParts(t *testing.T) {
	var s struct{ SQL SQL }
	if err := json.Unmarshal([]byte(`{"SQL": "SELECT 1"}`), &s); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.SQL.Render(nil, ANSIQuoter{}); got != "SELECT 1" {
		t.Errorf("string form rendered %q", got)
	}
	if err := json.Unmarshal([]byte(`{"SQL": ["GRANT SELECT ON audit TO ", {"var": "role", "quote": "identifier"}, " -- ", {"var": "note", "quote": "literal"}]}`), &s); err != nil {
		t.Fatal(err)
	}
	got, err := s.SQL.Render(map[string]string{"role": `app"x`, "note": "it's"}, ANSIQuoter{})
	if err != nil {
		t.Fatal(err)
	}
	if want := `GRANT SELECT ON audit TO "app""x" -- 'it''s'`; got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
	if _, err := s.SQL.Render(map[string]string{"role": "r"}, ANSIQuoter{}); err == nil {
		t.Error("want error for a variable without a value")
	}
	b, _ := json.Marshal(s.SQL)
	var back SQL
	if err := json.Unmarshal(b, &back); err != nil || len(back) != 4 || back[1].Var != "role" {
		t.Errorf("round trip: %s → %+v, %v", b, back, err)
	}
	for _, bad := range []string{`[{"var": "x"}]`, `[{"var": "x", "quote": "bare"}]`, `[1]`, `{}`} {
		var x SQL
		if err := json.Unmarshal([]byte(bad), &x); err == nil {
			t.Errorf("%s: want error", bad)
		}
	}
}

func TestUndeclaredVariableRejected(t *testing.T) {
	p, err := Load(fstest.MapFS{
		"package.json":                           {Data: []byte(`{"format": 2, "name": "p", "engines": ["sqlite"], "vars": []}`)},
		"engines/sqlite/metadata.json":           {Data: []byte(`{"sequence": [{"type": "change", "name": "a", "revision": 1}]}`)},
		"engines/sqlite/changes/a@1/change.json": {Data: []byte(`{"hash": "h"}`)},
		"engines/sqlite/changes/a@1/deploy.json": {Data: []byte(`{"steps": [{"sql": ["X ", {"var": "who", "quote": "literal"}], "source": {"file": "f", "line": 1}}]}`)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.loadEngine(EngineSQLite); err == nil || !strings.Contains(err.Error(), `variable "who"`) {
		t.Errorf("got %v, want undeclared variable error", err)
	}
}

func TestResolveVars(t *testing.T) {
	def := "d"
	p := &Package{Name: "p", Vars: []Var{{Name: "a", Default: &def}, {Name: "b"}}}
	got, err := p.resolveVars(map[string]string{"b": "x", "unrelated": "y"})
	if err != nil || got["a"] != "d" || got["b"] != "x" || len(got) != 2 {
		t.Errorf("got %v, %v", got, err)
	}
	var mv *MissingVariableError
	if _, err := p.resolveVars(nil); !errors.As(err, &mv) || mv.Variable != "b" {
		t.Errorf("got %v, want MissingVariable b", err)
	}
}
