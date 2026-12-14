package arch_test

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const workerModulePrefix = "github.com/mathmach/gpu-grid-worker/"

func findRepoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	for {
		if st, statErr := os.Stat(filepath.Join(dir, "go.mod")); statErr == nil && !st.IsDir() {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatalf("repository root containing go.mod not found from %s", dir)
		}
		dir = parent
	}
}

func TestDomainAndProtocolZeroForbiddenImports(t *testing.T) {
	root := findRepoRoot(t)
	fset := token.NewFileSet()
	for _, rel := range []string{filepath.Join("pkg", "domain"), filepath.Join("pkg", "protocol")} {
		walkGoTree(t, filepath.Join(root, rel), isProductionGoFile, func(path string) {
			astFile := parseGoImportsOnly(t, fset, path)
			assertImportsAllowedInDomainOrProtocol(t, path, astFile)
		})
	}
}

func assertImportsAllowedInDomainOrProtocol(t *testing.T, path string, astFile *ast.File) {
	t.Helper()
	for _, imp := range astFile.Imports {
		pkgPath := strings.Trim(imp.Path.Value, `"`)
		if imp.Name != nil && imp.Name.Name == "." {
			t.Errorf("dot-import %q prohibited in %s", pkgPath, path)
		}
		if strings.HasPrefix(pkgPath, workerModulePrefix+"pkg/domain/") {
			continue
		}
		if isForbiddenDomainImport(pkgPath) {
			t.Errorf("forbidden import %q in domain/protocol file %s", pkgPath, path)
		}
	}
}

func TestApplicationLayerStrictHexagonalAllowlist(t *testing.T) {
	appRoot := filepath.Join(findRepoRoot(t), "pkg", "application")
	fset := token.NewFileSet()
	walkGoTree(t, appRoot, isProductionGoFile, func(path string) {
		astFile := parseGoImportsOnly(t, fset, path)
		for _, imp := range astFile.Imports {
			pkgPath := strings.Trim(imp.Path.Value, `"`)
			if imp.Name != nil && imp.Name.Name == "." {
				t.Errorf("dot-import %q prohibited in application file %s", pkgPath, path)
			}
			if strings.HasPrefix(pkgPath, workerModulePrefix+"pkg/domain/") || pkgPath == workerModulePrefix+"pkg/protocol" {
				continue
			}
			if isForbiddenDomainImport(pkgPath) {
				t.Errorf("forbidden import %q in application file %s", pkgPath, path)
			}
		}
	})
}

func TestPresentationInfrastructureAndWSConnConcentricBoundaries(t *testing.T) {
	root := findRepoRoot(t)
	fset := token.NewFileSet()

	rules := []struct {
		dir       string
		forbidden []string
		prodOnly  bool
	}{
		{
			dir:       filepath.Join(root, "pkg", "presentation"),
			forbidden: []string{workerModulePrefix + "pkg/infrastructure", workerModulePrefix + "cmd", "database/sql", "os/exec"},
			prodOnly:  true,
		},
		{
			dir:       filepath.Join(root, "pkg", "infrastructure"),
			forbidden: []string{workerModulePrefix + "pkg/application", workerModulePrefix + "pkg/presentation", workerModulePrefix + "cmd"},
			prodOnly:  true,
		},
		{
			dir:       filepath.Join(root, "pkg", "wsconn"),
			forbidden: []string{workerModulePrefix + "pkg/application", workerModulePrefix + "pkg/infrastructure", workerModulePrefix + "pkg/presentation", workerModulePrefix + "cmd"},
			prodOnly:  true,
		},
		{
			dir:       filepath.Join(root, "tests", "unit", "domain"),
			forbidden: []string{workerModulePrefix + "pkg/application", workerModulePrefix + "pkg/infrastructure", workerModulePrefix + "pkg/presentation", workerModulePrefix + "cmd"},
		},
		{
			dir:       filepath.Join(root, "tests", "unit", "application"),
			forbidden: []string{workerModulePrefix + "pkg/infrastructure", workerModulePrefix + "pkg/presentation", workerModulePrefix + "cmd"},
		},
		{
			dir:       filepath.Join(root, "tests", "unit", "infrastructure"),
			forbidden: []string{workerModulePrefix + "pkg/application", workerModulePrefix + "pkg/presentation", workerModulePrefix + "cmd"},
		},
		{
			dir:       filepath.Join(root, "tests", "unit", "presentation"),
			forbidden: []string{workerModulePrefix + "pkg/infrastructure", workerModulePrefix + "cmd"},
		},
		{
			dir:       filepath.Join(root, "tests", "unit", "protocol"),
			forbidden: []string{workerModulePrefix + "pkg/application", workerModulePrefix + "pkg/infrastructure", workerModulePrefix + "pkg/presentation", workerModulePrefix + "pkg/wsconn", workerModulePrefix + "cmd"},
		},
		{
			dir:       filepath.Join(root, "tests", "unit", "wsconn"),
			forbidden: []string{workerModulePrefix + "pkg/application", workerModulePrefix + "pkg/infrastructure", workerModulePrefix + "pkg/presentation", workerModulePrefix + "cmd"},
		},
	}

	for _, rule := range rules {
		assertTreeForbiddenImportPrefixes(t, fset, rule.dir, rule.forbidden, rule.prodOnly)
	}
}

func assertTreeForbiddenImportPrefixes(t *testing.T, fset *token.FileSet, dir string, forbidden []string, prodOnly bool) {
	t.Helper()
	if _, err := os.Stat(dir); os.IsNotExist(err) {
		return
	}
	walkGoTree(t, dir, func(path string) bool {
		return !prodOnly || isProductionGoFile(path)
	}, func(path string) {
		astFile := parseGoImportsOnly(t, fset, path)
		for _, imp := range astFile.Imports {
			pkgPath := strings.Trim(imp.Path.Value, `"`)
			if imp.Name != nil && imp.Name.Name == "." && matchesAnyPkgPrefix(pkgPath, forbidden) {
				t.Errorf("dot-import of forbidden layer %q in %s", pkgPath, path)
			}
			if matchesAnyPkgPrefix(pkgPath, forbidden) {
				t.Errorf("file %s imports forbidden layer %q", path, pkgPath)
			}
		}
	})
}

func matchesAnyPkgPrefix(pkgPath string, prefixes []string) bool {
	for _, prefix := range prefixes {
		if pkgPath == prefix || strings.HasPrefix(pkgPath, prefix+"/") {
			return true
		}
	}
	return false
}

func isForbiddenDomainImport(pkgPath string) bool {
	firstSeg, _, _ := strings.Cut(pkgPath, "/")
	if strings.Contains(firstSeg, ".") {
		return true
	}
	switch {
	case pkgPath == "C" || pkgPath == "os" || strings.HasPrefix(pkgPath, "os/"):
		return true
	case pkgPath == "net" || pkgPath == "net/http" || strings.HasPrefix(pkgPath, "net/http/"):
		return true
	case pkgPath == "syscall" || strings.HasPrefix(pkgPath, "syscall/") || pkgPath == "unsafe":
		return true
	case pkgPath == "database/sql" || strings.HasPrefix(pkgPath, "archive/"):
		return true
	default:
		return false
	}
}

func TestZeroCGOAndLOCCeilingsAndConfigIsolation(t *testing.T) {
	root := findRepoRoot(t)
	fset := token.NewFileSet()
	for _, tree := range []string{"cmd", "pkg", "tests"} {
		walkGoTree(t, filepath.Join(root, tree), isAnyGoFile, func(path string) {
			astFile := parseGoImportsOnly(t, fset, path)
			for _, imp := range astFile.Imports {
				if strings.Trim(imp.Path.Value, `"`) == "C" {
					t.Errorf("cgo import \"C\" prohibited under CGO_ENABLED=0 invariant in %s", path)
				}
			}
		})
	}

	assertDirFilesWithinLOCCeiling(t, filepath.Join(root, "cmd"), 200, isProductionGoFile)
	assertDirFilesWithinLOCCeiling(t, filepath.Join(root, "pkg", "presentation"), 300, isProductionGoFile)

	allowedDir := filepath.Clean(filepath.Join(root, "pkg", "infrastructure", "workerconfig"))
	for _, tree := range []string{"cmd", "pkg"} {
		walkGoTree(t, filepath.Join(root, tree), isProductionGoFile, func(path string) {
			if filepath.Clean(filepath.Dir(path)) == allowedDir {
				return
			}
			assertNoOsEnvCalls(t, fset, path)
		})
	}
}

func TestAllGoTestsResideUnderTestsAndUnitTestsArePure(t *testing.T) {
	root := findRepoRoot(t)
	for _, prodTree := range []string{"cmd", "pkg"} {
		walkGoTree(t, filepath.Join(root, prodTree), func(p string) bool {
			return strings.HasSuffix(p, "_test.go")
		}, func(path string) {
			t.Errorf("test file %s must reside under root tests/ directory", path)
		})
	}

	fset := token.NewFileSet()
	walkGoTree(t, filepath.Join(root, "tests"), isAnyGoFile, func(path string) {
		verifySingleTestFileGovernance(t, fset, path)
	})

	cache := loadWorkspaceTypeCache(t, root)
	assertUnitTestsPureWithTypes(t, root, cache)
	assertIntegrationTestsZeroSleep(t, root, fset)
}

func verifySingleTestFileGovernance(t *testing.T, fset *token.FileSet, path string) {
	t.Helper()
	if strings.Contains(strings.ToLower(filepath.Base(path)), "phase") {
		t.Errorf("test file %s must be named after a domain capability, never a phase number", path)
	}
	astFile, parseErr := parser.ParseFile(fset, path, nil, 0)
	if parseErr != nil {
		t.Fatalf("parse %s: %v", path, parseErr)
	}
	slashPath := filepath.ToSlash(path)
	if isSharedTestkitHelperFile(slashPath) {
		if astFile.Name.Name != "testkit" {
			t.Errorf("shared testkit file %s must declare package testkit, got %q", path, astFile.Name.Name)
		}
		return
	}
	if !strings.HasSuffix(slashPath, "_test.go") || !strings.HasSuffix(astFile.Name.Name, "_test") {
		t.Errorf("test file %s must use *_test.go and external *_test package, got %q", path, astFile.Name.Name)
	}
	for _, decl := range astFile.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Name != nil && strings.HasPrefix(strings.ToLower(fn.Name.Name), "testphase") {
			t.Errorf("test function %s in %s must be named after a domain capability", fn.Name.Name, path)
		}
	}
}

func isSharedTestkitHelperFile(slashPath string) bool {
	if strings.HasSuffix(slashPath, "_test.go") {
		return false
	}
	return strings.Contains(slashPath, "/tests/integration/testkit/") || strings.Contains(slashPath, "/tests/unit/testkit/")
}

func assertUnitTestsPureWithTypes(t *testing.T, root string, cache *workspaceTypeCache) {
	t.Helper()
	unitRoot := filepath.Clean(filepath.Join(root, "tests", "unit"))
	seen := map[string]bool{}
	for _, pkg := range cache.packages {
		if !isSubpathOf(pkg.Dir, unitRoot) {
			continue
		}
		checkUnitPkgFileGroup(t, cache, pkg.ImportPath, pkg.Dir, pkg.GoFiles, seen)
		checkUnitPkgFileGroup(t, cache, pkg.ImportPath+"_test", pkg.Dir, pkg.XTestGoFiles, seen)
		checkUnitPkgFileGroup(t, cache, pkg.ImportPath, pkg.Dir, pkg.TestGoFiles, seen)
	}
	fset := token.NewFileSet()
	walkGoTree(t, unitRoot, isAnyGoFile, func(path string) {
		if seen[filepath.Clean(path)] {
			return
		}
		astFile, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		assertZeroUnitIOPatterns(t, path, astFile, nil)
	})
}

func checkUnitPkgFileGroup(t *testing.T, cache *workspaceTypeCache, importPath, dir string, names []string, seen map[string]bool) {
	t.Helper()
	if len(names) == 0 {
		return
	}
	res := cache.checkPackageFiles("unit|"+importPath+"|"+strings.Join(names, ","), importPath, dir, names)
	if res.err != nil {
		t.Fatalf("typecheck %s: %v", importPath, res.err)
	}
	for full, af := range res.files {
		seen[full] = true
		assertZeroUnitIOPatterns(t, full, af, res.info)
	}
}

func assertIntegrationTestsZeroSleep(t *testing.T, root string, fset *token.FileSet) {
	t.Helper()
	intRoot := filepath.Join(root, "tests", "integration")
	walkGoTree(t, intRoot, isAnyGoFile, func(path string) {
		astFile, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		timeAliases := collectPkgAliases(astFile, "time")
		ast.Inspect(astFile, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || sel.Sel == nil || sel.Sel.Name != "Sleep" {
				return true
			}
			if id, isID := sel.X.(*ast.Ident); isID && timeAliases[id.Name] {
				t.Errorf("time.Sleep prohibited in integration test %s (use deterministic barriers or testkit.WaitUntil)", path)
			}
			return true
		})
	})
}

func assertZeroUnitIOPatterns(t *testing.T, path string, astFile *ast.File, info *types.Info) {
	t.Helper()
	aliasToImport := collectUnitImportsAndRejectRestricted(t, path, astFile)
	ast.Inspect(astFile, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		if info != nil && isForbiddenTypedUnitCall(info, call) {
			t.Errorf("forbidden I/O, env mutation, or sleep call in unit test %s", path)
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel == nil {
			return true
		}
		if sel.Sel.Name == "TempDir" || sel.Sel.Name == "Setenv" {
			t.Errorf("disk/env %s in unit test %s must move to tests/integration", sel.Sel.Name, path)
		}
		if pkg, ok := sel.X.(*ast.Ident); ok && isForbiddenUnitPkgCall(pkg.Name, aliasToImport[pkg.Name], sel.Sel.Name) {
			t.Errorf("forbidden I/O or sleep call %s.%s in unit test %s", pkg.Name, sel.Sel.Name, path)
		}
		return true
	})
}

func collectUnitImportsAndRejectRestricted(t *testing.T, path string, astFile *ast.File) map[string]string {
	t.Helper()
	restrictedDot := []string{"os", "net", "net/http", "net/http/httptest", "time", "io/fs", "path/filepath"}
	aliasToImport := map[string]string{}
	for _, imp := range astFile.Imports {
		pkgPath := strings.Trim(imp.Path.Value, `"`)
		if pkgPath == "database/sql" || pkgPath == "os/exec" {
			t.Errorf("forbidden I/O package import %q in unit test %s", pkgPath, path)
		}
		if imp.Name != nil && imp.Name.Name == "." && slices.Contains(restrictedDot, pkgPath) {
			t.Errorf("dot-import %q prohibited in unit test %s", pkgPath, path)
			continue
		}
		alias := filepath.Base(pkgPath)
		if imp.Name != nil && imp.Name.Name != "" && imp.Name.Name != "_" {
			alias = imp.Name.Name
		}
		aliasToImport[alias] = pkgPath
	}
	return aliasToImport
}

func isForbiddenTypedUnitCall(info *types.Info, call *ast.CallExpr) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel == nil {
		return false
	}
	if selection, hasSel := info.Selections[sel]; hasSel && selection.Obj() != nil {
		return isForbiddenTypedSelection(selection, sel.Sel.Name)
	}
	if obj := info.Uses[sel.Sel]; obj != nil && obj.Pkg() != nil {
		return isForbiddenUnitPkgCall(obj.Pkg().Name(), obj.Pkg().Path(), obj.Name())
	}
	return false
}

func isForbiddenTypedSelection(selection *types.Selection, fn string) bool {
	recv := selection.Recv().String()
	switch {
	case strings.Contains(recv, "testing.T") || strings.Contains(recv, "testing.TB") || strings.Contains(recv, "testing.F"):
		return fn == "TempDir" || fn == "Setenv"
	case strings.Contains(recv, "net/http.Client"):
		return fn == "Do" || fn == "Get" || fn == "Post" || fn == "PostForm" || fn == "Head"
	case strings.Contains(recv, "io/fs.FS"):
		return fn == "Open"
	}
	return false
}

var forbiddenUnitOSFuncs = map[string]bool{
	"WriteFile": true, "ReadFile": true, "Mkdir": true, "MkdirAll": true, "MkdirTemp": true,
	"Open": true, "OpenFile": true, "Create": true, "CreateTemp": true, "Remove": true,
	"RemoveAll": true, "Rename": true, "Stat": true, "Lstat": true, "Executable": true,
	"Chdir": true, "Setenv": true, "Unsetenv": true, "Getenv": true, "LookupEnv": true,
	"Environ": true, "UserCacheDir": true, "UserConfigDir": true, "UserHomeDir": true,
	"ReadDir": true, "Readlink": true, "DirFS": true, "Symlink": true, "Link": true,
	"Chmod": true, "Chtimes": true, "Truncate": true, "Getwd": true,
}

var forbiddenUnitPkgFns = map[string]map[string]bool{
	"os":                forbiddenUnitOSFuncs,
	"net/http/httptest": {"NewServer": true, "NewTLSServer": true, "NewUnstartedServer": true},
	"net/http":          {"Get": true, "Post": true, "PostForm": true, "Head": true},
	"io/fs":             {"ReadFile": true, "ReadDir": true, "WalkDir": true, "Stat": true},
	"path/filepath":     {"Walk": true, "WalkDir": true},
	"time":              {"Sleep": true},
}

var forbiddenUnitIndirectFns = map[string]map[string]bool{
	workerModulePrefix + "pkg/infrastructure/workerconfig": {"LoadWorkerConfig": true, "ReadExecutableBootstrapPayload": true},
	workerModulePrefix + "pkg/infrastructure/tunnel":       {"ReserveLoopbackPort": true},
	workerModulePrefix + "pkg/infrastructure/cas": {
		"ExtractZipSafeWithLimits": true, "ExtractTarGzSafeWithLimits": true,
		"ListCachedDigests": true, "AvailableDiskBytes": true, "AvailableDiskMiB": true, "NewRuntimeFS": true,
	},
}

func isForbiddenUnitPkgCall(alias, impPath, fn string) bool {
	key := impPath
	if key == "" {
		key = alias
	}
	if fns, ok := forbiddenUnitPkgFns[key]; ok {
		return fns[fn]
	}
	if key == "net" {
		return strings.HasPrefix(fn, "Listen") || strings.HasPrefix(fn, "Dial")
	}
	if fns, ok := forbiddenUnitIndirectFns[impPath]; ok {
		return fns[fn]
	}
	return false
}

func isProductionGoFile(path string) bool {
	return strings.HasSuffix(path, ".go") && !strings.HasSuffix(path, "_test.go")
}

func isAnyGoFile(path string) bool {
	return strings.HasSuffix(path, ".go")
}

func walkGoTree(t *testing.T, dir string, match func(string) bool, fn func(string)) {
	t.Helper()
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() || !match(path) {
			return walkErr
		}
		fn(path)
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", dir, err)
	}
}

func parseGoImportsOnly(t *testing.T, fset *token.FileSet, path string) *ast.File {
	t.Helper()
	af, err := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
	if err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	return af
}

func isSubpathOf(path, root string) bool {
	cleanPath := filepath.Clean(path)
	cleanRoot := filepath.Clean(root)
	if cleanPath == cleanRoot {
		return true
	}
	return strings.HasPrefix(cleanPath, cleanRoot+string(os.PathSeparator))
}

func assertDirFilesWithinLOCCeiling(t *testing.T, dirPath string, ceiling int, match func(string) bool) {
	t.Helper()
	walkGoTree(t, dirPath, match, func(path string) {
		raw, readErr := os.ReadFile(path)
		if readErr != nil {
			t.Fatalf("read %s: %v", path, readErr)
		}
		if lines := countFileLines(raw); lines > ceiling {
			t.Errorf("file %s has %d lines, exceeding ceiling of %d LOC", path, lines, ceiling)
		}
	})
}

func countFileLines(raw []byte) int {
	if len(raw) == 0 {
		return 0
	}
	trimmed := bytes.TrimRight(raw, "\r\n")
	if len(trimmed) == 0 {
		return 1
	}
	return bytes.Count(trimmed, []byte{'\n'}) + 1
}

func assertNoOsEnvCalls(t *testing.T, fset *token.FileSet, filePath string) {
	t.Helper()
	astFile, err := parser.ParseFile(fset, filePath, nil, 0)
	if err != nil {
		t.Fatalf("parse %s: %v", filePath, err)
	}
	envAliases, dotImported := collectEnvAliasesAndCheckBlockedPkgs(t, filePath, astFile)
	if len(envAliases) == 0 && !dotImported {
		return
	}
	forbiddenFns := map[string]bool{
		"Getenv": true, "LookupEnv": true, "Environ": true, "ExpandEnv": true,
		"Setenv": true, "Unsetenv": true, "Clearenv": true,
	}
	ast.Inspect(astFile, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		checkOsEnvCallExpr(t, filePath, call, envAliases, dotImported, forbiddenFns)
		return true
	})
}

func collectEnvAliasesAndCheckBlockedPkgs(t *testing.T, filePath string, astFile *ast.File) (map[string]bool, bool) {
	t.Helper()
	envAliases := map[string]bool{}
	dotImported := false
	for _, imp := range astFile.Imports {
		raw := strings.Trim(imp.Path.Value, `"`)
		if raw != "os" && raw != "syscall" {
			continue
		}
		if imp.Name == nil {
			envAliases[raw] = true
		} else if imp.Name.Name == "." {
			dotImported = true
			t.Errorf("dot-import of %q prohibited outside workerconfig in %s", raw, filePath)
		} else if imp.Name.Name != "_" {
			envAliases[imp.Name.Name] = true
		}
	}
	return envAliases, dotImported
}

func checkOsEnvCallExpr(
	t *testing.T,
	filePath string,
	call *ast.CallExpr,
	envAliases map[string]bool,
	dotImported bool,
	forbiddenFns map[string]bool,
) {
	t.Helper()
	switch fun := call.Fun.(type) {
	case *ast.SelectorExpr:
		if fun.Sel != nil && forbiddenFns[fun.Sel.Name] {
			if pkg, isIdent := fun.X.(*ast.Ident); isIdent && envAliases[pkg.Name] {
				t.Errorf("forbidden %s.%s call outside workerconfig package in %s", pkg.Name, fun.Sel.Name, filePath)
			}
		}
	case *ast.Ident:
		if dotImported && forbiddenFns[fun.Name] {
			t.Errorf("forbidden dot-imported env call %s outside workerconfig package in %s", fun.Name, filePath)
		}
	}
}

func collectPkgAliases(astFile *ast.File, targetPkg string) map[string]bool {
	aliases := map[string]bool{}
	for _, imp := range astFile.Imports {
		if strings.Trim(imp.Path.Value, `"`) != targetPkg {
			continue
		}
		if imp.Name == nil {
			aliases[filepath.Base(targetPkg)] = true
		} else if imp.Name.Name != "_" && imp.Name.Name != "." {
			aliases[imp.Name.Name] = true
		}
	}
	return aliases
}
