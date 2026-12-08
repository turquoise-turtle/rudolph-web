package sourcecheck

// A group rule edit is one write (owner decision, 2026-12-09): Rudolph's groups.ReplaceRule replaces the rule in one
// transaction that is conditional on the rule existing and keeps, or ends, collection of its allowed executions
// itself. Nothing can leave a group rule changed but no longer collecting any more, so:
//   - store.ErrCollectionNotKept is gone, with every use of it and the page's "could not be switched back on" message;
//   - internal/store/dynamo/writer_update.go no longer writes a group rule with groups.PutRule (not conditional on the
//     rule existing, so it could bring back a rule removed during the edit) or follows the write with
//     groups.SetCollectAllowedEvents (a second transaction). Turning collection on or off from its own form still
//     uses SetCollectAllowedEvents, elsewhere.
//
// Behaviour is pinned by internal/store/dynamo/writer_update_rule_integration_test.go; this test pins what is
// removed.

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNoErrCollectionNotKept(t *testing.T) {
	root := filepath.Join("..", "..")
	fset := token.NewFileSet()
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if path != root && (skipDir[d.Name()] || d.Name() == "testdata" || strings.HasPrefix(d.Name(), ".terraform")) {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(path, "_test.go") {
			return nil
		}
		switch filepath.Ext(path) {
		case ".go":
			file, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				return err
			}
			ast.Inspect(file, func(n ast.Node) bool {
				if id, ok := n.(*ast.Ident); ok && id.Name == "ErrCollectionNotKept" {
					t.Errorf("%s: ErrCollectionNotKept is still there; a group rule edit is one transaction that keeps or ends collection itself", fset.Position(id.Pos()))
				}
				return true
			})
			fallthrough
		case ".html", ".tmpl", ".gohtml":
			b, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			if strings.Contains(string(b), "could not be switched back on") {
				t.Errorf("%s still says collection could not be switched back on after a rule edit; that can no longer happen", path)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestGroupRuleEditIsOneConditionalReplace(t *testing.T) {
	path := filepath.Join("..", "store", "dynamo", "writer_update.go")
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var replaced bool
	ast.Inspect(file, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		pkg, ok := sel.X.(*ast.Ident)
		if !ok || pkg.Name != "groups" {
			return true
		}
		switch sel.Sel.Name {
		case "PutRule":
			t.Errorf("%s: a rule edit writes the group rule with groups.PutRule, which is not conditional on the rule existing; use groups.ReplaceRule", fset.Position(sel.Pos()))
		case "SetCollectAllowedEvents":
			t.Errorf("%s: a rule edit calls groups.SetCollectAllowedEvents, a second transaction; groups.ReplaceRule keeps collection in the same one", fset.Position(sel.Pos()))
		case "ReplaceRule":
			replaced = true
		}
		return true
	})
	if !replaced {
		t.Errorf("%s does not write group rules with groups.ReplaceRule", path)
	}
}
