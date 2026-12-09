package service

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// New starts goroutines that read the Orchestrator's fields, so a test that
// writes one after New races them under -race. A test sets a field inside
// withSetup (setup_export_test.go, runs in New before any loop or boot step)
// or through an existing With... option. This guard finds every other write
// to an Orchestrator field in this package's tests. It is a ratchet: the
// allowlist below holds the sites not converted yet and may only shrink.

// orchWriteAllow is "file: orch.<field path>" -> number of writes.
var orchWriteAllow = map[string]int{
	"alerts_test.go: orch.ctlFacts.f":               2,
	"alerts_test.go: orch.mesh.at":                  1,
	"alerts_test.go: orch.mesh.facts":               2,
	"certrenew_test.go: orch.cluster.own":           1,
	"diskops_test.go: orch.mesh.at":                 1,
	"diskops_test.go: orch.mesh.facts":              1,
	"imports_test.go: orch.platforms.at":            1,
	"logship_internal_test.go: orch.logship.nodes":  1,
	"logship_internal_test.go: orch.logship.tileOf": 2,
	"nodeapi_test.go: orch.cluster.alive":           1,
	"nodegate_test.go: orch.cluster.old":            1,
	"rotate_internal_test.go: orch.mesh.exitPK":     1,
	"rotate_internal_test.go: orch.mesh.next":       1,
	"rotate_internal_test.go: orch.mesh.rx":         1,
	"rotate_internal_test.go: orch.mesh.wgPK":       1,
	"vipboot_test.go: orch.earlyIPs":                4,
}

func TestNoOrchestratorFieldWritesOutsideSetup(t *testing.T) {
	fset := token.NewFileSet()
	fields := orchestratorFields(t, fset)
	files, err := filepath.Glob("*_test.go")
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]int{}
	for _, name := range files {
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for key, n := range orchWrites(f, fields) {
			got[name+": "+key] += n
		}
	}
	var bad []string
	for _, k := range slices.Sorted(maps.Keys(got)) {
		switch want := orchWriteAllow[k]; {
		case got[k] > want:
			bad = append(bad, fmt.Sprintf("%s: %d write(s), allowed %d", k, got[k], want))
		case got[k] < want:
			bad = append(bad, fmt.Sprintf("%s: %d write(s), allowed %d: lower the allowlist", k, got[k], want))
		}
	}
	for _, k := range slices.Sorted(maps.Keys(orchWriteAllow)) {
		if got[k] == 0 {
			bad = append(bad, k+": no writes left: delete it from the allowlist")
		}
	}
	if len(bad) > 0 {
		t.Fatalf("tests write Orchestrator fields outside withSetup (a running Orchestrator races -race):\n  %s\n"+
			"fix: move the write into withSetup(func(o *Orchestrator) { ... }) passed to the rig (newWorld, newTwoNodes, ... take ...Option), "+
			"or use an existing With... option (WithDocker, WithVIP, WithDiskHost, WithPanelSeams, WithSettingsStore, WithGit ...).",
			strings.Join(bad, "\n  "))
	}
}

// orchestratorFields is the field names of the Orchestrator struct.
func orchestratorFields(t *testing.T, fset *token.FileSet) map[string]bool {
	t.Helper()
	f, err := parser.ParseFile(fset, "orchestrator.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]bool{}
	ast.Inspect(f, func(n ast.Node) bool {
		ts, ok := n.(*ast.TypeSpec)
		if !ok || ts.Name.Name != "Orchestrator" {
			return true
		}
		for _, fl := range ts.Type.(*ast.StructType).Fields.List {
			for _, nm := range fl.Names {
				out[nm.Name] = true
			}
		}
		return false
	})
	if len(out) == 0 {
		t.Fatal("Orchestrator struct not found in orchestrator.go")
	}
	return out
}

// orchWrites counts, per "orch.<path>", the assignments in f whose left side
// reaches an Orchestrator field, outside a function literal given to
// withSetup. A name holds an *Orchestrator when it is a parameter or
// receiver of that type, or is bound from New, newClusterPanel or a ".orch".
func orchWrites(f *ast.File, fields map[string]bool) map[string]int {
	orchs := map[string]bool{}
	isOrchExpr := func(e ast.Expr) bool {
		if s, ok := e.(*ast.SelectorExpr); ok && s.Sel.Name == "orch" {
			return true
		}
		if c, ok := e.(*ast.CallExpr); ok {
			if id, ok := c.Fun.(*ast.Ident); ok && (id.Name == "New" || id.Name == "newClusterPanel") {
				return true
			}
		}
		return false
	}
	isOrchType := func(e ast.Expr) bool {
		s, ok := e.(*ast.StarExpr)
		if !ok {
			return false
		}
		id, ok := s.X.(*ast.Ident)
		return ok && id.Name == "Orchestrator"
	}
	ast.Inspect(f, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.Field:
			if isOrchType(n.Type) {
				for _, nm := range n.Names {
					orchs[nm.Name] = true
				}
			}
		case *ast.AssignStmt:
			// "x, err := New(...)" has one call for two names: the first is the value.
			if len(n.Rhs) == 1 && isOrchExpr(n.Rhs[0]) {
				if id, ok := n.Lhs[0].(*ast.Ident); ok {
					orchs[id.Name] = true
				}
			} else if len(n.Lhs) == len(n.Rhs) {
				for i, r := range n.Rhs {
					if id, ok := n.Lhs[i].(*ast.Ident); ok && isOrchExpr(r) {
						orchs[id.Name] = true
					}
				}
			}
		}
		return true
	})

	got := map[string]int{}
	var walk func(n ast.Node, inSetup bool)
	walk = func(n ast.Node, inSetup bool) {
		ast.Inspect(n, func(c ast.Node) bool {
			switch c := c.(type) {
			case *ast.CallExpr:
				if id, ok := c.Fun.(*ast.Ident); ok && id.Name == "withSetup" {
					for _, a := range c.Args {
						walk(a, true)
					}
					walk(c.Fun, inSetup)
					return false
				}
			case *ast.AssignStmt:
				if !inSetup {
					for _, l := range c.Lhs {
						if k := orchWriteKey(l, orchs, fields); k != "" {
							got[k]++
						}
					}
				}
			case *ast.IncDecStmt:
				if !inSetup {
					if k := orchWriteKey(c.X, orchs, fields); k != "" {
						got[k]++
					}
				}
			}
			return true
		})
	}
	walk(f, false)
	return got
}

// orchWriteKey is "orch.<field>[.<more>]" when l writes through an
// Orchestrator field, else "".
func orchWriteKey(l ast.Expr, orchs, fields map[string]bool) string {
	var path []string // outermost selector last
	for {
		switch e := l.(type) {
		case *ast.IndexExpr:
			l = e.X
			continue
		case *ast.StarExpr:
			l = e.X
			continue
		case *ast.ParenExpr:
			l = e.X
			continue
		case *ast.SelectorExpr:
			path = append(path, e.Sel.Name)
			l = e.X
			continue
		case *ast.Ident:
			// root; path is reversed: root.path[len-1]...path[0]
			slices.Reverse(path)
			if orchs[e.Name] && len(path) > 0 && fields[path[0]] {
				return "orch." + strings.Join(path, ".")
			}
			// x.orch.field...
			for i, p := range path {
				if p == "orch" && i+1 < len(path) && fields[path[i+1]] {
					return "orch." + strings.Join(path[i+1:], ".")
				}
			}
		}
		return ""
	}
}
