// Command check-alert-lease-clock fails when a query on the guarded lease,
// membership, Issue, or durable queue tables reads or writes the clock without going
// through the shared millisecond clock helpers, or when non-test code
// references SetDatabaseClockForTest.
//
// SQLite's CURRENT_TIMESTAMP and datetime() only have whole-second precision,
// so a lease query bound with plain bind() silently shortens every TTL by up to
// a second (see the alertClockSQL comment in internal/meta/alert_engine.go).
package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

const (
	clockHelper   = "alertClockSQL"
	expiryHelper  = "alertLeaseExpiry"
	testClockHook = "SetDatabaseClockForTest"
	hint          = "wrap the query in s.alertClockSQL(...) and build expiries with s.alertLeaseExpiry(ttl)"
	scalarClock   = `(?:coalesce|ifnull|nullif|greatest|least|datetime|strftime|julianday|to_timestamp|timestamp|cast)`
	boundClock    = `(?:` + scalarClock + `\s*\([^)]*)?(?:\?|\$[0-9]+)`
)

var (
	guardedLeaseTables = []string{
		"alert_engine_members",
		"alert_rule_leases",
		"source_map_upload_pins",
		"source_map_sweep_claims",
		"platform_alert_transitions",
		"telemetry_inbox",
		"issues",
		"issue_lifecycle_events",
		"issue_ai_jobs",
		"ai_agents",
	}
	guardedClockColumnNames = []string{
		"available_at",
		"accepted_at",
		"status_changed_at",
		"claim_until",
		"expires_at",
		"eligible_at",
		"lease_until",
		"last_heartbeat_at",
		"context_cutoff_at",
		"created_at",
		"finished_at",
	}
	guardedTableAlternation = buildGuardedTableAlternation(guardedLeaseTables)
	guardedColAlternation   = buildGuardedTableAlternation(guardedClockColumnNames)
	leaseTable              = regexp.MustCompile(`(?i)\b(` + guardedTableAlternation + `)\b`)
	insertGuardedTable      = regexp.MustCompile(
		`(?i)\bINSERT\s+INTO\s+(?:[a-z_][a-z0-9_]*\.)?(` + guardedTableAlternation + `)\b`,
	)
	secondOnlyTime     = regexp.MustCompile(`(?i)\bdatetime\s*\(\s*'now'`)
	secondOnlyStrftime = regexp.MustCompile(`(?i)\bstrftime\s*\(\s*'[^']*%(?:S|T|s)[^']*'\s*,\s*'now'`)
	unixepochNow       = regexp.MustCompile(`(?i)\bunixepoch\s*\(\s*'now'\s*((?:,[^)]*)?)\)`)
	subsecModifier     = regexp.MustCompile(`(?i),\s*'subsec'\s*(?:,|$)`)
	secondOnlyTimeCall = regexp.MustCompile(`(?i)\bdatetime\s*\(\s*'now'(?:\s*,\s*[^)]*)?\)`)
	// Matches bound placeholders (? or $n) assigned to or compared against
	// guarded clock columns in forward, reversed, scalar-function
	// (such as COALESCE(?, ...), CAST(? AS ...)), or BETWEEN forms.
	boundLeaseClockPatterns = []*regexp.Regexp{
		// A bound CASE condition is fine, but the timestamp branches must use the database clock.
		regexp.MustCompile(`(?i)\b(` + guardedColAlternation + `)\s*=\s*case\b[^;]*?\b(?:then|else)\s*` + boundClock),
		regexp.MustCompile(`(?i)\b(` + guardedColAlternation + `)\s*(?:=|<=|>=|<|>|<>|!=)\s*` + boundClock),
		regexp.MustCompile(
			`(?i)(?:\?|\$[0-9]+)\s*(?:=|<=|>=|<|>|<>|!=)\s*(?:[a-z_][a-z0-9_]*\.)?(` + guardedColAlternation + `)\b`,
		),
		regexp.MustCompile(
			`(?i)\b` + scalarClock + `\s*\([^)]*(?:\?|\$[0-9]+)[^)]*\)\s*(?:=|<=|>=|<|>|<>|!=)\s*(?:[a-z_][a-z0-9_]*\.)?(` + guardedColAlternation + `)\b`,
		),
		regexp.MustCompile(
			`(?i)\b(?:coalesce|ifnull|nullif|greatest|least)\s*\([^)]*(?:\?|\$[0-9]+)[^)]*\b(` + guardedColAlternation + `)\b`,
		),
		regexp.MustCompile(
			`(?i)\b(?:coalesce|ifnull|nullif|greatest|least)\s*\([^)]*\b(` + guardedColAlternation + `)\b[^)]*(?:\?|\$[0-9]+)`,
		),
		regexp.MustCompile(
			`(?i)\b(` + guardedColAlternation + `)\s+between\s+(?:(?:\?|\$[0-9]+)|[^\s;]+\s+and\s+(?:\?|\$[0-9]+))`,
		),
		regexp.MustCompile(
			`(?i)(?:\?|\$[0-9]+)\s+between\s+(?:[a-z_][a-z0-9_]*\.)?(` + guardedColAlternation + `)\b`,
		),
	}
	guardedClockColumns = buildGuardedColumnSet(guardedClockColumnNames)
)

func buildGuardedColumnSet(cols []string) map[string]bool {
	set := make(map[string]bool, len(cols))
	for _, col := range cols {
		set[col] = true
	}
	return set
}

func buildGuardedTableAlternation(tables []string) string {
	escaped := make([]string, len(tables))
	for i, name := range tables {
		escaped[i] = regexp.QuoteMeta(name)
	}
	return strings.Join(escaped, "|")
}

type violation struct {
	pos     token.Position
	message string
}

type queryVarInfo struct {
	pos        token.Pos
	fromExpiry bool
}

func main() {
	dir := "internal/meta"
	if len(os.Args) > 1 {
		dir = os.Args[1]
	}
	violations, err := checkDir(dir)
	if err != nil {
		fmt.Fprintln(os.Stderr, "check-alert-lease-clock:", err)
		os.Exit(2)
	}
	if filepath.Clean(dir) == filepath.Clean("internal/meta") {
		if _, statErr := os.Stat("go.mod"); statErr == nil {
			treeViolations, treeErr := checkTreeTestClockHook([]string{"internal", "cmd"}, dir)
			if treeErr != nil {
				fmt.Fprintln(os.Stderr, "check-alert-lease-clock:", treeErr)
				os.Exit(2)
			}
			violations = append(violations, treeViolations...)
		}
	}
	if len(violations) == 0 {
		fmt.Printf("check-alert-lease-clock: %s lease and membership queries use the shared alert clock\n", dir)
		return
	}
	for _, v := range violations {
		fmt.Fprintf(os.Stderr, "%s:%d: %s\n", v.pos.Filename, v.pos.Line, v.message)
	}
	fmt.Fprintf(os.Stderr, "check-alert-lease-clock: %d violation(s); %s\n", len(violations), hint)
	os.Exit(1)
}

func checkDir(dir string) ([]violation, error) {
	paths, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		return nil, err
	}
	sort.Strings(paths)
	fset := token.NewFileSet()
	var violations []violation
	checked := 0
	for _, path := range paths {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return nil, err
		}
		checked++
		violations = append(violations, checkFile(fset, file)...)
	}
	if checked == 0 {
		return nil, fmt.Errorf("no non-test Go files in %s", dir)
	}
	return violations, nil
}

// checkTreeTestClockHook scans production Go files across the given root
// directories for any reference to SetDatabaseClockForTest outside its
// definition, skipping skipDir (already scanned by checkDir), generated ent
// code, testdata, and *_test.go files.
func checkTreeTestClockHook(roots []string, skipDir string) ([]violation, error) {
	cleanSkip := filepath.Clean(skipDir)
	fset := token.NewFileSet()
	var paths []string
	for _, root := range roots {
		if _, err := os.Stat(root); err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return nil, err
		}
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			clean := filepath.Clean(path)
			if d.IsDir() {
				name := d.Name()
				if clean == cleanSkip || clean == filepath.Clean("internal/db/ent") || name == "testdata" ||
					(strings.HasPrefix(name, ".") && name != ".") {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			paths = append(paths, path)
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	sort.Strings(paths)
	var violations []violation
	for _, path := range paths {
		file, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return nil, err
		}
		violations = append(violations, checkTestClockHook(fset, file)...)
	}
	return violations, nil
}

// checkFile inspects every function on its own: a clock-reading lease query or
// alertLeaseExpiry fragment must either be passed straight to alertClockSQL or
// live in a local variable that only ever reaches alertClockSQL. Non-test files
// may not reference SetDatabaseClockForTest other than defining it.
func checkFile(fset *token.FileSet, file *ast.File) []violation {
	var violations []violation
	report := func(pos token.Pos, format string, args ...any) {
		violations = append(violations, violation{pos: fset.Position(pos), message: fmt.Sprintf(format, args...)})
	}
	violations = append(violations, checkTestClockHook(fset, file)...)
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			checkScope(decl, report)
			continue
		}
		checkScope(fn.Body, report)
	}
	return violations
}

func checkTestClockHook(fset *token.FileSet, file *ast.File) []violation {
	var violations []violation
	walk(file, func(node ast.Node, stack []ast.Node) {
		ident, ok := node.(*ast.Ident)
		if !ok || ident.Name != testClockHook {
			return
		}
		if fn, ok := parentOf(stack).(*ast.FuncDecl); ok && fn.Name == ident {
			return
		}
		violations = append(violations, violation{
			pos:     fset.Position(ident.Pos()),
			message: fmt.Sprintf("%s is test-only and must not be referenced from non-test code", testClockHook),
		})
	})
	return violations
}

func checkScope(scope ast.Node, report func(token.Pos, string, ...any)) {
	// Local variables holding the SQL expression returned by alertLeaseExpiry.
	expiryVars := collectExpiryVars(scope)
	// Local variables holding a clock-reading lease query or alertLeaseExpiry query, keyed by name.
	queryVars := map[string]queryVarInfo{}
	walk(scope, func(node ast.Node, stack []ast.Node) {
		expr, ok := node.(ast.Expr)
		if !ok || !isStringRoot(expr, stack) {
			return
		}
		text := literalText(expr)
		onLeaseTable := leaseTable.MatchString(text)
		usesExpiry := exprReferencesAny(expr, expiryVars)
		if onLeaseTable {
			if secondOnlyTime.MatchString(text) {
				report(expr.Pos(), "lease/membership query uses second-precision datetime('now', ...)")
			}
			if secondOnlyStrftime.MatchString(text) || usesSecondOnlyUnixepoch(text) {
				report(expr.Pos(), "query uses a second-precision SQLite clock")
			}
			if matchesBoundLeaseClock(text) {
				report(
					expr.Pos(),
					"lease/membership query binds caller timestamp to a guarded clock column instead of database clock",
				)
			}
			if col, ok := insertBindsGuardedClock(text); ok {
				report(
					expr.Pos(),
					"lease/membership INSERT binds caller timestamp to %s instead of database clock",
					col,
				)
			}
		}
		readsClock := (onLeaseTable && strings.Contains(text, "CURRENT_TIMESTAMP")) || usesExpiry
		if !readsClock {
			return
		}
		parent := parentOf(stack)
		if isClockHelperCall(parent) {
			return
		}
		if name, ok := assignedName(parent, expr); ok {
			prev := queryVars[name]
			if prev.pos == token.NoPos {
				prev.pos = expr.Pos()
			}
			prev.fromExpiry = prev.fromExpiry || usesExpiry
			queryVars[name] = prev
			return
		}
		if usesExpiry {
			report(expr.Pos(), "query using %s is not wrapped in %s", expiryHelper, clockHelper)
			return
		}
		report(expr.Pos(), "lease/membership query reads CURRENT_TIMESTAMP without %s", clockHelper)
	})

	// Also catch alertLeaseExpiry variables that bypass string concatenation
	// (e.g. passed to fmt.Sprintf or directly to bind without alertClockSQL).
	if len(expiryVars) > 0 {
		walk(scope, func(node ast.Node, stack []ast.Node) {
			ident, ok := node.(*ast.Ident)
			if !ok || !expiryVars[ident.Name] {
				return
			}
			if isSelectorField(parentOf(stack), ident) || isAssignTarget(parentOf(stack), ident) {
				return
			}
			if insideStringConcat(stack) {
				return
			}
			parent := parentOf(stack)
			if isClockHelperCall(parent) {
				return
			}
			if call, ok := parent.(*ast.CallExpr); ok && isStringFormatCall(call) {
				callParent := parentOf(stack[:len(stack)-1])
				if isClockHelperCall(callParent) {
					return
				}
				if name, ok := assignedName(callParent, call); ok {
					prev := queryVars[name]
					if prev.pos == token.NoPos {
						prev.pos = call.Pos()
					}
					prev.fromExpiry = true
					queryVars[name] = prev
					return
				}
				report(
					call.Pos(),
					"%s result %q formatted into query without %s",
					expiryHelper,
					ident.Name,
					clockHelper,
				)
				return
			}
			report(ident.Pos(), "%s result %q is used without %s", expiryHelper, ident.Name, clockHelper)
		})
	}

	if len(queryVars) == 0 {
		return
	}
	wrapped, misused := map[string]bool{}, map[string]bool{}
	walk(scope, func(node ast.Node, stack []ast.Node) {
		ident, ok := node.(*ast.Ident)
		if !ok {
			return
		}
		info, tracked := queryVars[ident.Name]
		if !tracked || isSelectorField(parentOf(stack), ident) {
			return
		}
		parent := parentOf(stack)
		switch {
		case isClockHelperCall(parent):
			wrapped[ident.Name] = true
		case isAssignTarget(parent, ident):
		default:
			misused[ident.Name] = true
			if info.fromExpiry {
				report(
					ident.Pos(),
					"%q holds a query using %s but is used without %s",
					ident.Name,
					expiryHelper,
					clockHelper,
				)
				return
			}
			report(
				ident.Pos(),
				"%q holds a lease/membership query reading CURRENT_TIMESTAMP but is used without %s",
				ident.Name,
				clockHelper,
			)
		}
	})
	for name, info := range queryVars {
		if !wrapped[name] && !misused[name] {
			if info.fromExpiry {
				report(info.pos, "%q holds a query using %s but never reaches %s", name, expiryHelper, clockHelper)
				continue
			}
			report(info.pos, "%q holds a lease/membership query reading CURRENT_TIMESTAMP but never reaches %s",
				name, clockHelper)
		}
	}
}

func collectExpiryVars(scope ast.Node) map[string]bool {
	vars := map[string]bool{}
	walk(scope, func(node ast.Node, _ []ast.Node) {
		switch stmt := node.(type) {
		case *ast.AssignStmt:
			if len(stmt.Rhs) == 1 && len(stmt.Lhs) >= 1 && isExpiryHelperCall(unparen(stmt.Rhs[0])) {
				if ident, ok := stmt.Lhs[0].(*ast.Ident); ok && ident.Name != "_" {
					vars[ident.Name] = true
				}
			}
		case *ast.ValueSpec:
			if len(stmt.Values) == 1 && len(stmt.Names) >= 1 && isExpiryHelperCall(unparen(stmt.Values[0])) {
				if stmt.Names[0].Name != "_" {
					vars[stmt.Names[0].Name] = true
				}
			}
		}
	})
	return vars
}

func usesSecondOnlyUnixepoch(text string) bool {
	for _, call := range unixepochNow.FindAllStringSubmatch(text, -1) {
		if !subsecModifier.MatchString(call[1]) {
			return true
		}
	}
	return false
}

func matchesBoundLeaseClock(text string) bool {
	cleaned := secondOnlyTimeCall.ReplaceAllString(text, "CURRENT_TIMESTAMP")
	for _, re := range boundLeaseClockPatterns {
		if re.MatchString(cleaned) {
			return true
		}
	}
	return false
}

// insertBindsGuardedClock detects INSERT INTO <guarded_table> (<cols>) VALUES (...)
// or SELECT ... where a guarded time column (available_at, claim_until, expires_at)
// receives a SQL placeholder (? or $n) instead of CURRENT_TIMESTAMP / alertLeaseExpiry.
func insertBindsGuardedClock(query string) (string, bool) {
	matches := insertGuardedTable.FindAllStringIndex(query, -1)
	for _, m := range matches {
		rest := strings.TrimSpace(query[m[1]:])
		if !strings.HasPrefix(rest, "(") {
			continue
		}
		colBody, afterCols, ok := extractParenGroup(rest)
		if !ok {
			continue
		}
		cols := splitTopLevelComma(colBody)
		guardedCols := map[int]string{}
		for idx, rawCol := range cols {
			name := strings.ToLower(strings.Trim(strings.TrimSpace(rawCol), "\"`"))
			if guardedClockColumns[name] {
				guardedCols[idx] = name
			}
		}
		if len(guardedCols) == 0 {
			continue
		}
		afterCols = strings.TrimSpace(afterCols)
		upper := strings.ToUpper(afterCols)
		switch {
		case hasKeywordPrefix(upper, "VALUES"):
			tuples := strings.TrimSpace(afterCols[len("VALUES"):])
			for strings.HasPrefix(tuples, "(") {
				valBody, next, ok := extractParenGroup(tuples)
				if !ok {
					break
				}
				vals := splitTopLevelComma(valBody)
				for idx, colName := range guardedCols {
					if idx < len(vals) && containsSQLPlaceholder(vals[idx]) {
						return colName, true
					}
				}
				next = strings.TrimSpace(next)
				if !strings.HasPrefix(next, ",") {
					break
				}
				tuples = strings.TrimSpace(next[1:])
			}
		case hasKeywordPrefix(upper, "SELECT"):
			selectExprs := sliceBeforeTopLevelKeyword(strings.TrimSpace(afterCols[len("SELECT"):]))
			vals := splitTopLevelComma(selectExprs)
			for idx, colName := range guardedCols {
				if idx < len(vals) && containsSQLPlaceholder(vals[idx]) {
					return colName, true
				}
			}
		}
	}
	return "", false
}

func hasKeywordPrefix(upper, kw string) bool {
	if !strings.HasPrefix(upper, kw) {
		return false
	}
	if len(upper) == len(kw) {
		return true
	}
	next := upper[len(kw)]
	return !(next >= 'A' && next <= 'Z' || next >= '0' && next <= '9' || next == '_')
}

// extractParenGroup splits a string starting with '(' into the content inside
// the matching ')' and the remainder after it, ignoring parens inside SQL
// single-quoted strings.
func extractParenGroup(s string) (inside, rest string, ok bool) {
	if !strings.HasPrefix(s, "(") {
		return "", "", false
	}
	depth := 0
	inQuote := false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if inQuote {
			if ch == '\'' {
				if i+1 < len(s) && s[i+1] == '\'' {
					i++
					continue
				}
				inQuote = false
			}
			continue
		}
		switch ch {
		case '\'':
			inQuote = true
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return s[1:i], s[i+1:], true
			}
		}
	}
	return "", "", false
}

// splitTopLevelComma splits a SQL list on commas outside nested parentheses
// and single-quoted strings.
func splitTopLevelComma(s string) []string {
	var parts []string
	depth := 0
	inQuote := false
	start := 0
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if inQuote {
			if ch == '\'' {
				if i+1 < len(s) && s[i+1] == '\'' {
					i++
					continue
				}
				inQuote = false
			}
			continue
		}
		switch ch {
		case '\'':
			inQuote = true
		case '(':
			depth++
		case ')':
			if depth > 0 {
				depth--
			}
		case ',':
			if depth == 0 {
				parts = append(parts, s[start:i])
				start = i + 1
			}
		}
	}
	parts = append(parts, s[start:])
	return parts
}

func sliceBeforeTopLevelKeyword(s string) string {
	depth := 0
	inQuote := false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if inQuote {
			if ch == '\'' {
				if i+1 < len(s) && s[i+1] == '\'' {
					i++
					continue
				}
				inQuote = false
			}
			continue
		}
		switch ch {
		case '\'':
			inQuote = true
		case '(':
			depth++
		case ')':
			if depth > 0 {
				depth--
			}
		case ';':
			if depth == 0 {
				return s[:i]
			}
		}
		if depth == 0 && (i == 0 || !isIdentChar(s[i-1])) {
			upper := strings.ToUpper(s[i:])
			for _, kw := range []string{"FROM", "WHERE", "ON", "UNION", "RETURNING"} {
				if hasKeywordPrefix(upper, kw) {
					return s[:i]
				}
			}
		}
	}
	return s
}

func isIdentChar(ch byte) bool {
	return (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '_'
}

// containsSQLPlaceholder reports whether expr contains a SQL bind placeholder
// (? or $n) outside single-quoted string literals.
func containsSQLPlaceholder(expr string) bool {
	inQuote := false
	for i := 0; i < len(expr); i++ {
		ch := expr[i]
		if inQuote {
			if ch == '\'' {
				if i+1 < len(expr) && expr[i+1] == '\'' {
					i++
					continue
				}
				inQuote = false
			}
			continue
		}
		switch ch {
		case '\'':
			inQuote = true
		case '?':
			return true
		case '$':
			if i+1 < len(expr) && expr[i+1] >= '0' && expr[i+1] <= '9' {
				return true
			}
		}
	}
	return false
}

// walk visits nodes depth-first and hands each one its ancestors, skipping parentheses.
func walk(root ast.Node, visit func(ast.Node, []ast.Node)) {
	var stack []ast.Node
	ast.Inspect(root, func(node ast.Node) bool {
		if node == nil {
			stack = stack[:len(stack)-1]
			return true
		}
		visit(node, stack)
		stack = append(stack, node)
		return true
	})
}

func parentOf(stack []ast.Node) ast.Node {
	for i := len(stack) - 1; i >= 0; i-- {
		if _, paren := stack[i].(*ast.ParenExpr); !paren {
			return stack[i]
		}
	}
	return nil
}

// isStringRoot reports whether expr is the outermost expression of a string literal or of a
// `+` concatenation, so each query is examined once and as a whole.
func isStringRoot(expr ast.Expr, stack []ast.Node) bool {
	switch e := expr.(type) {
	case *ast.BasicLit:
		if e.Kind != token.STRING {
			return false
		}
	case *ast.BinaryExpr:
		if e.Op != token.ADD {
			return false
		}
	default:
		return false
	}
	parent, ok := parentOf(stack).(*ast.BinaryExpr)
	return !ok || parent.Op != token.ADD
}

func insideStringConcat(stack []ast.Node) bool {
	for i := len(stack) - 1; i >= 0; i-- {
		if bin, ok := stack[i].(*ast.BinaryExpr); ok && bin.Op == token.ADD {
			return true
		}
		if _, paren := stack[i].(*ast.ParenExpr); !paren {
			return false
		}
	}
	return false
}

// literalText joins the string literals of a concatenation; non-literal operands become a space.
func literalText(expr ast.Expr) string {
	switch e := expr.(type) {
	case *ast.BasicLit:
		if e.Kind == token.STRING {
			if text, err := strconv.Unquote(e.Value); err == nil {
				return text
			}
		}
	case *ast.ParenExpr:
		return literalText(e.X)
	case *ast.BinaryExpr:
		if e.Op == token.ADD {
			return literalText(e.X) + literalText(e.Y)
		}
	}
	return " "
}

func exprReferencesAny(expr ast.Expr, names map[string]bool) bool {
	if len(names) == 0 {
		return false
	}
	found := false
	walk(expr, func(node ast.Node, stack []ast.Node) {
		if found {
			return
		}
		ident, ok := node.(*ast.Ident)
		if !ok || !names[ident.Name] {
			return
		}
		if isSelectorField(parentOf(stack), ident) {
			return
		}
		found = true
	})
	return found
}

func isSelectorField(parent ast.Node, ident *ast.Ident) bool {
	sel, ok := parent.(*ast.SelectorExpr)
	return ok && sel.Sel == ident
}

func isClockHelperCall(node ast.Node) bool {
	return isNamedCall(node, clockHelper)
}

func isExpiryHelperCall(node ast.Node) bool {
	return isNamedCall(node, expiryHelper)
}

func isStringFormatCall(call *ast.CallExpr) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	return ok && sel.Sel.Name == "Sprintf"
}

func isNamedCall(node ast.Node, name string) bool {
	call, ok := node.(*ast.CallExpr)
	if !ok {
		return false
	}
	switch fun := call.Fun.(type) {
	case *ast.SelectorExpr:
		return fun.Sel.Name == name
	case *ast.Ident:
		return fun.Name == name
	}
	return false
}

// assignedName returns the local variable that receives expr in `name := expr`, `name = expr`,
// `name += expr`, or `var name = expr`.
func assignedName(parent ast.Node, expr ast.Expr) (string, bool) {
	switch p := parent.(type) {
	case *ast.AssignStmt:
		for i, rhs := range p.Rhs {
			if unparen(rhs) != expr || i >= len(p.Lhs) {
				continue
			}
			if ident, ok := p.Lhs[i].(*ast.Ident); ok {
				return ident.Name, true
			}
		}
	case *ast.ValueSpec:
		for i, value := range p.Values {
			if unparen(value) == expr && i < len(p.Names) {
				return p.Names[i].Name, true
			}
		}
	}
	return "", false
}

func isAssignTarget(parent ast.Node, ident *ast.Ident) bool {
	switch p := parent.(type) {
	case *ast.AssignStmt:
		for _, lhs := range p.Lhs {
			if lhs == ident {
				return true
			}
		}
	case *ast.ValueSpec:
		for _, name := range p.Names {
			if name == ident {
				return true
			}
		}
	}
	return false
}

func unparen(expr ast.Expr) ast.Expr {
	for {
		paren, ok := expr.(*ast.ParenExpr)
		if !ok {
			return expr
		}
		expr = paren.X
	}
}
