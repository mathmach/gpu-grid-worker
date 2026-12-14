package arch_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"path/filepath"
	"strings"
	"testing"
)

func TestCyclomaticAndCognitiveComplexityCeilings(t *testing.T) {
	root := findRepoRoot(t)
	fset := token.NewFileSet()
	for _, tree := range []string{"cmd", "pkg", "tests"} {
		walkGoTree(t, filepath.Join(root, tree), isAnyGoFile, func(path string) {
			assertFileComplexityWithinCeiling(t, fset, path)
		})
	}
}

func assertFileComplexityWithinCeiling(t *testing.T, fset *token.FileSet, path string) {
	t.Helper()
	astFile, parseErr := parser.ParseFile(fset, path, nil, 0)
	if parseErr != nil {
		t.Fatalf("parse %s: %v", path, parseErr)
	}
	for _, decl := range astFile.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		if cyc, cog := computeCyclomatic(fn.Body), computeCognitive(fn.Body, 0); cyc > 15 || cog > 15 {
			pos := fset.Position(fn.Pos())
			t.Errorf("%s:%d %s exceeds complexity ceiling <=15 (cyclomatic=%d cognitive=%d)", path, pos.Line, fn.Name.Name, cyc, cog)
		}
	}
	ast.Inspect(astFile, func(n ast.Node) bool {
		lit, ok := n.(*ast.FuncLit)
		if !ok || lit.Body == nil {
			return true
		}
		if cyc, cog := computeCyclomatic(lit.Body), computeCognitive(lit.Body, 0); cyc > 15 || cog > 15 {
			pos := fset.Position(lit.Pos())
			t.Errorf("%s:%d func literal exceeds complexity ceiling <=15 (cyclomatic=%d cognitive=%d)", path, pos.Line, cyc, cog)
		}
		return true
	})
}

type parsedIfaceEntry struct {
	path    string
	pkgKey  string
	imports map[string]string
	spec    *ast.TypeSpec
	fields  []*ast.Field
	typedN  int
	hasType bool
}

func TestISPRoleInterfaceMethodCeiling(t *testing.T) {
	root := findRepoRoot(t)
	cache := loadWorkspaceTypeCache(t, root)
	typedIfaces := collectTypedInterfaceMethodCounts(t, root, cache)

	fset := token.NewFileSet()
	var all []parsedIfaceEntry
	byKey := map[string]parsedIfaceEntry{}
	for _, tree := range []string{"cmd", "pkg"} {
		walkGoTree(t, filepath.Join(root, tree), isProductionGoFile, func(path string) {
			collectInterfacesFromFile(t, root, fset, path, typedIfaces, &all, byKey)
		})
	}

	for _, item := range all {
		methods := item.typedN
		if !item.hasType {
			methods = countResolvedInterfaceMethods(item, byKey, map[string]bool{})
		}
		if methods > 5 {
			pos := fset.Position(item.spec.Pos())
			t.Errorf("%s:%d interface %s has %d resolved methods, exceeding ISP ceiling of 5", item.path, pos.Line, item.spec.Name.Name, methods)
		}
	}
}

func collectTypedInterfaceMethodCounts(t *testing.T, root string, cache *workspaceTypeCache) map[string]int {
	t.Helper()
	out := make(map[string]int)
	for _, pkg := range cache.packages {
		if len(pkg.GoFiles) == 0 || isSubpathOf(pkg.Dir, filepath.Join(root, "tests")) {
			continue
		}
		res := cache.checkPackageFiles("prod|"+pkg.ImportPath, pkg.ImportPath, pkg.Dir, pkg.GoFiles)
		if res.err != nil {
			t.Fatalf("typecheck %s: %v", pkg.ImportPath, res.err)
		}
		recordPkgInterfaceCounts(res, out)
	}
	return out
}

func recordPkgInterfaceCounts(res *checkedPkgResult, out map[string]int) {
	for id, obj := range res.info.Defs {
		tn, ok := obj.(*types.TypeName)
		if !ok {
			continue
		}
		iface, isIface := tn.Type().Underlying().(*types.Interface)
		if !isIface {
			continue
		}
		pos := res.fset.Position(id.Pos())
		key := filepath.ToSlash(filepath.Clean(pos.Filename)) + ":" + tn.Name()
		out[key] = iface.NumMethods()
	}
}

func collectInterfacesFromFile(
	t *testing.T,
	root string,
	fset *token.FileSet,
	path string,
	typedIfaces map[string]int,
	all *[]parsedIfaceEntry,
	byKey map[string]parsedIfaceEntry,
) {
	t.Helper()
	astFile, parseErr := parser.ParseFile(fset, path, nil, 0)
	if parseErr != nil {
		t.Fatalf("parse %s: %v", path, parseErr)
	}
	pkgKey := filepath.ToSlash(filepath.Dir(path))
	impMap := buildRepoImportAliasMap(root, astFile)
	ast.Inspect(astFile, func(n ast.Node) bool {
		ts, ok := n.(*ast.TypeSpec)
		if !ok {
			return true
		}
		iface, ok := ts.Type.(*ast.InterfaceType)
		if !ok || iface.Methods == nil {
			return true
		}
		typedKey := filepath.ToSlash(filepath.Clean(path)) + ":" + ts.Name.Name
		typedN, hasType := typedIfaces[typedKey]
		entry := parsedIfaceEntry{
			path: path, pkgKey: pkgKey, imports: impMap, spec: ts, fields: iface.Methods.List, typedN: typedN, hasType: hasType,
		}
		*all = append(*all, entry)
		byKey[pkgKey+"."+ts.Name.Name] = entry
		return true
	})
}

func buildRepoImportAliasMap(root string, astFile *ast.File) map[string]string {
	out := make(map[string]string, len(astFile.Imports))
	for _, imp := range astFile.Imports {
		raw := strings.Trim(imp.Path.Value, `"`)
		if !strings.HasPrefix(raw, workerModulePrefix) {
			continue
		}
		rel := strings.TrimPrefix(raw, workerModulePrefix)
		targetPkgKey := filepath.ToSlash(filepath.Join(root, filepath.FromSlash(rel)))
		alias := filepath.Base(raw)
		if imp.Name != nil && imp.Name.Name != "" && imp.Name.Name != "_" && imp.Name.Name != "." {
			alias = imp.Name.Name
		}
		out[alias] = targetPkgKey
	}
	return out
}

var stdlibInterfaceMethodCounts = map[string]int{
	"io.Closer": 1, "io.Reader": 1, "io.Writer": 1, "io.Seeker": 1,
	"io.ReadCloser": 2, "io.WriteCloser": 2, "io.ReadWriter": 2, "io.ReadWriteCloser": 3,
	"net.Conn": 8, "net.Listener": 3, "http.ResponseWriter": 3, "http.Handler": 1,
	"fs.FS": 1, "fs.File": 3, "fs.ReadDirFile": 4,
}

func countResolvedInterfaceMethods(item parsedIfaceEntry, byKey map[string]parsedIfaceEntry, seen map[string]bool) int {
	total := 0
	for _, f := range item.fields {
		if len(f.Names) > 0 {
			total += len(f.Names)
			continue
		}
		total += countEmbeddedInterfaceField(item, f.Type, byKey, seen)
	}
	return total
}

func countEmbeddedInterfaceField(item parsedIfaceEntry, expr ast.Expr, byKey map[string]parsedIfaceEntry, seen map[string]bool) int {
	switch emb := expr.(type) {
	case *ast.Ident:
		key := item.pkgKey + "." + emb.Name
		if target, exists := byKey[key]; exists && !seen[key] {
			seen[key] = true
			return countResolvedInterfaceMethods(target, byKey, seen)
		}
	case *ast.SelectorExpr:
		pkgIdent, ok := emb.X.(*ast.Ident)
		if !ok || emb.Sel == nil {
			return 1
		}
		if targetPkg, mapped := item.imports[pkgIdent.Name]; mapped {
			key := targetPkg + "." + emb.Sel.Name
			if target, exists := byKey[key]; exists && !seen[key] {
				seen[key] = true
				return countResolvedInterfaceMethods(target, byKey, seen)
			}
		}
		if stdN, ok := stdlibInterfaceMethodCounts[pkgIdent.Name+"."+emb.Sel.Name]; ok {
			return stdN
		}
	}
	return 1
}

func TestZeroInlineProseCommentsInGoFiles(t *testing.T) {
	root := findRepoRoot(t)
	fset := token.NewFileSet()
	for _, tree := range []string{"cmd", "pkg", "tests"} {
		walkGoTree(t, filepath.Join(root, tree), isAnyGoFile, func(path string) {
			assertFileZeroProseComments(t, fset, path)
		})
	}
}

func assertFileZeroProseComments(t *testing.T, fset *token.FileSet, path string) {
	t.Helper()
	astFile, parseErr := parser.ParseFile(fset, path, nil, parser.ParseComments)
	if parseErr != nil {
		t.Fatalf("parse %s: %v", path, parseErr)
	}
	for _, cg := range astFile.Comments {
		for _, c := range cg.List {
			txt := strings.TrimSpace(c.Text)
			if strings.HasPrefix(txt, "//go:build") || strings.HasPrefix(txt, "//go:embed") || strings.HasPrefix(txt, "// +build") {
				continue
			}
			pos := fset.Position(c.Pos())
			t.Errorf("prose comment prohibited in %s:%d: %s", path, pos.Line, txt)
		}
	}
}

func TestZeroSilentBlankErrorDiscardsAndUnusedParams(t *testing.T) {
	root := findRepoRoot(t)
	cache := loadWorkspaceTypeCache(t, root)
	typedFiles := map[string]*checkedPkgResult{}
	collectTypedPackageResults(t, cache, typedFiles)

	fset := token.NewFileSet()
	errReturningFns, unambiguousSingleErr := collectFallbackErrorShapes(t, root, fset)

	for _, tree := range []string{"cmd", "pkg", "tests"} {
		walkGoTree(t, filepath.Join(root, tree), isAnyGoFile, func(path string) {
			clean := filepath.Clean(path)
			if res, ok := typedFiles[clean]; ok {
				assertZeroSilentErrorDiscardsInFile(t, res.fset, path, res.files[clean], res.info, errReturningFns, unambiguousSingleErr)
				return
			}
			astFile, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				t.Fatalf("parse %s: %v", path, err)
			}
			assertZeroSilentErrorDiscardsInFile(t, fset, path, astFile, nil, errReturningFns, unambiguousSingleErr)
		})
	}
}

func collectTypedPackageResults(t *testing.T, cache *workspaceTypeCache, out map[string]*checkedPkgResult) {
	t.Helper()
	for _, pkg := range cache.packages {
		for _, grp := range []struct {
			suffix string
			files  []string
		}{
			{suffix: "", files: pkg.GoFiles},
			{suffix: "_test_int", files: pkg.TestGoFiles},
			{suffix: "_test_ext", files: pkg.XTestGoFiles},
		} {
			if len(grp.files) == 0 {
				continue
			}
			res := cache.checkPackageFiles("err|"+pkg.ImportPath+grp.suffix, pkg.ImportPath+grp.suffix, pkg.Dir, grp.files)
			if res.err != nil {
				t.Fatalf("typecheck %s%s: %v", pkg.ImportPath, grp.suffix, res.err)
			}
			for full := range res.files {
				out[full] = res
			}
		}
	}
}

func collectFallbackErrorShapes(t *testing.T, root string, fset *token.FileSet) (map[string]bool, map[string]bool) {
	t.Helper()
	errReturningFns := map[string]bool{
		"Marshal": true, "MarshalIndent": true, "Unmarshal": true,
		"Atoi": true, "ParseInt": true, "ParseUint": true, "ParseFloat": true, "ParseBool": true,
		"ReadAll": true, "ReadFile": true, "WriteFile": true, "Stat": true, "Open": true, "OpenFile": true, "Create": true,
		"SplitHostPort": true, "ResolveTCPAddr": true, "Listen": true, "Dial": true, "DialTimeout": true,
		"NewRequest": true, "Parse": true, "UserCacheDir": true, "MkdirTemp": true, "Copy": true,
		"Get": true, "Post": true, "Do": true, "DecodeString": true, "Rel": true, "Abs": true, "EvalSymlinks": true,
	}
	nonErrDecls := map[string]bool{}
	singleErrDecls := map[string]bool{
		"Unmarshal": true, "WriteFile": true, "MkdirAll": true, "Remove": true, "RemoveAll": true,
		"Rename": true, "Chmod": true, "WalkDir": true, "Encode": true, "Decode": true,
		"WriteJSON": true, "WriteMessage": true, "WriteControl": true,
	}
	for _, tree := range []string{"cmd", "pkg"} {
		walkGoTree(t, filepath.Join(root, tree), isProductionGoFile, func(path string) {
			astFile, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				t.Fatalf("parse %s: %v", path, err)
			}
			recordFunctionReturnShapes(astFile, errReturningFns, singleErrDecls, nonErrDecls)
			assertZeroUnusedFuncDeclParams(t, fset, astFile)
		})
	}
	unambiguous := map[string]bool{}
	for name := range singleErrDecls {
		if !nonErrDecls[name] {
			unambiguous[name] = true
		}
	}
	return errReturningFns, unambiguous
}

func recordFunctionReturnShapes(file *ast.File, errReturning, singleErr, nonErr map[string]bool) {
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Name == nil || fn.Type == nil {
			continue
		}
		if fn.Type.Results == nil || len(fn.Type.Results.List) == 0 {
			nonErr[fn.Name.Name] = true
			continue
		}
		list := fn.Type.Results.List
		if id, ok := list[len(list)-1].Type.(*ast.Ident); ok && id.Name == "error" {
			errReturning[fn.Name.Name] = true
			if len(list) == 1 && len(list[0].Names) <= 1 {
				singleErr[fn.Name.Name] = true
			}
			continue
		}
		nonErr[fn.Name.Name] = true
	}
}

func assertZeroSilentErrorDiscardsInFile(
	t *testing.T,
	fset *token.FileSet,
	path string,
	file *ast.File,
	info *types.Info,
	errReturningFns map[string]bool,
	unambiguousSingleErr map[string]bool,
) {
	t.Helper()
	readOnlyVars := collectReadOnlyFileIdents(file)
	ast.Inspect(file, func(n ast.Node) bool {
		switch stmt := n.(type) {
		case *ast.AssignStmt:
			checkAssignErrorDiscard(t, fset, path, stmt, info, errReturningFns)
		case *ast.ExprStmt:
			checkExprErrorDiscard(t, fset, path, stmt, info, unambiguousSingleErr)
		case *ast.DeferStmt:
			checkDeferErrorDiscard(t, fset, path, stmt, info, unambiguousSingleErr, readOnlyVars)
		}
		return true
	})
}

func checkAssignErrorDiscard(t *testing.T, fset *token.FileSet, path string, stmt *ast.AssignStmt, info *types.Info, errReturningFns map[string]bool) {
	t.Helper()
	if len(stmt.Rhs) != 1 {
		return
	}
	call, isCall := stmt.Rhs[0].(*ast.CallExpr)
	if !isCall {
		return
	}
	if allLHSBlank(stmt.Lhs) {
		pos := fset.Position(stmt.Pos())
		t.Errorf("silent blank-identifier return discard (_ = call()) prohibited in %s:%d", path, pos.Line)
		return
	}
	if len(stmt.Lhs) >= 2 && lastLHSBlank(stmt.Lhs) && isCallReturningError(path, call, info, errReturningFns) {
		pos := fset.Position(stmt.Pos())
		t.Errorf("silent multi-return error discard (x, _ := call()) prohibited in %s:%d", path, pos.Line)
	}
}

func checkExprErrorDiscard(t *testing.T, fset *token.FileSet, path string, stmt *ast.ExprStmt, info *types.Info, unambiguousSingleErr map[string]bool) {
	t.Helper()
	call, isCall := stmt.X.(*ast.CallExpr)
	if !isCall {
		return
	}
	if isInfallibleWriteOrPrintCall(call, info) {
		return
	}
	if isCallReturningError(path, call, info, unambiguousSingleErr) {
		pos := fset.Position(stmt.Pos())
		t.Errorf("silent bare error-returning call statement prohibited in %s:%d", path, pos.Line)
	}
}

func isInfallibleWriteOrPrintCall(call *ast.CallExpr, info *types.Info) bool {
	if info == nil || call == nil {
		return false
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel == nil {
		return false
	}
	if selection := info.Selections[sel]; selection != nil && selection.Obj() != nil {
		return isInfallibleWriterTypeName(selection.Recv().String())
	}
	obj := info.Uses[sel.Sel]
	if obj == nil || obj.Pkg() == nil || obj.Pkg().Path() != "fmt" {
		return false
	}
	return isStdoutPrintOrInfallibleFprint(sel.Sel.Name, call.Args, info)
}

func isInfallibleWriterTypeName(recvStr string) bool {
	switch recvStr {
	case "strings.Builder", "*strings.Builder", "bytes.Buffer", "*bytes.Buffer", "hash.Hash":
		return true
	}
	return false
}

func isStdoutPrintOrInfallibleFprint(name string, args []ast.Expr, info *types.Info) bool {
	switch name {
	case "Print", "Printf", "Println":
		return true
	case "Fprint", "Fprintf", "Fprintln":
		if len(args) == 0 {
			return false
		}
		tv, ok := info.Types[args[0]]
		if !ok || tv.Type == nil {
			return false
		}
		return isInfallibleWriterTypeName(tv.Type.String())
	default:
		return false
	}
}

func checkDeferErrorDiscard(
	t *testing.T,
	fset *token.FileSet,
	path string,
	stmt *ast.DeferStmt,
	info *types.Info,
	unambiguousSingleErr map[string]bool,
	readOnlyVars map[string]bool,
) {
	t.Helper()
	if stmt.Call == nil {
		return
	}
	if isAllowedDeferredReadOnlyClose(stmt.Call, readOnlyVars) {
		return
	}
	if isCallReturningError(path, stmt.Call, info, unambiguousSingleErr) {
		pos := fset.Position(stmt.Pos())
		t.Errorf("silent deferred error-returning call prohibited in %s:%d", path, pos.Line)
	}
}

func isAllowedDeferredReadOnlyClose(call *ast.CallExpr, readOnlyVars map[string]bool) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel == nil || sel.Sel.Name != "Close" {
		return false
	}
	if subSel, ok := sel.X.(*ast.SelectorExpr); ok && subSel.Sel != nil && subSel.Sel.Name == "Body" {
		return true
	}
	if id, ok := sel.X.(*ast.Ident); ok {
		return readOnlyVars[id.Name]
	}
	return false
}

func collectReadOnlyFileIdents(file *ast.File) map[string]bool {
	out := map[string]bool{}
	ast.Inspect(file, func(n ast.Node) bool {
		assign, ok := n.(*ast.AssignStmt)
		if !ok || len(assign.Rhs) != 1 || len(assign.Lhs) == 0 {
			return true
		}
		call, ok := assign.Rhs[0].(*ast.CallExpr)
		if !ok {
			return true
		}
		if sel, isSel := call.Fun.(*ast.SelectorExpr); isSel && sel.Sel != nil && sel.Sel.Name == "Open" {
			if id, isID := assign.Lhs[0].(*ast.Ident); isID {
				out[id.Name] = true
			}
		}
		return true
	})
	return out
}

func isCallReturningError(path string, call *ast.CallExpr, info *types.Info, fallback map[string]bool) bool {
	if isWindowsLazyProcCall(path, call) {
		return false
	}
	if info != nil {
		return callReturnsError(info, call)
	}
	return isKnownErrorCall(path, call, fallback)
}

func isWindowsLazyProcCall(path string, call *ast.CallExpr) bool {
	if !strings.HasSuffix(path, "_windows.go") {
		return false
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	return ok && sel.Sel != nil && sel.Sel.Name == "Call"
}

func lastLHSBlank(exprs []ast.Expr) bool {
	if len(exprs) == 0 {
		return false
	}
	id, ok := exprs[len(exprs)-1].(*ast.Ident)
	return ok && id.Name == "_"
}

func isKnownErrorCall(path string, call *ast.CallExpr, errReturningFns map[string]bool) bool {
	switch fn := call.Fun.(type) {
	case *ast.Ident:
		return errReturningFns[fn.Name]
	case *ast.SelectorExpr:
		if fn.Sel == nil || isWindowsLazyProcCall(path, call) {
			return false
		}
		return errReturningFns[fn.Sel.Name]
	default:
		return false
	}
}

func allLHSBlank(exprs []ast.Expr) bool {
	if len(exprs) == 0 {
		return false
	}
	for _, e := range exprs {
		id, ok := e.(*ast.Ident)
		if !ok || id.Name != "_" {
			return false
		}
	}
	return true
}

func assertZeroUnusedFuncDeclParams(t *testing.T, fset *token.FileSet, f *ast.File) {
	t.Helper()
	for _, decl := range f.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Recv != nil || fn.Body == nil || len(fn.Body.List) == 0 || fn.Type.Params == nil {
			continue
		}
		checkSingleFuncDeclUnusedParams(t, fset, fn)
	}
}

func checkSingleFuncDeclUnusedParams(t *testing.T, fset *token.FileSet, fn *ast.FuncDecl) {
	t.Helper()
	used := map[string]bool{}
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		if id, isID := n.(*ast.Ident); isID {
			used[id.Name] = true
		}
		return true
	})
	for _, fld := range fn.Type.Params.List {
		for _, pn := range fld.Names {
			if pn.Name != "_" && !used[pn.Name] {
				pos := fset.Position(pn.Pos())
				t.Errorf("unused parameter %q in function %s at %s:%d", pn.Name, fn.Name.Name, pos.Filename, pos.Line)
			}
		}
	}
}

func TestWorkerErrorCodesHaveCompleteBilingualI18nCatalogParity(t *testing.T) {
	root := findRepoRoot(t)
	fset := token.NewFileSet()
	definedCodes := parseDefinedDerrCodes(t, fset, filepath.Join(root, "pkg", "domain", "derr", "errors.go"))
	assertWorkerI18nErrorCatalogParity(t, fset, filepath.Join(root, "pkg", "presentation", "workeri18n", "localizer.go"), definedCodes)
	assertWorkerI18nMessageMapsParity(t, fset, filepath.Join(root, "pkg", "presentation", "workeri18n", "worker_messages.go"))
	assertWorkerGUIStatusMapsParity(t, fset, filepath.Join(root, "pkg", "presentation", "workergui", "gui_status_i18n.go"))
	assertWorkerGUILabelsParity(t, fset, filepath.Join(root, "pkg", "presentation", "workergui", "gui_i18n.go"))
}

func parseDefinedDerrCodes(t *testing.T, fset *token.FileSet, path string) map[string]bool {
	t.Helper()
	derrFile, err := parser.ParseFile(fset, path, nil, 0)
	if err != nil {
		t.Fatalf("parse derr/errors.go: %v", err)
	}
	defined := map[string]bool{}
	for _, decl := range derrFile.Decls {
		collectCodeConstsFromDecl(decl, defined)
	}
	return defined
}

func collectCodeConstsFromDecl(decl ast.Decl, defined map[string]bool) {
	gd, ok := decl.(*ast.GenDecl)
	if !ok || gd.Tok != token.CONST {
		return
	}
	for _, spec := range gd.Specs {
		vs, isVS := spec.(*ast.ValueSpec)
		if !isVS {
			continue
		}
		for _, name := range vs.Names {
			if strings.HasPrefix(name.Name, "Code") {
				defined[name.Name] = true
			}
		}
	}
}

func assertWorkerI18nErrorCatalogParity(t *testing.T, fset *token.FileSet, path string, definedCodes map[string]bool) {
	t.Helper()
	locFile, err := parser.ParseFile(fset, path, nil, 0)
	if err != nil {
		t.Fatalf("parse workeri18n/localizer.go: %v", err)
	}
	catalogCodes := map[string]bool{}
	ast.Inspect(locFile, func(n ast.Node) bool {
		kv, ok := n.(*ast.KeyValueExpr)
		if !ok {
			return true
		}
		sel, isSel := kv.Key.(*ast.SelectorExpr)
		if !isSel || sel.Sel == nil || !strings.HasPrefix(sel.Sel.Name, "Code") {
			return true
		}
		catalogCodes[sel.Sel.Name] = true
		assertMsgPairDistinctAndNonEmpty(t, sel.Sel.Name, kv.Value)
		return true
	})
	for code := range definedCodes {
		if !catalogCodes[code] {
			t.Errorf("derr.%s is missing from workeri18n errorCatalog", code)
		}
	}
	for code := range catalogCodes {
		if !definedCodes[code] {
			t.Errorf("workeri18n errorCatalog references undefined derr.%s", code)
		}
	}
}

func assertMsgPairDistinctAndNonEmpty(t *testing.T, code string, expr ast.Expr) {
	t.Helper()
	lit, ok := expr.(*ast.CompositeLit)
	if !ok {
		return
	}
	vals := extractStructStringFields(lit)
	en, pt := vals["EN"], vals["PT"]
	if en == "" || pt == "" || en == pt {
		t.Errorf("workeri18n errorCatalog[%s] must have non-empty distinct EN and PT strings, got en=%q pt=%q", code, en, pt)
	}
}

func assertWorkerI18nMessageMapsParity(t *testing.T, fset *token.FileSet, path string) {
	t.Helper()
	af, err := parser.ParseFile(fset, path, nil, 0)
	if err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	exactMap := parseStringMapVar(af, "workerExactPT")
	if len(exactMap) == 0 {
		t.Fatalf("missing workerExactPT entries in %s", path)
	}
	for en, pt := range exactMap {
		if en == "" || pt == "" || en == pt {
			t.Errorf("workerExactPT[%q] must be non-empty and distinct from EN, got %q", en, pt)
		}
	}
	assertPrefixPairsDistinct(t, af, path)
}

func assertPrefixPairsDistinct(t *testing.T, af *ast.File, path string) {
	t.Helper()
	pairs := parseStructSliceVar(af, "workerPrefixesPT")
	if len(pairs) == 0 {
		t.Fatalf("missing workerPrefixesPT entries in %s", path)
	}
	for _, p := range pairs {
		en, pt := p["prefixEN"], p["prefixPT"]
		if en == "" || pt == "" || en == pt {
			t.Errorf("workerPrefixesPT entry must have non-empty distinct prefixEN/prefixPT, got en=%q pt=%q", en, pt)
		}
	}
}

func assertWorkerGUIStatusMapsParity(t *testing.T, fset *token.FileSet, path string) {
	t.Helper()
	af, err := parser.ParseFile(fset, path, nil, 0)
	if err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	for _, pair := range [][2]string{
		{"statusMapPT", "statusMapEN"},
		{"pauseReasonMapPT", "pauseReasonMapEN"},
		{"simpleStatusPT", "simpleStatusEN"},
	} {
		ptMap := parseStringMapVar(af, pair[0])
		enMap := parseStringMapVar(af, pair[1])
		assertBilingualStringMapsMatch(t, pair[0], pair[1], ptMap, enMap)
	}
}

func assertBilingualStringMapsMatch(t *testing.T, ptName, enName string, ptMap, enMap map[string]string) {
	t.Helper()
	for k, ptVal := range ptMap {
		enVal, ok := enMap[k]
		if !ok {
			t.Errorf("%s key %q missing from %s", ptName, k, enName)
			continue
		}
		if ptVal == "" || enVal == "" || ptVal == enVal {
			t.Errorf("%s/%s[%q] must have non-empty distinct values, got pt=%q en=%q", ptName, enName, k, ptVal, enVal)
		}
	}
	for k := range enMap {
		if _, ok := ptMap[k]; !ok {
			t.Errorf("%s key %q missing from %s", enName, k, ptName)
		}
	}
}

func assertWorkerGUILabelsParity(t *testing.T, fset *token.FileSet, path string) {
	t.Helper()
	af, err := parser.ParseFile(fset, path, nil, 0)
	if err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	ptFields := parseStructVarFields(af, "labelsPT")
	enFields := parseStructVarFields(af, "labelsEN")
	for k, v := range ptFields {
		if v == "" {
			t.Errorf("labelsPT.%s must be non-empty", k)
		}
		if _, ok := enFields[k]; !ok {
			t.Errorf("labelsPT.%s missing from labelsEN", k)
		}
	}
	for k, v := range enFields {
		if v == "" {
			t.Errorf("labelsEN.%s must be non-empty", k)
		}
		if _, ok := ptFields[k]; !ok {
			t.Errorf("labelsEN.%s missing from labelsPT", k)
		}
	}
}

func parseStringMapVar(af *ast.File, varName string) map[string]string {
	lit := findVarCompositeLit(af, varName)
	if lit == nil {
		return nil
	}
	out := make(map[string]string, len(lit.Elts))
	for _, elt := range lit.Elts {
		kv, ok := elt.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		if k, ok := extractStringLit(kv.Key); ok {
			if v, ok := extractStringLit(kv.Value); ok {
				out[k] = v
			}
		}
	}
	return out
}

func parseStructVarFields(af *ast.File, varName string) map[string]string {
	lit := findVarCompositeLit(af, varName)
	if lit == nil {
		return nil
	}
	return extractStructStringFields(lit)
}

func parseStructSliceVar(af *ast.File, varName string) []map[string]string {
	lit := findVarCompositeLit(af, varName)
	if lit == nil {
		return nil
	}
	out := make([]map[string]string, 0, len(lit.Elts))
	for _, elt := range lit.Elts {
		if item, ok := elt.(*ast.CompositeLit); ok {
			out = append(out, extractStructStringFields(item))
		}
	}
	return out
}

func findVarCompositeLit(af *ast.File, varName string) *ast.CompositeLit {
	for _, decl := range af.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.VAR {
			continue
		}
		for _, spec := range gd.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok || len(vs.Names) == 0 || vs.Names[0].Name != varName || len(vs.Values) == 0 {
				continue
			}
			if lit, ok := vs.Values[0].(*ast.CompositeLit); ok {
				return lit
			}
		}
	}
	return nil
}

func extractStructStringFields(lit *ast.CompositeLit) map[string]string {
	out := make(map[string]string, len(lit.Elts))
	for _, elt := range lit.Elts {
		kv, ok := elt.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		id, ok := kv.Key.(*ast.Ident)
		if !ok {
			continue
		}
		if v, ok := extractStringLit(kv.Value); ok {
			out[id.Name] = v
		}
	}
	return out
}

func extractStringLit(expr ast.Expr) (string, bool) {
	bl, ok := expr.(*ast.BasicLit)
	if !ok || bl.Kind != token.STRING {
		return "", false
	}
	return strings.Trim(bl.Value, `"`+"`"), true
}

func computeCyclomatic(body *ast.BlockStmt) int {
	c := 1
	ast.Inspect(body, func(n ast.Node) bool {
		switch s := n.(type) {
		case *ast.IfStmt, *ast.ForStmt, *ast.RangeStmt:
			c++
		case *ast.CaseClause:
			if s.List != nil {
				c++
			}
		case *ast.CommClause:
			if s.Comm != nil {
				c++
			}
		case *ast.BinaryExpr:
			if s.Op == token.LAND || s.Op == token.LOR {
				c++
			}
		}
		return true
	})
	return c
}

func computeCognitive(node ast.Node, nesting int) int {
	if node == nil {
		return 0
	}
	switch s := node.(type) {
	case *ast.BlockStmt:
		return sumBlockCognitive(s.List, nesting)
	case *ast.LabeledStmt:
		return computeCognitive(s.Stmt, nesting)
	case *ast.DeclStmt:
		return computeGenDeclCognitive(s.Decl, nesting)
	case *ast.IfStmt:
		return computeIfCognitive(s, nesting, false)
	case *ast.ForStmt:
		return 1 + nesting + computeCognitive(s.Init, nesting) + computeBoolSeqs(s.Cond) + computeCognitive(s.Cond, nesting) + computeCognitive(s.Post, nesting) + computeCognitive(s.Body, nesting+1)
	case *ast.RangeStmt:
		return 1 + nesting + computeCognitive(s.X, nesting) + computeCognitive(s.Body, nesting+1)
	case *ast.SwitchStmt:
		return 1 + nesting + computeCognitive(s.Init, nesting) + computeBoolSeqs(s.Tag) + computeCognitive(s.Tag, nesting) + computeSwitchClausesCognitive(s.Body, nesting+1)
	case *ast.TypeSwitchStmt:
		return 1 + nesting + computeCognitive(s.Init, nesting) + computeCognitive(s.Assign, nesting) + computeSwitchClausesCognitive(s.Body, nesting+1)
	case *ast.SelectStmt:
		return 1 + nesting + computeSelectClausesCognitive(s.Body, nesting+1)
	case *ast.FuncLit:
		return computeCognitive(s.Body, nesting+1)
	default:
		return computeLeafStmtCognitive(node, nesting)
	}
}

func computeGenDeclCognitive(decl ast.Decl, nesting int) int {
	gd, ok := decl.(*ast.GenDecl)
	if !ok {
		return 0
	}
	total := 0
	for _, sp := range gd.Specs {
		if vs, isVS := sp.(*ast.ValueSpec); isVS {
			total += sumExprListCognitive(vs.Values, nesting, true)
		}
	}
	return total
}

func sumBlockCognitive(stmts []ast.Stmt, nesting int) int {
	total := 0
	for _, st := range stmts {
		total += computeCognitive(st, nesting)
	}
	return total
}

func computeSwitchClausesCognitive(body *ast.BlockStmt, nextNesting int) int {
	if body == nil {
		return 0
	}
	total := 0
	for _, st := range body.List {
		if cc, ok := st.(*ast.CaseClause); ok {
			total += sumExprListCognitive(cc.List, nextNesting, true)
			total += sumBlockCognitive(cc.Body, nextNesting)
		}
	}
	return total
}

func computeSelectClausesCognitive(body *ast.BlockStmt, nextNesting int) int {
	if body == nil {
		return 0
	}
	total := 0
	for _, st := range body.List {
		if cc, ok := st.(*ast.CommClause); ok {
			total += computeCognitive(cc.Comm, nextNesting)
			total += sumBlockCognitive(cc.Body, nextNesting)
		}
	}
	return total
}

func computeLeafStmtCognitive(node ast.Node, nesting int) int {
	switch s := node.(type) {
	case *ast.AssignStmt:
		return sumExprListCognitive(s.Rhs, nesting, true)
	case *ast.ReturnStmt:
		return sumExprListCognitive(s.Results, nesting, true)
	case *ast.SendStmt:
		return computeBoolSeqs(s.Value) + computeCognitive(s.Chan, nesting) + computeCognitive(s.Value, nesting)
	case *ast.ExprStmt:
		return computeCognitive(s.X, nesting)
	case *ast.DeferStmt:
		return computeCognitive(s.Call, nesting)
	case *ast.GoStmt:
		return computeCognitive(s.Call, nesting)
	case *ast.CallExpr:
		return computeCognitive(s.Fun, nesting) + sumExprListCognitive(s.Args, nesting, true)
	case *ast.CompositeLit:
		return sumExprListCognitive(s.Elts, nesting, false)
	case *ast.KeyValueExpr:
		return computeBoolSeqs(s.Value) + computeCognitive(s.Value, nesting)
	case *ast.UnaryExpr:
		return computeCognitive(s.X, nesting)
	case *ast.ParenExpr:
		return computeCognitive(s.X, nesting)
	case *ast.BinaryExpr:
		return computeCognitive(s.X, nesting) + computeCognitive(s.Y, nesting)
	case *ast.BranchStmt:
		if s.Label != nil {
			return 1
		}
	}
	return 0
}

func sumExprListCognitive(exprs []ast.Expr, nesting int, includeBool bool) int {
	total := 0
	for _, e := range exprs {
		if includeBool {
			total += computeBoolSeqs(e)
		}
		total += computeCognitive(e, nesting)
	}
	return total
}

func computeIfCognitive(s *ast.IfStmt, nesting int, isElseIf bool) int {
	score := 1 + computeCognitive(s.Init, nesting) + computeBoolSeqs(s.Cond) + computeCognitive(s.Cond, nesting) + computeCognitive(s.Body, nesting+1)
	if !isElseIf {
		score += nesting
	}
	if s.Else == nil {
		return score
	}
	if nextIf, ok := s.Else.(*ast.IfStmt); ok {
		return score + computeIfCognitive(nextIf, nesting, true)
	}
	return score + 1 + computeCognitive(s.Else, nesting+1)
}

func computeBoolSeqs(e ast.Expr) int {
	ops := collectLogicalOps(e)
	if len(ops) == 0 {
		return 0
	}
	seqs := 1
	for i := 1; i < len(ops); i++ {
		if ops[i] != ops[i-1] {
			seqs++
		}
	}
	return seqs
}

func collectLogicalOps(e ast.Expr) []token.Token {
	switch x := e.(type) {
	case *ast.ParenExpr:
		return collectLogicalOps(x.X)
	case *ast.UnaryExpr:
		if x.Op == token.NOT {
			return collectLogicalOps(x.X)
		}
	case *ast.BinaryExpr:
		if x.Op == token.LAND || x.Op == token.LOR {
			out := append(collectLogicalOps(x.X), x.Op)
			return append(out, collectLogicalOps(x.Y)...)
		}
	}
	return nil
}
