package runway

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/fstest"
)

// chainPackage builds a package whose changes are given as name → requires
// JSON ("" leaves requires out of change.json, as runway 0.1.x did), in order.
func chainPackage(t *testing.T, changes ...[2]string) *enginePackage {
	t.Helper()
	fsys := fstest.MapFS{"package.json": {Data: []byte(`{"format": 2, "name": "p", "release": false, "engines": ["sqlite"], "dependencies": []}`)}}
	var seq []string
	for _, c := range changes {
		seq = append(seq, fmt.Sprintf(`{"type": "change", "name": %q, "revision": 1, "released": false}`, c[0]))
		req := ""
		if c[1] != "" {
			req = `, "requires": ` + c[1]
		}
		dir := "engines/sqlite/changes/" + c[0] + "@1/"
		fsys[dir+"change.json"] = &fstest.MapFile{Data: []byte(fmt.Sprintf(`{"name": %q, "revision": 1, "hash": "h", "revert_hash": null%s}`, c[0], req))}
		fsys[dir+"deploy.json"] = &fstest.MapFile{Data: []byte(`{"steps": []}`)}
		fsys[dir+"verify.json"] = &fstest.MapFile{Data: []byte(`{"steps": []}`)}
	}
	fsys["engines/sqlite/metadata.json"] = &fstest.MapFile{Data: []byte(`{"sequence": [` + strings.Join(seq, ", ") + `], "verify_after": []}`)}
	p, err := Load(fsys)
	if err != nil {
		t.Fatal(err)
	}
	ep, err := p.loadEngine(EngineSQLite)
	if err != nil {
		t.Fatal(err)
	}
	return ep
}

func endPointNames(ep *enginePackage) string {
	var all []*pendingEntry
	for _, e := range ep.sequence {
		all = append(all, &pendingEntry{ep: ep, e: e})
	}
	var names []string
	for _, p := range endPoints(all) {
		names = append(names, p.e.Name)
	}
	return strings.Join(names, ",")
}

func TestEndPoints(t *testing.T) {
	a := [2]string{"a", `[]`}
	cases := []struct {
		name    string
		changes [][2]string
		want    string
	}{
		{"chain", [][2]string{a, {"b", `[{"name": "a", "revision": 1}]`}, {"c", `[{"name": "b", "revision": 1}]`}}, "c"},
		{"two branches", [][2]string{a, {"b", `[{"name": "a", "revision": 1}]`}, {"c", `[]`}}, "b,c"},
		{"fork", [][2]string{a, {"b", `[{"name": "a", "revision": 1}]`}, {"c", `[{"name": "a", "revision": 1}]`}}, "b,c"},
		{"requires unknown: verify all", [][2]string{a, {"b", ""}}, "a,b"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := endPointNames(chainPackage(t, c.changes...)); got != c.want {
				t.Errorf("end points = %s, want %s", got, c.want)
			}
		})
	}
}

func TestRequiresMustBeInSequence(t *testing.T) {
	fsys := fstest.MapFS{
		"package.json":                           {Data: []byte(`{"format": 2, "name": "p", "release": false, "engines": ["sqlite"], "dependencies": []}`)},
		"engines/sqlite/metadata.json":           {Data: []byte(`{"sequence": [{"type": "change", "name": "a", "revision": 1, "released": false}], "verify_after": []}`)},
		"engines/sqlite/changes/a@1/change.json": {Data: []byte(`{"name": "a", "revision": 1, "hash": "h", "revert_hash": null, "requires": [{"name": "gone", "revision": 1}]}`)},
		"engines/sqlite/changes/a@1/deploy.json": {Data: []byte(`{"steps": []}`)},
	}
	p, err := Load(fsys)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.loadEngine(EngineSQLite); !errors.Is(err, ErrUnknownChange) || !strings.Contains(err.Error(), "requires lists gone@1") {
		t.Errorf("got %v", err)
	}
}

func TestTargetWithoutRevisionIsNewest(t *testing.T) {
	ep := chainPackage(t, [2]string{"a", `[]`})
	ep.sequence = append(ep.sequence, &entry{EntryRef: Change("a", 2)}, &entry{EntryRef: Plan("a")})
	if got := ep.resolve(Change("a", 0)); got != Change("a", 2) {
		t.Errorf("Change(a, 0) resolved to %v", got)
	}
	for _, ref := range []EntryRef{Change("a", 1), Plan("a"), Change("nope", 0)} {
		if got := ep.resolve(ref); got != ref {
			t.Errorf("%v resolved to %v", ref, got)
		}
	}
}

func TestVerifyAfterMustBeInSequence(t *testing.T) {
	fsys := fstest.MapFS{
		"package.json":                 {Data: []byte(`{"format": 2, "name": "p", "release": false, "engines": ["sqlite"], "dependencies": []}`)},
		"engines/sqlite/metadata.json": {Data: []byte(`{"sequence": [], "verify_after": [{"name": "gone", "revision": 1}]}`)},
	}
	p, err := Load(fsys)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.loadEngine(EngineSQLite); !errors.Is(err, ErrUnknownChange) || !strings.Contains(err.Error(), "verify_after lists gone@1") {
		t.Errorf("got %v", err)
	}
}
