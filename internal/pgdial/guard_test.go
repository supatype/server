package pgdial

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// direct is what only this package may use: each one builds a connection that dials without its settings.
var direct = map[string][]string{
	"github.com/jackc/pgx/v5":         {"Connect", "ConnectWithOptions", "ParseConfig", "ParseConfigWithOptions"},
	"github.com/jackc/pgx/v5/pgxpool": {"New", "ParseConfig"},
	"github.com/jackc/pgx/v5/pgconn":  {"Connect", "ConnectWithOptions", "ParseConfig", "ParseConfigWithOptions"},
}

func TestOnlyThisPackageConfiguresDialing(t *testing.T) {
	root := filepath.Join("..", "..")
	var found []string
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return skipDir(root, path, entry.Name())
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		uses, err := directUses(path)
		found = append(found, uses...)
		return err
	})
	require.NoError(t, err)
	assert.Empty(t, found, "use internal/pgdial, so a dead database cannot hang the connection")
}

func skipDir(root, path, name string) error {
	hidden := path != root && strings.HasPrefix(name, ".")
	if hidden || name == "third_party" || path == filepath.Join(root, "internal", "pgdial") {
		return filepath.SkipDir
	}
	return nil
}

// importNames maps the name each import is used by in file to its path.
func importNames(file *ast.File) map[string]string {
	names := map[string]string{}
	for _, spec := range file.Imports {
		path, err := strconv.Unquote(spec.Path.Value)
		if err != nil {
			continue
		}
		parts := strings.Split(path, "/")
		name := parts[len(parts)-1]
		if name == "v5" {
			name = "pgx"
		}
		if spec.Name != nil {
			name = spec.Name.Name
		}
		names[name] = path
	}
	return names
}

func directUses(path string) ([]string, error) {
	set := token.NewFileSet()
	file, err := parser.ParseFile(set, path, nil, 0)
	if err != nil {
		return nil, err
	}
	names := importNames(file)
	var found []string
	ast.Inspect(file, func(node ast.Node) bool {
		if isDirectUse(node, names) {
			found = append(found, set.Position(node.Pos()).String())
		}
		return true
	})
	return found, nil
}

func isDirectUse(node ast.Node, names map[string]string) bool {
	switch n := node.(type) {
	case *ast.SelectorExpr:
		pkg, ok := n.X.(*ast.Ident)
		return ok && slices.Contains(direct[names[pkg.Name]], n.Sel.Name)
	case *ast.CallExpr:
		return opensPgxByName(n, names)
	}
	return false
}

// opensPgxByName reports a sql.Open of the stock pgx driver, which dials on its own settings.
func opensPgxByName(call *ast.CallExpr, names map[string]string) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "Open" || len(call.Args) == 0 {
		return false
	}
	pkg, ok := sel.X.(*ast.Ident)
	if !ok || names[pkg.Name] != "database/sql" {
		return false
	}
	driver, ok := call.Args[0].(*ast.BasicLit)
	return ok && (driver.Value == `"pgx"` || driver.Value == `"postgres"`)
}
