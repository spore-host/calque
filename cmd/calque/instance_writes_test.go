package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestInstanceScriptsCarryTheRunID (calque#234): every BootstrapConfig and
// SessionPrep a command builds with an S3 log or marker key also sets RunID,
// so what the instance writes is tagged with calque:run-id, as the run's Go
// writes are. Without it the objects still carry spore-host:managed-by=calque
// but not the run they belong to. The commands that build them (real, fleet,
// spawn-run, smoke, ramp) need live AWS to run, so this reads their source.
func TestInstanceScriptsCarryTheRunID(t *testing.T) {
	paths, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]int{}
	for _, path := range paths {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		src, err := os.ReadFile(path) // #nosec G304 -- this package's own source
		if err != nil {
			t.Fatal(err)
		}
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, path, src, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			lit, ok := n.(*ast.CompositeLit)
			if !ok {
				return true
			}
			sel, ok := lit.Type.(*ast.SelectorExpr)
			if !ok || (sel.Sel.Name != "BootstrapConfig" && sel.Sel.Name != "SessionPrep") {
				return true
			}
			fields := map[string]bool{}
			for _, e := range lit.Elts {
				if kv, ok := e.(*ast.KeyValueExpr); ok {
					if id, ok := kv.Key.(*ast.Ident); ok {
						fields[id.Name] = true
					}
				}
			}
			seen[sel.Sel.Name]++
			if (fields["LogKey"] || fields["DoneKey"]) && !fields["RunID"] {
				t.Errorf("%s: a %s writes to S3 but sets no RunID, so its objects lack calque:run-id",
					fset.Position(lit.Pos()), sel.Sel.Name)
			}
			return true
		})
	}
	if seen["BootstrapConfig"] < 4 || seen["SessionPrep"] < 1 {
		t.Fatalf("found %v, want the BootstrapConfigs of real, fleet, spawn-run and smoke and ramp's SessionPrep", seen)
	}
}
