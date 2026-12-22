// query_scope.go — keeps a project's panel query inside that project.
//
// The host lets a plugin read every core table, so the scoping is done here
// and does not depend on how the author wrote the query: each table a panel
// may read is redefined as a CTE holding only the current project's rows, and
// a query may name nothing else. Anything this file cannot account for is
// rejected.
package main

import (
	"regexp"
	"sort"
	"strings"
)

// scopedTables are the tables a project-scoped panel can read, each limited
// to the project bound as $1.
var scopedTables = map[string]string{
	"projects":        "SELECT * FROM public.projects WHERE id = $1",
	"tasks":           "SELECT * FROM public.tasks WHERE project_id = $1",
	"task_statuses":   "SELECT * FROM public.task_statuses WHERE project_id = $1",
	"task_types":      "SELECT * FROM public.task_types WHERE project_id = $1",
	"sprints":         "SELECT * FROM public.sprints WHERE project_id = $1",
	"project_members": "SELECT * FROM public.project_members WHERE project_id = $1",
	"task_assignees": "SELECT a.* FROM public.task_assignees a " +
		"JOIN public.tasks t ON t.id = a.task_id WHERE t.project_id = $1",
	"accounts": "SELECT id, kind, name, created_at, deleted_at FROM public.accounts " +
		"WHERE id IN (SELECT account_id FROM public.project_members WHERE project_id = $1)",
}

func wordSet(words string) map[string]bool {
	set := map[string]bool{}
	for _, w := range strings.Fields(words) {
		set[w] = true
	}
	return set
}

var (
	// tableFunctions may stand where a table does.
	tableFunctions = wordSet("generate_series unnest")

	allowedFunctions = wordSet(`
		count sum avg min max coalesce nullif greatest least
		round floor ceil ceiling abs mod trunc power sqrt
		to_char to_date to_timestamp to_number date_trunc date_part extract age
		now make_date make_interval
		lower upper initcap length char_length substring substr trim ltrim rtrim btrim
		replace concat concat_ws left right split_part position strpos lpad rpad overlay
		string_agg array_agg array_length unnest cardinality generate_series
		row_number rank dense_rank percent_rank cume_dist ntile lag lead first_value last_value
		percentile_cont percentile_disc mode bool_and bool_or every stddev variance
		cast numeric decimal varchar char float timestamp timestamptz time interval`)

	// keywordsBeforeParen precede a "(" without being a function call.
	keywordsBeforeParen = wordSet(`
		select from join lateral where on using and or not in exists any all some
		as when then else case having by over filter group is like ilike between
		distinct limit offset array row`)

	// These end a FROM list. All are reserved words, so none can be an alias.
	clauseKeywords = wordSet("select where group order having limit window offset fetch")

	// In these, FROM separates arguments instead of naming a table.
	fromArgumentFunctions = wordSet("extract substring trim overlay")
)

var sqlTokenRe = regexp.MustCompile(
	`^(?:(?P<space>[ \t\r\n\f]+)` +
		`|(?P<word>[A-Za-z_][A-Za-z0-9_]*)` +
		`|(?P<quoted>"(?:[^"]|"")*")` +
		`|(?P<str>'(?:[^']|'')*')` +
		`|(?P<num>[0-9]+(?:\.[0-9]*)?(?:[eE][+-]?[0-9]+)?)` +
		`|(?P<param>\$1)` +
		"|(?P<punct>[-+*/<>=~!@#%^&|`?(),.\\[\\]:{}]))")

type sqlToken struct{ kind, text string }

// lexPanelQuery splits query into tokens, refusing whatever PostgreSQL might
// read differently from this lexer: comments, backslash escapes, dollar
// quoting, Unicode escapes and non-ASCII text outside quotes.
func lexPanelQuery(query string) ([]sqlToken, error) {
	if strings.Contains(query, `\`) {
		return nil, invalidQuery("backslashes are not allowed in panel queries")
	}
	var tokens []sqlToken
	for rest := query; rest != ""; {
		if strings.HasPrefix(rest, "--") || strings.HasPrefix(rest, "/*") {
			return nil, invalidQuery("comments are not allowed in panel queries")
		}
		m := sqlTokenRe.FindStringSubmatch(rest)
		if m == nil {
			return nil, invalidQuery("unsupported or unterminated text in the query near %q", firstRunes(rest, 12))
		}
		rest = rest[len(m[0]):]
		for i, kind := range sqlTokenRe.SubexpNames() {
			if i == 0 || m[i] == "" || kind == "space" {
				continue
			}
			text := m[i]
			switch kind {
			case "word":
				text = strings.ToLower(text)
			case "quoted":
				text = text[1 : len(text)-1]
			}
			if kind == "punct" && text == "&" && len(tokens) > 0 && tokens[len(tokens)-1] == (sqlToken{"word", "u"}) {
				return nil, invalidQuery("Unicode escapes are not allowed in panel queries")
			}
			tokens = append(tokens, sqlToken{kind, text})
		}
	}
	return tokens, nil
}

func firstRunes(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		r = r[:n]
	}
	return string(r)
}

// checkScopedReferences verifies that every table the query reads is one of
// scopedTables and every function it calls is on the allow list.
func checkScopedReferences(query string) error {
	tokens, err := lexPanelQuery(query)
	if err != nil {
		return err
	}
	at := func(i int) sqlToken {
		if i < 0 || i >= len(tokens) {
			return sqlToken{}
		}
		return tokens[i]
	}
	is := func(i int, text string) bool {
		t := at(i)
		return (t.kind == "word" || t.kind == "punct") && t.text == text
	}

	// One frame per open parenthesis or bracket, plus the query itself.
	type frame struct {
		function string
		inFrom   bool
	}
	stack := []frame{{}}
	expectTable := false

	for i, t := range tokens {
		top := &stack[len(stack)-1]
		if expectTable {
			switch {
			case is(i, "lateral"):
				continue
			case is(i, "("):
				if !is(i+1, "select") {
					return invalidQuery("a parenthesis after FROM or JOIN must start a SELECT subquery")
				}
				expectTable = false
			case t.kind == "word" || t.kind == "quoted":
				expectTable = false
				if is(i+1, "(") {
					if t.kind != "word" || !tableFunctions[t.text] {
						return invalidQuery("function %q cannot be used as a table", t.text)
					}
					continue
				}
				if is(i+1, ".") {
					return invalidQuery("schema-qualified table names are not allowed")
				}
				if _, ok := scopedTables[t.text]; !ok {
					return invalidQuery("table %q is not available to project panels; use one of: %s", t.text, strings.Join(scopedTableNames(), ", "))
				}
				continue
			default:
				return invalidQuery("expected a table name after FROM or JOIN")
			}
		}

		switch {
		case is(i, "(") || is(i, "["):
			prev := at(i - 1)
			function := ""
			if is(i, "(") && prev.kind == "quoted" && !is(i-2, "as") {
				return invalidQuery("quoted function names are not allowed")
			}
			if is(i, "(") && prev.kind == "word" && !is(i-2, "as") {
				function = prev.text
				if is(i-2, ".") || (!keywordsBeforeParen[function] && !allowedFunctions[function]) {
					return invalidQuery("function %q is not allowed in project panels", function)
				}
			}
			stack = append(stack, frame{function: function})
		case is(i, ")") || is(i, "]"):
			if len(stack) == 1 {
				return invalidQuery("unbalanced parentheses")
			}
			stack = stack[:len(stack)-1]
		case is(i, "from"):
			// IS [NOT] DISTINCT FROM compares two values.
			distinct := is(i-1, "distinct") && (is(i-2, "is") || is(i-2, "not")) && !is(i-3, ".")
			if !distinct && !fromArgumentFunctions[top.function] {
				top.inFrom, expectTable = true, true
			}
		case is(i, "join"):
			top.inFrom, expectTable = true, true
		case is(i, ",") && top.inFrom:
			expectTable = true
		case t.kind == "word" && clauseKeywords[t.text] && !is(i-1, "."):
			// After a dot it is a column name, not the start of a clause.
			top.inFrom = false
		}
	}
	if expectTable || len(stack) != 1 {
		return invalidQuery("the query is incomplete")
	}
	return nil
}

func scopedTableNames() []string {
	names := make([]string, 0, len(scopedTables))
	for name := range scopedTables {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// scopeToProject wraps a checked query so that each table name in it resolves
// to the current project's rows. It starts with SELECT because the host does
// not accept a statement starting with WITH.
func scopeToProject(query string) string {
	ctes := make([]string, 0, len(scopedTables))
	for _, name := range scopedTableNames() {
		ctes = append(ctes, name+" AS ("+scopedTables[name]+")")
	}
	return "SELECT * FROM (WITH " + strings.Join(ctes, ", ") +
		" SELECT * FROM (" + query + ") AS panel_query) AS panel LIMIT 500"
}
