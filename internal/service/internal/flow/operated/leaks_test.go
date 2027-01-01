package operated

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

const flowDir = "internal/service/internal/flow/operated/"

// leakFiles may hold an engine name as a string literal anywhere: the engines
// themselves, one engine's own feature files, and code whose "postgres" or
// "s3" is not an operated engine.
var leakFiles = map[string]string{
	flowDir + "postgres.go":    "the postgres engine",
	flowDir + "pgext.go":       "the postgres engine: extensions",
	flowDir + "pgversions.go":  "the postgres engine: image names",
	flowDir + "replication.go": "postgres replication",
	flowDir + "failover.go":    "postgres failover",

	"internal/service/branch.go":      "postgres only: branching",
	"internal/service/bucket.go":      "s3 only: bucket restore",
	"internal/service/members.go":     "postgres only: standbys",
	"internal/service/pgext.go":       "postgres only: extensions",
	"internal/service/pgextbuild.go":  "postgres only: extension images",
	"internal/service/pgextupdate.go": "postgres only: extension updates",
	"internal/service/pgmonitor.go":   "postgres only: query stats",
	"internal/service/pgsettings.go":  "postgres only: settings",
	"internal/service/pgsync.go":      "postgres only: synchronous replication",
	"internal/service/pgupgrade.go":   "postgres only: major upgrades",
	"internal/service/pgversion.go":   "postgres only: versions",
	"internal/service/pitrepoch.go":   "postgres only: point-in-time archives",

	"internal/service/internal/flow/serverconfig/diff.go": "an S3 backup destination",
	"internal/service/internal/flow/serverconfig/file.go": "an S3 backup destination",
	"internal/service/internal/leaf/backup/backup.go":     "an S3 backup destination",
	"internal/service/internal/s3/admin.go":               "the S3 request signing service name",
	"internal/ui/cluster/view.go":                         "the cluster map's backup destination cards",
}

// leakLines are the mixed files: only these lines, trimmed, may name one.
var leakLines = map[string]map[string]string{
	flowDir + "engine.go": {
		`const Default = "postgres"`: "the default engine",
		`"postgres": pg{},`:          "the registry",
		`"s3":       s3e{},`:         "the registry",
	},
	"internal/service/imports.go": {
		`ms, err := o.store.OperatedInstances.ListEngine(ctx, "postgres")`: "only postgres instances have extension image builds",
	},
	"cmd/stkr/stack.go": {
		`Scheme: "postgres",`: "the postgres URL scheme",
	},
	"internal/service/forward.go": {
		`port := operated.Engines["s3"].Definition().Port`: "forwarding to an s3 port",
	},
	"internal/ui/drawer/instance/instance.templ": {
		`rows = append(rows, c.AccRow{Key: "postgres", Title: "Postgres", Summary: PGSummary(*s.PG), Changed: s.PG.Restart, Body: pgRow(v, s)})`: "an accordion key",
	},
	"internal/web/handler/env/handler.go": {
		`form.Open = map[string]string{"allow": "allow", "env_pairs": "pairs", "name": "general", "settings": "postgres", "memory": "postgres"}[field] // the row saved stays open`: "accordion keys",
	},
}

// An engine's name is a string literal in its own code alone: shared code asks
// Describe for the fact it needs, so a new engine is one registration.
func TestEngineNameLeaks(t *testing.T) {
	root, err := filepath.Abs("../../../../..")
	if err != nil {
		t.Fatal(err)
	}
	seen := 0
	for _, dir := range []string{"internal", "cmd"} {
		err = filepath.WalkDir(filepath.Join(root, dir), func(path string, d fs.DirEntry, err error) error {
			isGo := strings.HasSuffix(path, ".go") && !strings.HasSuffix(path, "_test.go") && !strings.HasSuffix(path, "_templ.go")
			if err != nil || d.IsDir() || !isGo && !strings.HasSuffix(path, ".templ") {
				return err
			}
			seen++
			rel, _ := filepath.Rel(root, path)
			rel = filepath.ToSlash(rel)
			if _, ok := leakFiles[rel]; ok {
				return nil
			}
			src, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			lines := strings.Split(string(src), "\n")
			leak := func(n int) { // n counts from 1
				if _, ok := leakLines[rel][strings.TrimSpace(lines[n-1])]; !ok {
					t.Errorf("%s:%d: engine name in shared code, ask Describe for the fact instead: %s", rel, n, strings.TrimSpace(lines[n-1]))
				}
			}
			if !isGo {
				for i, l := range lines {
					for _, lit := range []string{`"postgres"`, `"s3"`, "`postgres`", "`s3`", `"valkey"`, `"tinykv"`, "`valkey`", "`tinykv`"} {
						if strings.Contains(l, lit) {
							leak(i + 1)
							break
						}
					}
				}
				return nil
			}
			fset := token.NewFileSet()
			f, err := parser.ParseFile(fset, path, src, 0)
			if err != nil {
				return err
			}
			ast.Inspect(f, func(n ast.Node) bool {
				if l, ok := n.(*ast.BasicLit); ok && l.Kind == token.STRING {
					if v, _ := strconv.Unquote(l.Value); v == "postgres" || v == "s3" || v == "valkey" || v == "tinykv" {
						leak(fset.Position(l.Pos()).Line)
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
	if seen < 100 {
		t.Fatalf("walked %d files from %s: the root is wrong", seen, root)
	}
}
