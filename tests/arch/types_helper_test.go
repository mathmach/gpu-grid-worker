package arch_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

type goListPkg struct {
	ImportPath   string
	Dir          string
	Export       string
	ForTest      string
	GoFiles      []string
	TestGoFiles  []string
	XTestGoFiles []string
}

type workspaceTypeCache struct {
	exports  map[string]string
	packages []goListPkg
	mu       sync.Mutex
	checked  map[string]*checkedPkgResult
}

type checkedPkgResult struct {
	fset  *token.FileSet
	pkg   *types.Package
	info  *types.Info
	files map[string]*ast.File
	err   error
}

var (
	wsCacheMu sync.Mutex
	wsCaches  = map[string]*workspaceTypeCache{}
)

func loadWorkspaceTypeCache(t *testing.T, root string) *workspaceTypeCache {
	t.Helper()
	wsCacheMu.Lock()
	if cached, ok := wsCaches[root]; ok {
		wsCacheMu.Unlock()
		return cached
	}
	wsCacheMu.Unlock()

	cmd := exec.Command("go", "list", "-test", "-export", "-deps", "-json", "./cmd/...", "./pkg/...", "./tests/...")
	cmd.Dir = root
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("go list -test -export -deps -json failed: %v", err)
	}
	pkgs, exports := decodeGoListStream(t, out)
	cache := &workspaceTypeCache{
		exports:  exports,
		packages: pkgs,
		checked:  make(map[string]*checkedPkgResult),
	}
	wsCacheMu.Lock()
	wsCaches[root] = cache
	wsCacheMu.Unlock()
	return cache
}

func decodeGoListStream(t *testing.T, raw []byte) ([]goListPkg, map[string]string) {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(raw))
	var pkgs []goListPkg
	exports := make(map[string]string)
	for {
		var p goListPkg
		err := dec.Decode(&p)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("decode go list json: %v", err)
		}
		if p.Export != "" && p.ImportPath != "" {
			exports[p.ImportPath] = p.Export
			if basePath, _, hasSpace := strings.Cut(p.ImportPath, " "); hasSpace && exports[basePath] == "" {
				exports[basePath] = p.Export
			}
		}
		if strings.HasPrefix(p.ImportPath, workerModulePrefix) &&
			p.ForTest == "" &&
			!strings.HasSuffix(p.ImportPath, ".test") &&
			!strings.Contains(p.ImportPath, " ") {
			pkgs = append(pkgs, p)
		}
	}
	return pkgs, exports
}

func (c *workspaceTypeCache) checkPackageFiles(pkgKey, importPath string, dir string, names []string) *checkedPkgResult {
	c.mu.Lock()
	if res, ok := c.checked[pkgKey]; ok {
		c.mu.Unlock()
		return res
	}
	c.mu.Unlock()

	res := runTypesCheck(pkgKey, importPath, dir, names, c.exports)

	c.mu.Lock()
	c.checked[pkgKey] = res
	c.mu.Unlock()
	return res
}

func runTypesCheck(_, importPath, dir string, names []string, exports map[string]string) *checkedPkgResult {
	fset := token.NewFileSet()
	astFiles := make([]*ast.File, 0, len(names))
	fileMap := make(map[string]*ast.File, len(names))
	for _, name := range names {
		full := filepath.Join(dir, name)
		af, err := parser.ParseFile(fset, full, nil, 0)
		if err != nil {
			return &checkedPkgResult{fset: fset, err: err}
		}
		astFiles = append(astFiles, af)
		fileMap[filepath.Clean(full)] = af
	}
	info := &types.Info{
		Types:      make(map[ast.Expr]types.TypeAndValue),
		Defs:       make(map[*ast.Ident]types.Object),
		Uses:       make(map[*ast.Ident]types.Object),
		Selections: make(map[*ast.SelectorExpr]*types.Selection),
	}
	imp := importer.ForCompiler(fset, "gc", func(path string) (io.ReadCloser, error) {
		exp := exports[path]
		if exp == "" {
			return nil, os.ErrNotExist
		}
		return os.Open(exp)
	})
	cfg := types.Config{Importer: imp}
	pkg, err := cfg.Check(importPath, fset, astFiles, info)
	return &checkedPkgResult{fset: fset, pkg: pkg, info: info, files: fileMap, err: err}
}

func isErrorType(t types.Type) bool {
	if t == nil {
		return false
	}
	errType := types.Universe.Lookup("error").Type()
	return types.Identical(t, errType) || types.Implements(t, errType.Underlying().(*types.Interface))
}

func callReturnsError(info *types.Info, call *ast.CallExpr) bool {
	if info == nil || call == nil {
		return false
	}
	tv, ok := info.Types[call]
	if !ok || tv.Type == nil {
		return false
	}
	if tup, isTuple := tv.Type.(*types.Tuple); isTuple {
		if tup.Len() == 0 {
			return false
		}
		return isErrorType(tup.At(tup.Len() - 1).Type())
	}
	return isErrorType(tv.Type)
}
