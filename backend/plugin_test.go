// plugin_test.go — unit tests for the customizable panel-based dashboard
// builder across the project/admin/integration scopes.
package main

import (
	"encoding/json"
	"strings"
	"testing"

	plugin "github.com/Paca-AI/plugin-sdk-go"
	"github.com/Paca-AI/plugin-sdk-go/plugintest"
)

// ── Helpers ───────────────────────────────────────────────────────────────────

const testProjectID = "project-1"

func setupPlugin(t *testing.T) *plugintest.Context {
	t.Helper()
	tc := plugintest.NewContext(t)
	// Default test caller has full dashboard access; tests for the
	// permission gate itself (TestLoadView_RequiresDashboardView etc.)
	// explicitly revoke these to exercise the denied path.
	tc.Permissions.Grant("dashboard:view")
	tc.Permissions.Grant("dashboard:manage")

	tc.DB.SeedRows("dashboard_views",
		[]string{"id", "project_id", "scope", "host_view_id", "name", "created_by", "created_at", "updated_at"},
		nil)
	tc.DB.SeedRows("dashboard_panels",
		[]string{"id", "dashboard_view_id", "type", "title", "query", "chart_type", "content", "viz_config", "pos_x", "pos_y", "width", "height", "created_by", "created_at", "updated_at"},
		nil)
	// Seed a couple of whitelisted tables so guarded-query tests have
	// something real to select from.
	tc.DB.SeedRows("tasks", []string{"id", "project_id", "title"}, [][]any{
		{"task-1", testProjectID, "First task"},
		{"task-2", testProjectID, "Second task"},
		{"task-3", "other-project", "Someone else's task"},
	})

	var p dashboardPlugin
	if err := p.Init(tc.PluginContext()); err != nil {
		t.Fatal("Init failed:", err)
	}
	p.db = plugin.NewContextForTest(unscopingDB{tc.DB}, nil, nil, nil, nil, nil).DB()
	return tc
}

// unscopingDB runs a scoped panel query against the in-memory database, which
// cannot evaluate CTEs: it executes the author's query alone. The scoping
// itself is covered by query_scope_test.go and by the e2e specs on Postgres.
type unscopingDB struct{ *plugintest.InMemoryDB }

func (d unscopingDB) Query(query string, params []any) (*plugin.DBQueryResult, error) {
	if _, inner, ok := strings.Cut(query, " SELECT * FROM ("); ok && strings.HasPrefix(query, "SELECT * FROM (WITH ") {
		query = strings.TrimSuffix(inner, ") AS panel_query) AS panel LIMIT 500")
	}
	return d.InMemoryDB.Query(query, params)
}

func callerReq() plugintest.Request {
	return plugintest.Request{
		Caller: plugin.CallerIdentity{
			ProjectID:  testProjectID,
			CallerID:   "member-1",
			CallerRole: "PROJECT_MEMBER",
		},
		PathParams: map[string]string{},
	}
}

// adminReq mirrors what the host actually sends for scope="global" routes:
// CallerID is always "" because the host only resolves a project_member (and
// thus a CallerID) for routes whose manifest declares scope="project" — see
// projectMemberParam in the API's plugin_handler.go. Admin routes have no
// :projectId to resolve against, so this must stay "" here rather than a
// fake id, or tests won't exercise the same empty-CallerID path production
// hits on every admin-view/admin-panel request.
func adminReq() plugintest.Request {
	return plugintest.Request{
		Caller: plugin.CallerIdentity{
			ProjectID:  "",
			CallerID:   "",
			CallerRole: "INSTANCE_ADMIN",
		},
		PathParams: map[string]string{},
	}
}

func withPathParams(req plugintest.Request, params map[string]string) plugintest.Request {
	m := make(map[string]string, len(req.PathParams)+len(params))
	for k, v := range req.PathParams {
		m[k] = v
	}
	for k, v := range params {
		m[k] = v
	}
	req.PathParams = m
	return req
}

func decodeData[T any](t *testing.T, res *plugin.Response) T {
	t.Helper()
	var env struct {
		Data T `json:"data"`
	}
	if err := json.Unmarshal(res.Body, &env); err != nil {
		t.Fatalf("failed to decode response body %s: %v", res.BodyString(), err)
	}
	return env.Data
}

// ── Project-scope singleton dashboard ────────────────────────────────────────

func TestGetOrCreateProjectView_CreatesOnFirstVisit(t *testing.T) {
	tc := setupPlugin(t)

	res := tc.Call("GET", "/dashboard/view", callerReq())
	if res.StatusCode != 200 {
		t.Fatalf("expected 200, got %d: %s", res.StatusCode, res.BodyString())
	}
	view := decodeData[dashboardView](t, res)
	if view.Scope != "project" {
		t.Fatalf("expected scope=project, got %q", view.Scope)
	}
	if view.ProjectID == nil || *view.ProjectID != testProjectID {
		t.Fatalf("expected project_id=%s, got %+v", testProjectID, view.ProjectID)
	}
	if len(view.Panels) != 0 {
		t.Fatalf("expected no panels on a fresh dashboard, got %+v", view.Panels)
	}
}

func TestGetOrCreateProjectView_IsIdempotent(t *testing.T) {
	tc := setupPlugin(t)

	first := decodeData[dashboardView](t, tc.Call("GET", "/dashboard/view", callerReq()))
	second := decodeData[dashboardView](t, tc.Call("GET", "/dashboard/view", callerReq()))

	if first.ID != second.ID {
		t.Fatalf("expected the same singleton dashboard id across calls, got %s vs %s", first.ID, second.ID)
	}
}

// ── Admin-scope singleton dashboard ──────────────────────────────────────────

func TestGetOrCreateAdminView_HasNoProjectID(t *testing.T) {
	tc := setupPlugin(t)

	res := tc.Call("GET", "/dashboard/admin-view", adminReq())
	if res.StatusCode != 200 {
		t.Fatalf("expected 200, got %d: %s", res.StatusCode, res.BodyString())
	}
	view := decodeData[dashboardView](t, res)
	if view.Scope != "admin" {
		t.Fatalf("expected scope=admin, got %q", view.Scope)
	}
	if view.ProjectID != nil {
		t.Fatalf("expected nil project_id for admin dashboard, got %+v", view.ProjectID)
	}
}

// TestGetOrCreateAdminView_EmptyCallerIDStoresNullCreatedBy guards against a
// regression where an empty req.Caller.CallerID (always the case for this
// route — see adminReq) was passed straight through as the created_by UUID
// param instead of being converted to NULL, which fails against real
// Postgres with "invalid input syntax for type uuid: \"\"" (SQLSTATE 22P02)
// even though plugintest's InMemoryDB doesn't type-check columns and so
// can't catch that failure mode itself.
func TestGetOrCreateAdminView_EmptyCallerIDStoresNullCreatedBy(t *testing.T) {
	tc := setupPlugin(t)

	res := tc.Call("GET", "/dashboard/admin-view", adminReq())
	if res.StatusCode != 200 {
		t.Fatalf("expected 200, got %d: %s", res.StatusCode, res.BodyString())
	}

	rows := tc.DB.AllRows("dashboard_views")
	if len(rows) != 1 {
		t.Fatalf("expected exactly 1 dashboard_views row, got %d", len(rows))
	}
	// Columns seeded as: id, project_id, scope, host_view_id, name, created_by, created_at, updated_at.
	createdBy := rows[0][5]
	if createdBy != nil {
		t.Fatalf("expected created_by to be stored as NULL for an empty CallerID, got %#v", createdBy)
	}
}

// ── Integration scope: one singleton dashboard per host view ────────────────

const testHostViewID = "host-view-1"

func TestGetOrCreateIntegrationView_CreatesOnFirstVisit(t *testing.T) {
	tc := setupPlugin(t)

	res := tc.Call("GET", "/dashboard/view/:hostViewId",
		withPathParams(callerReq(), map[string]string{"hostViewId": testHostViewID}))
	if res.StatusCode != 200 {
		t.Fatalf("expected 200, got %d: %s", res.StatusCode, res.BodyString())
	}
	view := decodeData[dashboardView](t, res)
	if view.Scope != "integration" {
		t.Fatalf("expected scope=integration, got %q", view.Scope)
	}
	if view.HostViewID == nil || *view.HostViewID != testHostViewID {
		t.Fatalf("expected host_view_id=%s, got %+v", testHostViewID, view.HostViewID)
	}
	if view.ProjectID == nil || *view.ProjectID != testProjectID {
		t.Fatalf("expected project_id=%s, got %+v", testProjectID, view.ProjectID)
	}
	if len(view.Panels) != 0 {
		t.Fatalf("expected no panels on a fresh dashboard, got %+v", view.Panels)
	}
}

func TestGetOrCreateIntegrationView_IsIdempotentPerHostView(t *testing.T) {
	tc := setupPlugin(t)

	first := decodeData[dashboardView](t, tc.Call("GET", "/dashboard/view/:hostViewId",
		withPathParams(callerReq(), map[string]string{"hostViewId": testHostViewID})))
	second := decodeData[dashboardView](t, tc.Call("GET", "/dashboard/view/:hostViewId",
		withPathParams(callerReq(), map[string]string{"hostViewId": testHostViewID})))

	if first.ID != second.ID {
		t.Fatalf("expected the same singleton dashboard id for the same host view, got %s vs %s", first.ID, second.ID)
	}
}

func TestGetOrCreateIntegrationView_DifferentHostViewsGetDifferentDashboards(t *testing.T) {
	tc := setupPlugin(t)

	a := decodeData[dashboardView](t, tc.Call("GET", "/dashboard/view/:hostViewId",
		withPathParams(callerReq(), map[string]string{"hostViewId": "host-view-a"})))
	b := decodeData[dashboardView](t, tc.Call("GET", "/dashboard/view/:hostViewId",
		withPathParams(callerReq(), map[string]string{"hostViewId": "host-view-b"})))

	if a.ID == b.ID {
		t.Fatalf("expected distinct dashboards for distinct host views, both resolved to %s", a.ID)
	}
}

func TestGetOrCreateIntegrationView_MissingHostViewIdRejected(t *testing.T) {
	tc := setupPlugin(t)

	res := tc.Call("GET", "/dashboard/view/:hostViewId", callerReq())
	if res.StatusCode != 400 {
		t.Fatalf("expected 400, got %d: %s", res.StatusCode, res.BodyString())
	}
}

func TestGetView_UnknownID(t *testing.T) {
	tc := setupPlugin(t)

	res := tc.Call("GET", "/dashboard/views/:viewId",
		withPathParams(callerReq(), map[string]string{"viewId": "nonexistent"}))
	if res.StatusCode != 404 {
		t.Fatalf("expected 404, got %d", res.StatusCode)
	}
}

func TestGetView_CrossProjectRejected(t *testing.T) {
	tc := setupPlugin(t)

	created := decodeData[dashboardView](t, tc.Call("GET", "/dashboard/view/:hostViewId",
		withPathParams(callerReq(), map[string]string{"hostViewId": testHostViewID})))

	otherProjectReq := plugintest.Request{
		Caller: plugin.CallerIdentity{ProjectID: "project-2", CallerID: "member-2", CallerRole: "PROJECT_MEMBER"},
	}
	res := tc.Call("GET", "/dashboard/views/:viewId",
		withPathParams(otherProjectReq, map[string]string{"viewId": created.ID}))
	if res.StatusCode != 404 {
		t.Fatalf("expected 404 (view belongs to a different project), got %d: %s", res.StatusCode, res.BodyString())
	}
}

// ── Dashboard permission gate (dashboard:view / dashboard:manage) ───────────

func TestGetOrCreateProjectView_RequiresDashboardView(t *testing.T) {
	tc := setupPlugin(t)
	tc.Permissions.Revoke("dashboard:view")
	tc.Permissions.Revoke("dashboard:manage")

	res := tc.Call("GET", "/dashboard/view", callerReq())
	if res.StatusCode != 403 {
		t.Fatalf("expected 403 for a caller with neither dashboard:view nor dashboard:manage, got %d: %s", res.StatusCode, res.BodyString())
	}
}

func TestGetOrCreateProjectView_ManageAloneIsSufficientToView(t *testing.T) {
	tc := setupPlugin(t)
	tc.Permissions.Revoke("dashboard:view")
	// dashboard:manage stays granted (setupPlugin's default) — manage alone
	// must still be enough to load the view.

	res := tc.Call("GET", "/dashboard/view", callerReq())
	if res.StatusCode != 200 {
		t.Fatalf("expected 200 for a caller with only dashboard:manage, got %d: %s", res.StatusCode, res.BodyString())
	}
}

// TestGetOrCreateIntegrationView_RequiresDashboardView pins the current
// design: dashboard:view gates every dashboard surface uniformly, including
// integration-scope dashboards embedded in Backlog/Sprint/Timeline — not
// just the dedicated project-scope singleton page. Revoking dashboard:view
// from a role now hides the whole feature, embedded views included; there
// is no "always open" carve-out for the embedded surface.
func TestGetOrCreateIntegrationView_RequiresDashboardView(t *testing.T) {
	tc := setupPlugin(t)
	tc.Permissions.Revoke("dashboard:view")
	tc.Permissions.Revoke("dashboard:manage")

	res := tc.Call("GET", "/dashboard/view/:hostViewId",
		withPathParams(callerReq(), map[string]string{"hostViewId": testHostViewID}))
	if res.StatusCode != 403 {
		t.Fatalf("expected 403 for an integration-scope view without dashboard:view, got %d: %s", res.StatusCode, res.BodyString())
	}
}

func TestCreatePanel_RequiresDashboardManage(t *testing.T) {
	tc := setupPlugin(t)
	view := decodeData[dashboardView](t, tc.Call("GET", "/dashboard/view", callerReq()))
	tc.Permissions.Revoke("dashboard:manage") // dashboard:view stays granted

	res := tc.Call("POST", "/dashboard/views/:viewId/panels",
		withPathParams(callerReq(), map[string]string{"viewId": view.ID}).
			WithJSONBody(map[string]any{
				"type":    "text",
				"title":   "Notes",
				"content": "should be rejected before it's ever validated",
			}))
	if res.StatusCode != 403 {
		t.Fatalf("expected 403 for a caller with dashboard:view but not dashboard:manage, got %d: %s", res.StatusCode, res.BodyString())
	}
}

// ── Panel CRUD ────────────────────────────────────────────────────────────────

func TestCreateTextPanel(t *testing.T) {
	tc := setupPlugin(t)
	view := decodeData[dashboardView](t, tc.Call("GET", "/dashboard/view", callerReq()))

	res := tc.Call("POST", "/dashboard/views/:viewId/panels",
		withPathParams(callerReq(), map[string]string{"viewId": view.ID}).
			WithJSONBody(map[string]any{
				"type":    "text",
				"title":   "Notes",
				"content": "## Sprint notes\n\nEverything is on track.",
			}))
	if res.StatusCode != 201 {
		t.Fatalf("expected 201, got %d: %s", res.StatusCode, res.BodyString())
	}
	panel := decodeData[dashboardPanel](t, res)
	if panel.Type != "text" || panel.Content == nil || *panel.Content == "" {
		t.Fatalf("unexpected panel: %+v", panel)
	}
}

func TestCreatePanel_RejectsMissingChartType(t *testing.T) {
	tc := setupPlugin(t)
	view := decodeData[dashboardView](t, tc.Call("GET", "/dashboard/view", callerReq()))

	res := tc.Call("POST", "/dashboard/views/:viewId/panels",
		withPathParams(callerReq(), map[string]string{"viewId": view.ID}).
			WithJSONBody(map[string]any{
				"type":  "chart",
				"title": "Missing chart type",
				"query": "SELECT id FROM tasks WHERE project_id = {{project_id}}",
			}))
	if res.StatusCode != 400 {
		t.Fatalf("expected 400, got %d: %s", res.StatusCode, res.BodyString())
	}
}

func TestCreatePanel_RejectsUnguardedQuery(t *testing.T) {
	tc := setupPlugin(t)
	view := decodeData[dashboardView](t, tc.Call("GET", "/dashboard/view", callerReq()))

	res := tc.Call("POST", "/dashboard/views/:viewId/panels",
		withPathParams(callerReq(), map[string]string{"viewId": view.ID}).
			WithJSONBody(map[string]any{
				"type":  "table",
				"title": "Unscoped",
				"query": "SELECT id FROM workflows",
			}))
	if res.StatusCode != 400 {
		t.Fatalf("expected 400 (table not available to project panels), got %d: %s", res.StatusCode, res.BodyString())
	}
}

func TestCreateAndUpdatePanel_Layout(t *testing.T) {
	tc := setupPlugin(t)
	view := decodeData[dashboardView](t, tc.Call("GET", "/dashboard/view", callerReq()))

	created := decodeData[dashboardPanel](t, tc.Call("POST", "/dashboard/views/:viewId/panels",
		withPathParams(callerReq(), map[string]string{"viewId": view.ID}).
			WithJSONBody(map[string]any{
				"type":  "table",
				"title": "Task list",
				"query": "SELECT id, title FROM tasks WHERE project_id = {{project_id}}",
			})))

	layoutRes := tc.Call("PATCH", "/dashboard/views/:viewId/panels/layout",
		withPathParams(callerReq(), map[string]string{"viewId": view.ID}).
			WithJSONBody(map[string]any{
				"panels": []map[string]any{
					{"id": created.ID, "pos_x": 4, "pos_y": 8, "width": 6, "height": 5},
				},
			}))
	if layoutRes.StatusCode != 204 {
		t.Fatalf("expected 204, got %d: %s", layoutRes.StatusCode, layoutRes.BodyString())
	}

	reloaded := decodeData[dashboardView](t, tc.Call("GET", "/dashboard/views/:viewId",
		withPathParams(callerReq(), map[string]string{"viewId": view.ID})))
	if len(reloaded.Panels) != 1 || reloaded.Panels[0].PosX != 4 || reloaded.Panels[0].Width != 6 {
		t.Fatalf("expected updated layout to persist, got %+v", reloaded.Panels)
	}
}

func TestDeletePanel(t *testing.T) {
	tc := setupPlugin(t)
	view := decodeData[dashboardView](t, tc.Call("GET", "/dashboard/view", callerReq()))

	created := decodeData[dashboardPanel](t, tc.Call("POST", "/dashboard/views/:viewId/panels",
		withPathParams(callerReq(), map[string]string{"viewId": view.ID}).
			WithJSONBody(map[string]any{"type": "text", "title": "Temp", "content": "x"})))

	delRes := tc.Call("DELETE", "/dashboard/views/:viewId/panels/:panelId",
		withPathParams(callerReq(), map[string]string{"viewId": view.ID, "panelId": created.ID}))
	if delRes.StatusCode != 204 {
		t.Fatalf("expected 204, got %d: %s", delRes.StatusCode, delRes.BodyString())
	}
}

// ── Admin-scope panel CRUD ───────────────────────────────────────────────────
//
// Unlike the project-scope routes above, none of these carry a :viewId path
// segment (see resolveViewID in views.go) — the admin dashboard is a global
// singleton addressed by /dashboard/admin-view alone. These regression-test
// the fix for a bug where the handlers blindly read req.PathParam("viewId"),
// got "" back, and blew up downstream trying to use it as a UUID query param.

func TestCreateAdminPanel(t *testing.T) {
	tc := setupPlugin(t)

	res := tc.Call("POST", "/dashboard/admin-view/panels",
		adminReq().WithJSONBody(map[string]any{
			"type":    "text",
			"title":   "Notes",
			"content": "Instance-wide notes.",
		}))
	if res.StatusCode != 201 {
		t.Fatalf("expected 201, got %d: %s", res.StatusCode, res.BodyString())
	}
	panel := decodeData[dashboardPanel](t, res)
	if panel.Type != "text" || panel.Content == nil || *panel.Content == "" {
		t.Fatalf("unexpected panel: %+v", panel)
	}

	view := decodeData[dashboardView](t, tc.Call("GET", "/dashboard/admin-view", adminReq()))
	if len(view.Panels) != 1 || view.Panels[0].ID != panel.ID {
		t.Fatalf("expected the new panel to show up on the admin singleton, got %+v", view.Panels)
	}
}

func TestUpdateAdminPanel(t *testing.T) {
	tc := setupPlugin(t)

	created := decodeData[dashboardPanel](t, tc.Call("POST", "/dashboard/admin-view/panels",
		adminReq().WithJSONBody(map[string]any{"type": "text", "title": "Original", "content": "x"})))

	res := tc.Call("PATCH", "/dashboard/admin-view/panels/:panelId",
		withPathParams(adminReq(), map[string]string{"panelId": created.ID}).
			WithJSONBody(map[string]any{"type": "text", "title": "Renamed", "content": "y"}))
	if res.StatusCode != 200 {
		t.Fatalf("expected 200, got %d: %s", res.StatusCode, res.BodyString())
	}
	updated := decodeData[dashboardPanel](t, res)
	if updated.Title != "Renamed" {
		t.Fatalf("expected title to be updated, got %+v", updated)
	}
}

func TestDeleteAdminPanel(t *testing.T) {
	tc := setupPlugin(t)

	created := decodeData[dashboardPanel](t, tc.Call("POST", "/dashboard/admin-view/panels",
		adminReq().WithJSONBody(map[string]any{"type": "text", "title": "Temp", "content": "x"})))

	res := tc.Call("DELETE", "/dashboard/admin-view/panels/:panelId",
		withPathParams(adminReq(), map[string]string{"panelId": created.ID}))
	if res.StatusCode != 204 {
		t.Fatalf("expected 204, got %d: %s", res.StatusCode, res.BodyString())
	}
}

func TestUpdateAdminPanelLayout(t *testing.T) {
	tc := setupPlugin(t)

	created := decodeData[dashboardPanel](t, tc.Call("POST", "/dashboard/admin-view/panels",
		adminReq().WithJSONBody(map[string]any{"type": "text", "title": "Notes", "content": "x"})))

	res := tc.Call("PATCH", "/dashboard/admin-view/panels/layout",
		adminReq().WithJSONBody(map[string]any{
			"panels": []map[string]any{
				{"id": created.ID, "pos_x": 2, "pos_y": 3, "width": 5, "height": 4},
			},
		}))
	if res.StatusCode != 204 {
		t.Fatalf("expected 204, got %d: %s", res.StatusCode, res.BodyString())
	}

	view := decodeData[dashboardView](t, tc.Call("GET", "/dashboard/admin-view", adminReq()))
	if len(view.Panels) != 1 || view.Panels[0].PosX != 2 || view.Panels[0].Width != 5 {
		t.Fatalf("expected updated layout to persist, got %+v", view.Panels)
	}
}

func TestRunAdminPanelQuery(t *testing.T) {
	tc := setupPlugin(t)

	panel := decodeData[dashboardPanel](t, tc.Call("POST", "/dashboard/admin-view/panels",
		adminReq().WithJSONBody(map[string]any{
			"type":  "table",
			"title": "All tasks",
			"query": "SELECT id, project_id, title FROM tasks",
		})))

	res := tc.Call("POST", "/dashboard/admin-view/panels/:panelId/data",
		withPathParams(adminReq(), map[string]string{"panelId": panel.ID}))
	if res.StatusCode != 200 {
		t.Fatalf("expected 200, got %d: %s", res.StatusCode, res.BodyString())
	}
	var env struct {
		Data struct {
			Rows []map[string]any `json:"rows"`
		} `json:"data"`
	}
	if err := json.Unmarshal(res.Body, &env); err != nil {
		t.Fatal(err)
	}
	if len(env.Data.Rows) != 3 {
		t.Fatalf("expected all 3 seeded tasks across projects for an admin-scope query, got %d: %+v", len(env.Data.Rows), env.Data.Rows)
	}
}

// ── Guarded query execution ───────────────────────────────────────────────────

func TestRunPanelQuery_ScopesToOwnProject(t *testing.T) {
	tc := setupPlugin(t)
	view := decodeData[dashboardView](t, tc.Call("GET", "/dashboard/view", callerReq()))

	panel := decodeData[dashboardPanel](t, tc.Call("POST", "/dashboard/views/:viewId/panels",
		withPathParams(callerReq(), map[string]string{"viewId": view.ID}).
			WithJSONBody(map[string]any{
				"type":  "table",
				"title": "My tasks",
				"query": "SELECT id, title FROM tasks WHERE project_id = {{project_id}}",
			})))

	dataRes := tc.Call("POST", "/dashboard/views/:viewId/panels/:panelId/data",
		withPathParams(callerReq(), map[string]string{"viewId": view.ID, "panelId": panel.ID}))
	if dataRes.StatusCode != 200 {
		t.Fatalf("expected 200, got %d: %s", dataRes.StatusCode, dataRes.BodyString())
	}
	var env struct {
		Data struct {
			Rows []map[string]any `json:"rows"`
		} `json:"data"`
	}
	if err := json.Unmarshal(dataRes.Body, &env); err != nil {
		t.Fatal(err)
	}
	// Only the two rows seeded under testProjectID should come back — the
	// InMemoryDB's WHERE-matching plus our forced project_id binding
	// together confirm the cross-project row ("task-3") never leaks in.
	if len(env.Data.Rows) != 2 {
		t.Fatalf("expected 2 rows scoped to the caller's project, got %d: %+v", len(env.Data.Rows), env.Data.Rows)
	}
}

// TestPreviewQuery_RequiresDashboardManage pins the fix for the
// query/preview route relying solely on the manifest's projects:read floor
// with no in-handler check at all — dashboard:manage's own description
// promises it covers "running query previews while authoring" panels, so a
// caller without it must be rejected here too, not just on save.
func TestPreviewQuery_RequiresDashboardManage(t *testing.T) {
	tc := setupPlugin(t)
	tc.Permissions.Revoke("dashboard:manage")

	res := tc.Call("POST", "/dashboard/query/preview",
		callerReq().WithJSONBody(map[string]string{
			"query": "SELECT id FROM tasks WHERE project_id = {{project_id}}",
		}))
	if res.StatusCode != 403 {
		t.Fatalf("expected 403 for a caller without dashboard:manage, got %d: %s", res.StatusCode, res.BodyString())
	}
}

// TestCreatePanel_IntegrationScope_RequiresDashboardManage pins that panel
// mutations on an embedded (integration) dashboard need dashboard:manage;
// views:write, which only lets a caller create the hosting view, is not enough.
func TestCreatePanel_IntegrationScope_RequiresDashboardManage(t *testing.T) {
	tc := setupPlugin(t)
	view := decodeData[dashboardView](t, tc.Call("GET", "/dashboard/view/:hostViewId",
		withPathParams(callerReq(), map[string]string{"hostViewId": testHostViewID})))
	body := map[string]any{"type": "text", "title": "Notes", "content": "x"}
	create := func() *plugin.Response {
		return tc.Call("POST", "/dashboard/views/:viewId/panels",
			withPathParams(callerReq(), map[string]string{"viewId": view.ID}).WithJSONBody(body))
	}

	tc.Permissions.Revoke("dashboard:manage")
	tc.Permissions.Grant("views:write")
	if r := create(); r.StatusCode != 403 {
		t.Fatalf("expected 403 with views:write but not dashboard:manage, got %d: %s", r.StatusCode, r.BodyString())
	}
	if v := decodeData[dashboardView](t, tc.Call("GET", "/dashboard/view/:hostViewId",
		withPathParams(callerReq(), map[string]string{"hostViewId": testHostViewID}))); v.CanManage {
		t.Fatal("can_manage must be false without dashboard:manage")
	}

	tc.Permissions.Grant("dashboard:manage")
	if r := create(); r.StatusCode != 201 {
		t.Fatalf("expected 201 with dashboard:manage, got %d: %s", r.StatusCode, r.BodyString())
	}
}

func TestPreviewQuery_RejectsForbiddenKeyword(t *testing.T) {
	tc := setupPlugin(t)

	res := tc.Call("POST", "/dashboard/query/preview",
		callerReq().WithJSONBody(map[string]string{
			"query": "SELECT id FROM tasks WHERE project_id = {{project_id}}; DROP TABLE tasks;",
		}))
	if res.StatusCode != 400 {
		t.Fatalf("expected 400, got %d: %s", res.StatusCode, res.BodyString())
	}
}

// TestPreviewQuery_RejectsTableOutsideTheProjectList pins that a project
// panel cannot read a table the guard does not know how to scope.
func TestPreviewQuery_RejectsTableOutsideTheProjectList(t *testing.T) {
	tc := setupPlugin(t)

	res := tc.Call("POST", "/dashboard/query/preview",
		callerReq().WithJSONBody(map[string]string{
			"query": "SELECT id, name FROM workflows WHERE project_id = {{project_id}}",
		}))
	if res.StatusCode != 400 {
		t.Fatalf("expected 400, got %d: %s", res.StatusCode, res.BodyString())
	}
}

func TestPreviewAdminQuery_AllowsCrossProjectNoPlaceholder(t *testing.T) {
	tc := setupPlugin(t)

	res := tc.Call("POST", "/dashboard/admin-query/preview",
		adminReq().WithJSONBody(map[string]string{
			"query": "SELECT id, project_id, title FROM tasks",
		}))
	if res.StatusCode != 200 {
		t.Fatalf("expected 200, got %d: %s", res.StatusCode, res.BodyString())
	}
	var env struct {
		Data struct {
			Rows []map[string]any `json:"rows"`
		} `json:"data"`
	}
	_ = json.Unmarshal(res.Body, &env)
	if len(env.Data.Rows) != 3 {
		t.Fatalf("expected all 3 seeded tasks across projects for an admin-scope query, got %d", len(env.Data.Rows))
	}
}

// ── query_guard.go unit tests (no HTTP layer) ────────────────────────────────

func TestValidateQuery_AppendsDefaultLimit(t *testing.T) {
	safe, err := validateQuery("SELECT id FROM tasks WHERE project_id = {{project_id}}", true)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !containsLimit(safe) {
		t.Fatalf("expected LIMIT to be appended, got %q", safe)
	}
}

func TestValidateQuery_RejectsMultipleStatements(t *testing.T) {
	if _, err := validateQuery("SELECT id FROM tasks WHERE project_id = {{project_id}}; SELECT 1;", true); err == nil {
		t.Fatal("expected error for multiple statements")
	}
}

func TestValidateQuery_RejectsDollarOneDirectUse(t *testing.T) {
	if _, err := validateQuery("SELECT id FROM tasks WHERE project_id = {{project_id}} AND id = $1", true); err == nil {
		t.Fatal("expected error: $1 is reserved for the injected project_id")
	}
}

// TestValidateQuery_AllowsOrInsideStringLiteral guards against a
// too-aggressive check: string literals reach the database unchanged.
func TestValidateQuery_AllowsOrInsideStringLiteral(t *testing.T) {
	safe, err := validateQuery(
		"SELECT id FROM tasks WHERE project_id = {{project_id}} AND title = 'Manager or Director'", true)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(safe, "Manager or Director") {
		t.Fatalf("expected the string literal to survive validation unchanged, got %q", safe)
	}
}

// TestValidateQuery_RejectsUnion pins the fix for a concrete cross-project
// leak: none of the placeholder/OR checks understand a second SELECT
// contributing rows via UNION, so a properly-scoped first branch used to be
// enough to pass validation while an unfiltered second branch returned
// every project's rows.
func TestValidateQuery_RejectsUnion(t *testing.T) {
	if _, err := validateQuery(
		"SELECT id, title FROM tasks WHERE project_id = {{project_id}} UNION SELECT id, title FROM tasks", true); err == nil {
		t.Fatal("expected error: UNION can append unfiltered rows from a second SELECT")
	}
}

func containsLimit(sql string) bool {
	return limitRe.MatchString(sql)
}
