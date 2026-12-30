package redisenv

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRequireReplicaFromEnv(t *testing.T) {
	t.Run("unset", func(t *testing.T) {
		t.Setenv("REDIS_REQUIRE_REPLICA", "")
		if err := os.Unsetenv("REDIS_REQUIRE_REPLICA"); err != nil {
			t.Fatalf("unset REDIS_REQUIRE_REPLICA: %v", err)
		}
		if RequireReplicaFromEnv() {
			t.Fatal("expected false when REDIS_REQUIRE_REPLICA is unset")
		}
	})

	cases := []struct {
		name string
		val  string
		want bool
	}{
		{name: "empty", val: "", want: false},
		{name: "zero", val: "0", want: false},
		{name: "one", val: "1", want: true},
		{name: "true_string", val: "true", want: false},
		{name: "false_string", val: "false", want: false},
		{name: "padded_one", val: " 1 ", want: false},
		{name: "two", val: "2", want: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("REDIS_REQUIRE_REPLICA", tc.val)
			if got := RequireReplicaFromEnv(); got != tc.want {
				t.Fatalf("REDIS_REQUIRE_REPLICA=%q: got %v, want %v", tc.val, got, tc.want)
			}
		})
	}
}

func isRequireReplicaCall(expr ast.Expr) bool {
	call, ok := expr.(*ast.CallExpr)
	if !ok || len(call.Args) != 0 {
		return false
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	pkg, ok := sel.X.(*ast.Ident)
	return ok && pkg.Name == "redisenv" && sel.Sel.Name == "RequireReplicaFromEnv"
}

func TestAllCmdWorkersReadRequireReplicaFromEnv(t *testing.T) {
	cmdRoot := filepath.Clean(filepath.Join("..", ".."))
	entries, err := os.ReadDir(cmdRoot)
	if err != nil {
		t.Fatalf("read %s: %v", cmdRoot, err)
	}

	expectedRedisCmds := map[string]bool{
		"cordova-server":  false,
		"event-publisher": false,
		"migrate":         false,
		"payments":        false,
		"projections":     false,
		"ranker":          false,
	}

	fset := token.NewFileSet()
	for _, entry := range entries {
		if !entry.IsDir() || entry.Name() == "internal" {
			continue
		}
		cmdName := entry.Name()
		cmdDir := filepath.Join(cmdRoot, cmdName)
		files, err := os.ReadDir(cmdDir)
		if err != nil {
			t.Fatalf("read %s: %v", cmdDir, err)
		}
		for _, f := range files {
			if f.IsDir() || !strings.HasSuffix(f.Name(), ".go") || strings.HasSuffix(f.Name(), "_test.go") {
				continue
			}
			fullPath := filepath.Join(cmdDir, f.Name())
			parsed, err := parser.ParseFile(fset, fullPath, nil, 0)
			if err != nil {
				t.Fatalf("parse %s: %v", fullPath, err)
			}

			for _, decl := range parsed.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || fn.Body == nil {
					continue
				}
				validVars := map[string]bool{}
				ast.Inspect(fn.Body, func(n ast.Node) bool {
					switch node := n.(type) {
					case *ast.AssignStmt:
						if len(node.Lhs) == 1 && len(node.Rhs) == 1 {
							if id, ok := node.Lhs[0].(*ast.Ident); ok && isRequireReplicaCall(node.Rhs[0]) {
								validVars[id.Name] = true
							}
						}
					case *ast.CallExpr:
						sel, ok := node.Fun.(*ast.SelectorExpr)
						if !ok {
							return true
						}
						pkg, ok := sel.X.(*ast.Ident)
						if !ok || pkg.Name != "store" {
							return true
						}
						var argIdx int
						switch sel.Sel.Name {
						case "NewRedisStore":
							argIdx = 3
						case "NewRedisStoreFromClient":
							argIdx = 2
						default:
							return true
						}
						if len(node.Args) <= argIdx {
							t.Errorf("%s: %s.%s call missing requireReplica argument", fullPath, pkg.Name, sel.Sel.Name)
							return true
						}
						expectedRedisCmds[cmdName] = true
						arg := node.Args[argIdx]
						if isRequireReplicaCall(arg) {
							return true
						}
						if id, ok := arg.(*ast.Ident); ok && validVars[id.Name] {
							return true
						}
						pos := fset.Position(arg.Pos())
						t.Errorf("%s:%d: %s.%s requireReplica arg must come from redisenv.RequireReplicaFromEnv(), not hardcoded or alternate expression",
							pos.Filename, pos.Line, pkg.Name, sel.Sel.Name)
					}
					return true
				})
			}
		}
	}

	for cmdName, found := range expectedRedisCmds {
		if !found {
			t.Errorf("expected Redis store initialization in server/cmd/%s, but found none", cmdName)
		}
	}
}
