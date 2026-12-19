package connectors_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

const (
	tree = "github.com/FyrmForge/stackr/internal/service/internal/connectors"
	all  = tree + "/all"
)

// Nothing outside the connectors tree imports a kind package: features ask
// for a capability, and the kinds are named in connectors/all alone, which
// only the orchestrator (internal/service) imports.
func TestKindImports(t *testing.T) {
	root, err := filepath.Abs("../../../..")
	if err != nil {
		t.Fatal(err)
	}
	inside := filepath.Join(root, "internal", "service", "internal", "connectors") + string(filepath.Separator)
	seen := 0
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && (d.Name() == "node_modules" || strings.HasPrefix(d.Name(), ".")) && path != root {
			return filepath.SkipDir
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasPrefix(path, inside) {
			return nil
		}
		f, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		seen++
		rel, _ := filepath.Rel(root, path)
		for _, im := range f.Imports {
			p, _ := strconv.Unquote(im.Path.Value)
			switch {
			case p == all && filepath.Dir(rel) != filepath.Join("internal", "service"):
				t.Errorf("%s imports %s: only the orchestrator registers the kinds", rel, p)
			case p == tree+"/adapter" && filepath.Dir(rel) == filepath.Join("internal", "service", "servicetest"):
				// the shared test env binds an installed connector the same way
			case (p == tree+"/adapter" || p == tree+"/example") && filepath.Dir(rel) == filepath.Join("internal", "service"):
				// the service speaks to installed connectors through the adapter,
				// and its tests run the example connector: neither is a kind
			case p != all && strings.HasPrefix(p, tree+"/"):
				t.Errorf("%s imports kind package %s: ask for a capability instead", rel, p)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if seen < 100 {
		t.Fatalf("walked %d files from %s: the root is wrong", seen, root)
	}
	// the kinds the walk keeps everyone else away from are the registered
	// ones, GitHub's and Namecheap's among them
	f, err := parser.ParseFile(token.NewFileSet(), filepath.Join(inside, "all", "all.go"), nil, parser.ImportsOnly)
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[string]bool{}
	for _, im := range f.Imports {
		p, _ := strconv.Unquote(im.Path.Value)
		kinds[p] = true
	}
	for _, k := range []string{"github", "namecheap", "cloudflare"} {
		if !kinds[tree+"/"+k] {
			t.Errorf("connectors/all does not register %s", k)
		}
	}
}

// leakAllow lists the non test files outside the connectors tree that may
// hold a kind name as a string literal, each with its reason.
var leakAllow = map[string]string{
	"cmd/stackrd/devenv.go":                               "the dev.env table maps env keys to kind options",
	"cmd/stackrd/main.go":                                 "known, to fix: reads the github url option for the web deps",
	"internal/service/internal/flow/serverconfig/diff.go": "the trusted_proxies cloudflare keyword, not a connector kind",
	"internal/service/internal/flow/serverconfig/file.go": "the trusted_proxies cloudflare keyword, not a connector kind",
	"internal/service/internal/leaf/domain/caddy.go":      "the trusted_proxies cloudflare keyword, not a connector kind",
	"internal/service/servicetest/servicetest.go":         "test support seeding a github connector row",
	"internal/web/render/relrow.go":                       "known, to fix: release rows pick the GitHub avatar icon by name",
	"internal/web/render/relwindow.go":                    "known, to fix: config file release rows use the GitHub icon by name",
}

// A kind's name is a string literal in the connectors tree alone: elsewhere
// features ask by capability.
func TestKindNameLeaks(t *testing.T) {
	root, err := filepath.Abs("../../../..")
	if err != nil {
		t.Fatal(err)
	}
	inside := filepath.Join(root, "internal", "service", "internal", "connectors") + string(filepath.Separator)
	names := map[string]bool{"github": true, "namecheap": true, "cloudflare": true}
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && (d.Name() == "node_modules" || strings.HasPrefix(d.Name(), ".")) && path != root {
			return filepath.SkipDir
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") || strings.HasSuffix(path, "_templ.go") || strings.HasPrefix(path, inside) {
			return nil
		}
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		if _, ok := leakAllow[filepath.ToSlash(rel)]; ok {
			return nil
		}
		ast.Inspect(f, func(n ast.Node) bool {
			if l, ok := n.(*ast.BasicLit); ok && l.Kind == token.STRING {
				if v, _ := strconv.Unquote(l.Value); names[v] {
					t.Errorf("%s: kind name %s: ask for a capability instead", fset.Position(l.Pos()), l.Value)
				}
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
