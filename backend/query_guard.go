// query_guard.go — safety layer for user-authored panel queries.
//
// Chosen safety model (raw SQL, backend-enforced guardrails — the middle
// ground between a fully structured query builder and unrestricted raw
// SQL): the host's Postgres is a single shared, multi-tenant database, so
// an unrestricted SQL textbox (real Grafana's model) would let one
// project's dashboard author read another project's task titles or
// documents. Rather than ban raw SQL outright (which caps flexibility to
// whatever a structured builder can express), every submitted query is
// validated by validateQuery below before it ever reaches p.db.Query:
//
//  1. Exactly one statement, and it must be a SELECT/WITH (no INSERT,
//     UPDATE, DELETE, DROP, ALTER, CREATE, GRANT, TRUNCATE, COPY, CALL,
//     EXPLAIN, VACUUM, or a trailing second statement after a semicolon).
//  2. No use of information_schema/pg_catalog/pg_* introspection
//     functions, dblink, lo_*, or COPY — closes the standard sandbox-escape
//     tricks for a restricted SQL surface.
//  3. Project-scoped queries (project + integration dashboard scopes) can
//     only read the current project's rows: see query_scope.go. The
//     `{{project_id}}` placeholder is still replaced with the project's id,
//     but the scoping does not depend on the author using it.
//  4. The result is bounded to 500 rows.
//
// This is a pattern-based guard, not a full SQL parser. It is deliberately
// conservative: anything it can't confidently classify as safe is rejected.
package main

import (
	"fmt"
	"regexp"
	"strings"
)

// forbiddenKeywords are rejected anywhere in the query (case-insensitive,
// word-bounded) — mutating statements, introspection, known
// sandbox-escape surfaces, and compound-SELECT operators. The latter close
// a real bypass: none of the placeholder/OR checks below understand
// multiple SELECTs contributing rows to one result, so
// "... WHERE project_id={{project_id}} UNION SELECT ... FROM tasks" (no
// filter on the second branch) satisfied every other check and returned
// every project's rows.
var forbiddenKeywords = []string{
	"insert", "update", "delete", "drop", "alter", "create", "grant",
	"revoke", "truncate", "copy", "call", "execute", "explain", "vacuum",
	"analyze", "reindex", "lock", "listen", "notify", "do",
	"pg_sleep", "pg_read_file", "pg_read_binary_file", "pg_ls_dir",
	"dblink", "lo_import", "lo_export", "information_schema", "pg_catalog",
	"pg_shadow", "pg_authid", "current_setting", "set_config",
	"union", "intersect", "except", "table",
}

var identWordRe = regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_]*`)
var fromJoinTableRe = regexp.MustCompile(`(?i)\b(?:from|join)\s+"?([A-Za-z_][A-Za-z0-9_]*)"?`)
var limitRe = regexp.MustCompile(`(?i)\blimit\s+\d+`)
var placeholderToken = "{{project_id}}"

// queryValidationError is returned to the caller verbatim (400 response),
// so messages are written to be actionable for whoever is authoring the
// panel query.
type queryValidationError struct {
	msg string
}

func (e *queryValidationError) Error() string { return e.msg }

func invalidQuery(format string, args ...any) error {
	return &queryValidationError{msg: fmt.Sprintf(format, args...)}
}

// validateQuery checks a raw panel query string against the safety model
// described above. requireProjectScope is true for 'project' and
// 'integration' scope panels (false for 'admin' scope, which is
// intentionally cross-project). Returns the rewritten, execution-ready SQL
// (placeholder substituted, scoped and limited) or an error
// explaining exactly what's disallowed.
func validateQuery(raw string, requireProjectScope bool) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", invalidQuery("query must not be empty")
	}

	// Reject multiple statements: at most one trailing semicolon is
	// allowed, and nothing may follow it but whitespace.
	if idx := strings.Index(trimmed, ";"); idx != -1 {
		rest := strings.TrimSpace(trimmed[idx+1:])
		if rest != "" {
			return "", invalidQuery("only a single SELECT statement is allowed (found content after ';')")
		}
		trimmed = strings.TrimSpace(trimmed[:idx])
	}

	lower := strings.ToLower(trimmed)
	if !strings.HasPrefix(lower, "select") && !strings.HasPrefix(lower, "with") {
		return "", invalidQuery("query must start with SELECT (or WITH ... SELECT)")
	}

	for _, word := range identWordRe.FindAllString(lower, -1) {
		for _, bad := range forbiddenKeywords {
			if word == bad {
				return "", invalidQuery("keyword %q is not allowed in panel queries", bad)
			}
		}
	}

	if !fromJoinTableRe.MatchString(trimmed) {
		return "", invalidQuery("query must reference at least one FROM/JOIN table")
	}

	if requireProjectScope {
		if strings.Contains(trimmed, "$") {
			return "", invalidQuery("do not use $ parameters — use the %s placeholder instead", placeholderToken)
		}
		if !strings.HasPrefix(lower, "select") {
			return "", invalidQuery("project panel queries must start with SELECT")
		}
		trimmed = strings.ReplaceAll(trimmed, placeholderToken, "$1")
		if err := checkScopedReferences(trimmed); err != nil {
			return "", err
		}
		return scopeToProject(trimmed), nil
	}

	if strings.Contains(trimmed, placeholderToken) {
		return "", invalidQuery("the %s placeholder is only valid for project/integration-scoped panels, not admin-scope panels", placeholderToken)
	}
	if !limitRe.MatchString(trimmed) {
		trimmed = trimmed + " LIMIT 500"
	}

	return trimmed, nil
}
