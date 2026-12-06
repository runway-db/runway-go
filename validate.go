package runway

import (
	"slices"
	"sort"
)

// loadAll loads every package's data for engine, checking engines, names and
// dependencies, and returns them ordered dependencies-first (ties by name).
func loadAll(pkgs []*Package, engine string) ([]*enginePackage, map[string]*enginePackage, error) {
	byName, err := loadEngines(pkgs, engine)
	if err != nil {
		return nil, nil, err
	}
	names := make([]string, 0, len(byName))
	for n := range byName {
		names = append(names, n)
	}
	sort.Strings(names)

	for _, n := range names {
		p := byName[n].pkg
		for _, d := range p.Dependencies {
			dep, ok := byName[d.Name]
			if !ok {
				return nil, nil, &MissingDependencyError{Package: p.Name, Dependency: d.Name}
			}
			for _, r := range d.Requires {
				if !dep.meets(r) {
					return nil, nil, &RequirementNotMetError{Package: p.Name, Dependency: d.Name, Requirement: r, Engine: engine}
				}
			}
		}
	}

	// Kahn's algorithm, always picking the alphabetically first ready package.
	indeg := map[string]int{}
	dependents := map[string][]string{}
	for _, n := range names {
		seen := map[string]bool{}
		for _, d := range byName[n].pkg.Dependencies {
			if seen[d.Name] {
				continue
			}
			seen[d.Name] = true
			indeg[n]++
			dependents[d.Name] = append(dependents[d.Name], n)
		}
	}
	var ready, order []string
	for _, n := range names {
		if indeg[n] == 0 {
			ready = append(ready, n)
		}
	}
	for len(ready) > 0 {
		n := ready[0]
		ready = ready[1:]
		order = append(order, n)
		for _, d := range dependents[n] {
			if indeg[d]--; indeg[d] == 0 {
				ready = append(ready, d)
				sort.Strings(ready)
			}
		}
	}
	if len(order) != len(names) {
		var cyc []string
		for _, n := range names {
			if indeg[n] > 0 {
				cyc = append(cyc, n)
			}
		}
		return nil, nil, &DependencyCycleError{Packages: cyc}
	}
	out := make([]*enginePackage, len(order))
	for i, n := range order {
		out[i] = byName[n]
	}
	return out, byName, nil
}

// meets reports whether the sequence contains requirement r: a plan by name,
// a change by name in any revision.
func (ep *enginePackage) meets(r EntryRef) bool {
	if r.Type == EntryPlan {
		_, ok := ep.byRef[Plan(r.Name)]
		return ok
	}
	return slices.ContainsFunc(ep.sequence, func(e *entry) bool { return e.Type == EntryChange && e.Name == r.Name })
}

// loadEngines loads every package's data for engine, refusing duplicates.
func loadEngines(pkgs []*Package, engine string) (map[string]*enginePackage, error) {
	byName := make(map[string]*enginePackage, len(pkgs))
	for _, p := range pkgs {
		if _, dup := byName[p.Name]; dup {
			return nil, &DuplicatePackageError{Package: p.Name}
		}
		ep, err := p.loadEngine(engine)
		if err != nil {
			return nil, err
		}
		byName[p.Name] = ep
	}
	return byName, nil
}

// dependenciesOf returns the packages name depends on, directly or
// transitively. All of them are in byName (checked by loadAll).
func dependenciesOf(name string, byName map[string]*enginePackage) []string {
	var out []string
	var visit func(string)
	visit = func(n string) {
		for _, d := range byName[n].pkg.Dependencies {
			if !slices.Contains(out, d.Name) {
				out = append(out, d.Name)
				visit(d.Name)
			}
		}
	}
	visit(name)
	return out
}

// dependentsOf returns the supplied packages that depend on name, directly or
// transitively, sorted.
func dependentsOf(name string, byName map[string]*enginePackage) []string {
	found := map[string]bool{}
	var visit func(string)
	visit = func(target string) {
		for n, ep := range byName {
			if found[n] {
				continue
			}
			if slices.ContainsFunc(ep.pkg.Dependencies, func(d Dependency) bool { return d.Name == target }) {
				found[n] = true
				visit(n)
			}
		}
	}
	visit(name)
	out := make([]string, 0, len(found))
	for n := range found {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}
