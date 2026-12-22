package main

import (
	"strings"
	"testing"
)

// However the query is written, every project table it names must resolve to
// the scoped CTE. These are shapes that used to read other projects' rows.
func TestValidateQuery_ScopesEveryTable(t *testing.T) {
	for _, query := range []string{
		"SELECT id FROM tasks",
		"SELECT other.title FROM tasks t, tasks other WHERE t.project_id = {{project_id}}",
		"SELECT other.title FROM tasks t CROSS JOIN tasks other WHERE t.project_id = {{project_id}}",
		"SELECT title FROM tasks WHERE project_id = {{project_id}} OR 1=1",
		"SELECT (SELECT max(title) FROM tasks) FROM sprints WHERE project_id = {{project_id}}",
		`SELECT name FROM "accounts"`,
	} {
		safe, err := validateQuery(query, true)
		if err != nil {
			t.Fatalf("%q: unexpected error: %v", query, err)
		}
		for name, definition := range scopedTables {
			if !strings.Contains(safe, name+" AS ("+definition+")") {
				t.Fatalf("%q: %s is not scoped in %q", query, name, safe)
			}
		}
		if !strings.HasPrefix(safe, "SELECT ") || !strings.HasSuffix(safe, "LIMIT 500") {
			t.Fatalf("%q: not wrapped: %q", query, safe)
		}
	}
}

func TestScopedTables_AreAllLimitedToTheProject(t *testing.T) {
	for name, definition := range scopedTables {
		if !strings.Contains(definition, "$1") {
			t.Errorf("%s is not filtered by the project", name)
		}
	}
}

func TestValidateQuery_RejectsReadsItCannotScope(t *testing.T) {
	for _, query := range []string{
		// other tables
		"SELECT * FROM users",
		"SELECT * FROM public.tasks",
		`SELECT * FROM "public"."tasks"`,
		"SELECT * FROM public . tasks",
		`SELECT * FROM "Tasks"`,
		"SELECT * FROM tasks, documents",
		"SELECT * FROM tasks t JOIN documents d ON true",
		"SELECT * FROM tasks t JOIN sprints s ON s.id = t.sprint_id, documents",
		"SELECT * FROM tasks WHERE id IN (SELECT task_id FROM task_activities)",
		"SELECT * FROM ONLY documents",
		"SELECT * FROM (documents)",
		"SELECT * FROM (tasks CROSS JOIN documents)",
		"SELECT * FROM LATERAL documents",
		"SELECT 1 FROM tasks WHERE EXISTS (TABLE documents)",
		"SELECT 1from documents",
		// a column named like a clause or an operator must not hide a table
		`SELECT 1 FROM (SELECT 1 AS "where") s JOIN tasks t ON s.where = 1, documents`,
		`SELECT s.distinct FROM documents`,
		// text PostgreSQL could read differently
		"SELECT 1 FROM tasks -- , documents",
		"SELECT 1 FROM tasks /* x */",
		`SELECT E'\'' FROM documents`,
		"SELECT $$'$$ FROM documents",
		`SELECT U&"d\0061ta" FROM tasks`,
		"SELECT 'unterminated FROM tasks",
		// functions that could read on their own
		"SELECT query_to_xml('select * from documents', true, true, '') FROM tasks",
		"SELECT public.count(1) FROM tasks",
		`SELECT "count"(1) FROM tasks`,
		"SELECT * FROM file_ensure_project_folders({{project_id}})",
		// other statements' shapes
		"WITH documents AS (SELECT * FROM documents) SELECT * FROM documents",
		"SELECT * FROM tasks) AS panel_query) AS x, documents, (SELECT 1 FROM (SELECT 1",
		"SELECT * FROM",
	} {
		if safe, err := validateQuery(query, true); err == nil {
			t.Errorf("%q: expected an error, got %q", query, safe)
		}
	}
}

func TestValidateQuery_AllowsOrdinaryPanelQueries(t *testing.T) {
	for _, query := range []string{
		"SELECT title FROM tasks WHERE project_id = {{project_id}} AND (story_points > 3 OR due_date < CURRENT_DATE)",
		"SELECT extract(epoch FROM created_at), trim(BOTH ' ' FROM title), substring(title FROM 1 FOR 3) FROM tasks",
		"SELECT 1 FROM tasks WHERE sprint_id IS DISTINCT FROM parent_task_id",
		"SELECT d.day FROM generate_series(1, 3) AS d(day)",
		"SELECT title, count(*) FILTER (WHERE deleted_at IS NULL) OVER (PARTITION BY status_id ORDER BY created_at) FROM tasks",
		"SELECT s.name, x.n FROM sprints s LEFT JOIN LATERAL (SELECT count(*)::numeric(10,2) AS n FROM tasks t WHERE t.sprint_id = s.id) x ON true",
		"SELECT name FROM projects WHERE id = {{project_id}}",
	} {
		if _, err := validateQuery(query, true); err != nil {
			t.Errorf("%q: unexpected error: %v", query, err)
		}
	}
}

func TestValidateQuery_LeavesAdminQueriesUnscoped(t *testing.T) {
	safe, err := validateQuery("SELECT id FROM documents -- instance-wide", false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if strings.Contains(safe, "WITH ") {
		t.Fatalf("admin queries are not scoped, got %q", safe)
	}
}
