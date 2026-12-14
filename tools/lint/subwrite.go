package main

import (
	"fmt"
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/tools/go/analysis"
)

// subwrite enforces that billing.subscriptions is mutated solely through
// internal/subscriptionlog, and that inside internal/subscriptionlog only
// reproject.go calls gen UPDATE methods that write derived subscription columns
// (except the temporary phase3LegacyProviderDerivedQueries allowlist pending
// Phase 4 provider/import cutover). It discovers sqlc write methods
// automatically via an ObjectFact exported from internal/db/gen and also
// forbids raw SQL writes to subscriptions outside internal/subscriptionlog,
// internal/db/gen, critical, tools, and tests. This rule is strict: no
// //openrails: exception is accepted.
var subwrite = &analysis.Analyzer{
	Name:      "subwrite",
	Doc:       "billing.subscriptions is mutated only through internal/subscriptionlog, with derived columns written only by reproject.go",
	FactTypes: []analysis.Fact{new(writesSubscriptions)},
	Run:       runSubWrite,
}

type writesSubscriptions struct {
	Kind           string
	DerivedColumns []string
}

func (*writesSubscriptions) AFact() {}

func (f *writesSubscriptions) String() string {
	if len(f.DerivedColumns) > 0 {
		return fmt.Sprintf("writes billing.subscriptions (%s: %s)", f.Kind, strings.Join(f.DerivedColumns, ","))
	}
	if f.Kind != "" {
		return fmt.Sprintf("writes billing.subscriptions (%s)", f.Kind)
	}
	return "writes billing.subscriptions"
}

// phase3LegacyProviderDerivedQueries is the temporary Phase 3 allowlist of
// remaining non-engine provider and import derived-column UPDATE queries in
// internal/subscriptionlog to be retired in Phase 4. TakeoverSubscriptionToEngine
// and EndCanceledSubscriptionAccess are intentionally excluded.
var phase3LegacyProviderDerivedQueries = map[string]bool{
	"UpdateSubscriptionAt":             true,
	"SettleBookEnd":                    true,
	"MarkSubscriptionProviderEnded":    true,
	"SetPendingChange":                 true,
	"StampProviderRead":                true,
	"HydrateSubscriptionPeriodStart":   true,
	"MarkProviderStopPending":          true,
	"ClearSubscriptionDeletionMarker":  true,
	"RecoverCCBillEndReason":           true,
	"RecoverCCBillChargebackEndReason": true,
	"BackdateSubscriptionCanceledAt":   true,
	"EndUnreadSubscriptions":           true,
	"ApplyPendingImportEnd":            true,
	"FillImportedCancels":              true,
}

var (
	sqlLineComment  = regexp.MustCompile(`--[^\n]*`)
	sqlBlockComment = regexp.MustCompile(`(?s)/\*.*?\*/`)
	genSubUpdateSQL = regexp.MustCompile(`(?i)\bUPDATE(?:\s+ONLY)?\s+billing\.subscriptions\b`)
	genSubInsertSQL = regexp.MustCompile(`(?i)\bINSERT\s+INTO\s+billing\.subscriptions\b`)
	genSubDeleteSQL = regexp.MustCompile(`(?i)\bDELETE\s+FROM(?:\s+ONLY)?\s+billing\.subscriptions\b`)
	rawSubWriteSQL  = regexp.MustCompile(`(?i)\b(INSERT\s+INTO|UPDATE(?:\s+ONLY)?|DELETE\s+FROM(?:\s+ONLY)?)\s+(?:billing\.)?subscriptions\b`)
)

func runSubWrite(pass *analysis.Pass) (any, error) {
	if strings.HasSuffix(pass.Pkg.Path(), ".test") {
		return nil, nil
	}
	if pass.Pkg.Path() == repo+"/internal/db/gen" {
		exportGenSubWriteFacts(pass)
		return nil, nil
	}
	if under(pass, "internal/db/gen", "critical", "tools") {
		return nil, nil
	}
	if under(pass, "internal/subscriptionlog") {
		checkSubscriptionLogDerivedWrites(pass)
		return nil, nil
	}
	for _, f := range pass.Files {
		if isTest(pass, f) {
			continue
		}
		ast.Inspect(f, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.ImportSpec:
				return false
			case *ast.Ident:
				if fn, ok := pass.TypesInfo.Uses[n].(*types.Func); ok {
					var fact writesSubscriptions
					if pass.ImportObjectFact(fn, &fact) {
						pass.Reportf(n.Pos(), "writes billing.subscriptions via gen.%s: route all subscription mutations through internal/subscriptionlog", fn.Name())
					}
				}
			case *ast.BasicLit:
				if n.Kind == token.STRING {
					if s, err := strconv.Unquote(n.Value); err == nil && rawSubWriteSQL.MatchString(stripSQLComments(s)) {
						pass.Reportf(n.Pos(), "raw SQL write to billing.subscriptions: route all subscription mutations through internal/subscriptionlog")
					}
				}
			}
			return true
		})
	}
	return nil, nil
}

func checkSubscriptionLogDerivedWrites(pass *analysis.Pass) {
	for _, f := range pass.Files {
		if isTest(pass, f) {
			continue
		}
		if filepath.Base(pass.Fset.Position(f.Pos()).Filename) == "reproject.go" {
			continue
		}
		ast.Inspect(f, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.ImportSpec:
				return false
			case *ast.Ident:
				if fn, ok := pass.TypesInfo.Uses[n].(*types.Func); ok {
					var fact writesSubscriptions
					if pass.ImportObjectFact(fn, &fact) &&
						fact.Kind == "update" &&
						len(fact.DerivedColumns) > 0 &&
						!phase3LegacyProviderDerivedQueries[fn.Name()] {
						pass.Reportf(n.Pos(), "updates derived billing.subscriptions columns (%s) via gen.%s outside internal/subscriptionlog/reproject.go: route derived writes through ReprojectInTx", strings.Join(fact.DerivedColumns, ", "), fn.Name())
					}
				}
			}
			return true
		})
	}
}

func exportGenSubWriteFacts(pass *analysis.Pass) {
	flaggedConsts := map[*types.Const]writesSubscriptions{}
	for _, f := range pass.Files {
		if isTest(pass, f) {
			continue
		}
		for _, decl := range f.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.CONST {
				continue
			}
			for _, spec := range gd.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				for _, name := range vs.Names {
					c, ok := pass.TypesInfo.Defs[name].(*types.Const)
					if !ok || c.Val() == nil || c.Val().Kind() != constant.String {
						continue
					}
					if fact, ok := parseGenSubWriteSQL(constant.StringVal(c.Val())); ok {
						flaggedConsts[c] = fact
					}
				}
			}
		}
	}
	if len(flaggedConsts) == 0 {
		return
	}
	for _, f := range pass.Files {
		if isTest(pass, f) {
			continue
		}
		for _, decl := range f.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok || fd.Recv == nil || fd.Body == nil {
				continue
			}
			fnObj, ok := pass.TypesInfo.Defs[fd.Name].(*types.Func)
			if !ok || !isQueriesMethod(fnObj) {
				continue
			}
			exported := false
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				if exported {
					return false
				}
				id, ok := n.(*ast.Ident)
				if !ok {
					return true
				}
				if c, ok := pass.TypesInfo.Uses[id].(*types.Const); ok {
					if fact, flagged := flaggedConsts[c]; flagged {
						cp := fact
						pass.ExportObjectFact(fnObj, &cp)
						exported = true
						return false
					}
				}
				return true
			})
		}
	}
}

func stripSQLComments(sql string) string {
	sql = sqlBlockComment.ReplaceAllString(sql, " ")
	sql = sqlLineComment.ReplaceAllString(sql, " ")
	return sql
}

func parseGenSubWriteSQL(raw string) (writesSubscriptions, bool) {
	sql := stripSQLComments(raw)
	switch {
	case genSubUpdateSQL.MatchString(sql):
		return writesSubscriptions{
			Kind:           "update",
			DerivedColumns: parseUpdateDerivedColumns(sql),
		}, true
	case genSubInsertSQL.MatchString(sql):
		return writesSubscriptions{Kind: "insert"}, true
	case genSubDeleteSQL.MatchString(sql):
		return writesSubscriptions{Kind: "delete"}, true
	default:
		return writesSubscriptions{}, false
	}
}

func parseUpdateDerivedColumns(sql string) []string {
	matches := genSubUpdateSQL.FindAllStringIndex(sql, -1)
	if len(matches) == 0 {
		return nil
	}
	seen := map[string]bool{}
	for _, m := range matches {
		rest := sql[m[1]:]
		setBody, ok := advanceToSetClause(rest)
		if !ok {
			continue
		}
		for _, assign := range splitSetAssignments(setBody) {
			for _, col := range extractAssignmentColumns(assign) {
				if isDerivedSubscriptionColumn(col) {
					seen[col] = true
				}
			}
		}
	}
	if len(seen) == 0 {
		return nil
	}
	cols := make([]string, 0, len(seen))
	for col := range seen {
		cols = append(cols, col)
	}
	slices.Sort(cols)
	return cols
}

func advanceToSetClause(rest string) (string, bool) {
	tok, idx := nextSQLIdent(rest, 0)
	if tok == "" {
		return "", false
	}
	if strings.EqualFold(tok, "SET") {
		return rest[idx:], true
	}
	if strings.EqualFold(tok, "AS") {
		alias, nextIdx := nextSQLIdent(rest, idx)
		if alias == "" {
			return "", false
		}
		tok, idx = nextSQLIdent(rest, nextIdx)
	} else {
		// Bare table alias (e.g. UPDATE billing.subscriptions s SET ...)
		tok, idx = nextSQLIdent(rest, idx)
	}
	if strings.EqualFold(tok, "SET") {
		return rest[idx:], true
	}
	return "", false
}

func nextSQLIdent(s string, start int) (string, int) {
	i := start
	for i < len(s) && isSQLSpace(s[i]) {
		i++
	}
	if i >= len(s) {
		return "", i
	}
	if s[i] == '"' {
		j := i + 1
		for j < len(s) {
			if s[j] == '"' {
				if j+1 < len(s) && s[j+1] == '"' {
					j += 2
					continue
				}
				return s[i+1 : j], j + 1
			}
			j++
		}
		return "", len(s)
	}
	if !isSQLIdentStart(s[i]) {
		return "", i
	}
	j := i + 1
	for j < len(s) && isSQLIdentChar(s[j]) {
		j++
	}
	return s[i:j], j
}

func splitSetAssignments(s string) []string {
	var parts []string
	start := 0
	parenDepth := 0
	caseDepth := 0
	inSingle := false
	inDouble := false

	for i := 0; i < len(s); i++ {
		ch := s[i]
		if inSingle {
			if ch == '\'' {
				if i+1 < len(s) && s[i+1] == '\'' {
					i++
					continue
				}
				inSingle = false
			}
			continue
		}
		if inDouble {
			if ch == '"' {
				if i+1 < len(s) && s[i+1] == '"' {
					i++
					continue
				}
				inDouble = false
			}
			continue
		}
		switch ch {
		case '\'':
			inSingle = true
		case '"':
			inDouble = true
		case '(':
			parenDepth++
		case ')':
			if parenDepth == 0 {
				if part := strings.TrimSpace(s[start:i]); part != "" {
					parts = append(parts, part)
				}
				return parts
			}
			parenDepth--
		case ';':
			if parenDepth == 0 {
				if part := strings.TrimSpace(s[start:i]); part != "" {
					parts = append(parts, part)
				}
				return parts
			}
		case ',':
			if parenDepth == 0 && caseDepth == 0 {
				if part := strings.TrimSpace(s[start:i]); part != "" {
					parts = append(parts, part)
				}
				start = i + 1
			}
		default:
			if parenDepth == 0 && isSQLIdentStart(ch) && (i == 0 || !isSQLIdentChar(s[i-1])) {
				j := i + 1
				for j < len(s) && isSQLIdentChar(s[j]) {
					j++
				}
				word := s[i:j]
				switch {
				case strings.EqualFold(word, "CASE"):
					caseDepth++
				case strings.EqualFold(word, "END"):
					if caseDepth > 0 {
						caseDepth--
					}
				case caseDepth == 0 && (strings.EqualFold(word, "FROM") || strings.EqualFold(word, "WHERE") || strings.EqualFold(word, "RETURNING")):
					if part := strings.TrimSpace(s[start:i]); part != "" {
						parts = append(parts, part)
					}
					return parts
				}
				i = j - 1
			}
		}
	}
	if part := strings.TrimSpace(s[start:]); part != "" {
		parts = append(parts, part)
	}
	return parts
}

func extractAssignmentColumns(assign string) []string {
	parenDepth := 0
	inSingle := false
	inDouble := false
	eqIdx := -1
	for i := 0; i < len(assign); i++ {
		ch := assign[i]
		if inSingle {
			if ch == '\'' {
				if i+1 < len(assign) && assign[i+1] == '\'' {
					i++
					continue
				}
				inSingle = false
			}
			continue
		}
		if inDouble {
			if ch == '"' {
				if i+1 < len(assign) && assign[i+1] == '"' {
					i++
					continue
				}
				inDouble = false
			}
			continue
		}
		switch ch {
		case '\'':
			inSingle = true
		case '"':
			inDouble = true
		case '(':
			parenDepth++
		case ')':
			if parenDepth > 0 {
				parenDepth--
			}
		case '=':
			if parenDepth == 0 {
				eqIdx = i
			}
		}
		if eqIdx >= 0 {
			break
		}
	}
	if eqIdx <= 0 {
		return nil
	}
	lhs := strings.TrimSpace(assign[:eqIdx])
	if strings.HasPrefix(lhs, "(") && strings.HasSuffix(lhs, ")") {
		inner := lhs[1 : len(lhs)-1]
		rawCols := strings.Split(inner, ",")
		out := make([]string, 0, len(rawCols))
		for _, c := range rawCols {
			if name := cleanSQLColName(c); name != "" {
				out = append(out, name)
			}
		}
		return out
	}
	if name := cleanSQLColName(lhs); name != "" {
		return []string{name}
	}
	return nil
}

func cleanSQLColName(s string) string {
	s = strings.TrimSpace(s)
	if dot := strings.LastIndex(s, "."); dot >= 0 {
		s = strings.TrimSpace(s[dot+1:])
	}
	s = strings.Trim(s, `"`)
	return strings.ToLower(strings.TrimSpace(s))
}

func isDerivedSubscriptionColumn(col string) bool {
	switch col {
	case "status",
		"current_period_starts_at",
		"current_period_ends_at",
		"cancel_at_period_end",
		"canceled_at",
		"ended_at",
		"end_reason",
		"deletion_scheduled_at",
		"collection_policy":
		return true
	default:
		return strings.HasPrefix(col, "pending_")
	}
}

func isSQLSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r'
}

func isSQLIdentStart(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || b == '_'
}

func isSQLIdentChar(b byte) bool {
	return isSQLIdentStart(b) || (b >= '0' && b <= '9') || b == '$'
}

func isQueriesMethod(fn *types.Func) bool {
	recv := fn.Signature().Recv()
	if recv == nil {
		return false
	}
	t := recv.Type()
	if ptr, ok := t.(*types.Pointer); ok {
		t = ptr.Elem()
	}
	named, ok := t.(*types.Named)
	return ok && named.Obj().Name() == "Queries"
}
