import { type APIRequestContext, expect, test } from "@playwright/test";
import {
	addProjectMember,
	authRequest,
	BASE_URL,
	cleanupProjectsByPrefix,
	cleanupUsersByPrefix,
	createProject,
	createUserWithPassword,
	newRunId,
	projectRoleIdByName,
	RESTRICTED_PASSWORD,
	signIn,
} from "../../tests/helpers/e2e-api";
import { createTask, openMcp, pluginUrl } from "../../tests/helpers/plugin";

const PLUGIN_ID = "com.paca.dashboard";
const PREFIX = "E2E_DASH_";
const RUN_ID = newRunId();
const COUNT_TASKS =
	"SELECT COUNT(*) AS total FROM tasks WHERE project_id = {{project_id}}";

const dashboardUrl = (projectId: string, path = "") =>
	pluginUrl(PLUGIN_ID, `/projects/${projectId}/dashboard${path}`);

async function seed(request: APIRequestContext, name: string) {
	await authRequest(request);
	const projectId = await createProject(request, `${PREFIX}${name}_${RUN_ID}`);
	const response = await request.get(dashboardUrl(projectId, "/view"));
	expect(response.status(), await response.text()).toBe(200);
	const viewId: string = (await response.json()).data.id;
	return { projectId, viewId };
}

test.describe("Dashboard plugin", () => {
	test.afterAll(async ({ request }) => {
		await cleanupProjectsByPrefix(request, PREFIX);
		await cleanupUsersByPrefix(request, PREFIX);
	});

	test("builds a table panel and a text panel, then removes one", async ({
		page,
		request,
	}) => {
		const { projectId, viewId } = await seed(request, "ui");
		await createTask(request, projectId, `${PREFIX}one`);
		await createTask(request, projectId, `${PREFIX}two`);
		await signIn(page);
		await page.goto(
			`${BASE_URL}/projects/${projectId}/plugins/${PLUGIN_ID}/dashboard`,
		);

		await page
			.getByRole("button", { name: /Add panel/ })
			.first()
			.click();
		const dialog = page.getByRole("dialog");
		await dialog.getByPlaceholder("Panel title").fill("Open work");
		await dialog.getByRole("button", { name: "table", exact: true }).click();
		await dialog.locator("textarea").fill(COUNT_TASKS);
		await dialog.getByRole("button", { name: "Preview" }).click();
		await expect(dialog.getByText("1 row", { exact: true })).toBeVisible();
		await dialog.getByRole("button", { name: "Add panel" }).click();
		await expect(dialog).toBeHidden();
		await expect(page.getByText("Open work")).toBeVisible();
		await expect(
			page.getByRole("cell", { name: "2", exact: true }),
		).toBeVisible();

		await page
			.getByRole("button", { name: /Add panel/ })
			.first()
			.click();
		await dialog.getByPlaceholder("Panel title").fill("Team notes");
		await dialog.getByRole("button", { name: "text", exact: true }).click();
		await dialog.locator("textarea").fill("Ship on Friday");
		await dialog.getByRole("button", { name: "Add panel" }).click();
		await expect(page.getByText("Ship on Friday")).toBeVisible();

		await page.reload();
		await expect(page.getByText("Ship on Friday")).toBeVisible();

		const view = await (
			await request.get(dashboardUrl(projectId, `/views/${viewId}`))
		).json();
		const notes = view.data.panels.find(
			(panel: { title: string }) => panel.title === "Team notes",
		);
		const removed = await request.delete(
			dashboardUrl(projectId, `/views/${viewId}/panels/${notes.id}`),
		);
		expect(removed.status()).toBe(204);
		await page.reload();
		await expect(page.getByText("Open work")).toBeVisible();
		await expect(page.getByText("Ship on Friday")).toHaveCount(0);
	});

	test("refuses queries that write or read what cannot be limited to the project", async ({
		request,
	}) => {
		const { projectId } = await seed(request, "guard");
		for (const query of [
			"DELETE FROM tasks WHERE project_id = {{project_id}}",
			"SELECT title FROM public.tasks",
			"SELECT title FROM documents",
			"SELECT id FROM users",
			`${COUNT_TASKS} UNION SELECT COUNT(*) FROM tasks`,
			`${COUNT_TASKS}; DROP TABLE tasks`,
			"SELECT table_name FROM information_schema.tables WHERE project_id = {{project_id}}",
		]) {
			const response = await request.post(
				dashboardUrl(projectId, "/query/preview"),
				{ data: { query } },
			);
			expect(response.status(), query).toBe(400);
		}
	});

	test("a panel query only counts its own project's tasks", async ({
		request,
	}) => {
		const own = await seed(request, "own");
		const other = await seed(request, "other");
		await createTask(request, own.projectId, `${PREFIX}mine`);
		await createTask(request, other.projectId, `${PREFIX}theirs_1`);
		await createTask(request, other.projectId, `${PREFIX}theirs_2`);

		const response = await request.post(
			dashboardUrl(own.projectId, "/query/preview"),
			{ data: { query: COUNT_TASKS } },
		);
		expect(response.status(), await response.text()).toBe(200);
		expect((await response.json()).data.rows).toEqual([{ total: 1 }]);

		// Another project's view is not reachable through this one.
		const foreign = await request.get(
			dashboardUrl(own.projectId, `/views/${other.viewId}`),
		);
		expect(foreign.status()).toBe(404);
	});

	test("no query shape reads another project's rows", async ({ request }) => {
		const own = await seed(request, "scope_own");
		const other = await seed(request, "scope_other");
		await createTask(request, own.projectId, `${PREFIX}visible`);
		await createTask(request, other.projectId, `${PREFIX}hidden`);
		const preview = async (query: string) => {
			const response = await request.post(
				dashboardUrl(own.projectId, "/query/preview"),
				{ data: { query } },
			);
			expect(response.status(), `${query}: ${await response.text()}`).toBe(200);
			return JSON.stringify((await response.json()).data.rows);
		};

		for (const query of [
			"SELECT title FROM tasks",
			"SELECT title FROM tasks WHERE project_id = {{project_id}} OR 1=1",
			"SELECT b.title FROM tasks a, tasks b WHERE a.project_id = {{project_id}}",
			"SELECT b.title FROM tasks a CROSS JOIN tasks b WHERE a.project_id = {{project_id}}",
			"SELECT (SELECT string_agg(title, ',') FROM tasks) AS title",
		]) {
			const rows = await preview(query);
			expect(rows, query).toContain(`${PREFIX}visible`);
			expect(rows, query).not.toContain(`${PREFIX}hidden`);
		}
		expect(await preview("SELECT name FROM projects")).not.toContain(
			"scope_other",
		);
		// The admin's account is a member of both projects, and listed once.
		expect(await preview("SELECT COUNT(*) AS n FROM accounts")).toBe(
			'[{"n":1}]',
		);
	});

	test("a member without the dashboard permissions is refused", async ({
		page,
		request,
		playwright,
	}) => {
		const { projectId, viewId } = await seed(request, "rbac");
		const username = `${PREFIX}viewer_${RUN_ID}`;
		const userId = await createUserWithPassword(request, playwright, {
			username,
			fullName: "Dashboard Viewer",
		});
		await addProjectMember(request, projectId, userId, [
			await projectRoleIdByName(request, projectId, "Viewer"),
		]);
		await signIn(page, username, RESTRICTED_PASSWORD);

		const view = await page.request.get(dashboardUrl(projectId, "/view"));
		expect(view.status()).toBe(403);
		const created = await page.request.post(
			dashboardUrl(projectId, `/views/${viewId}/panels`),
			{ data: { type: "text", title: "No", content: "No" } },
		);
		expect(created.status()).toBe(403);
		const preview = await page.request.post(
			dashboardUrl(projectId, "/query/preview"),
			{ data: { query: COUNT_TASKS } },
		);
		expect(preview.status()).toBe(403);
	});

	test("the admin dashboard is reachable from the admin area", async ({
		page,
	}) => {
		await signIn(page);
		await page.goto(`${BASE_URL}/admin/plugins/${PLUGIN_ID}/dashboard`);
		await expect(
			page.getByRole("button", { name: /Add panel/ }).first(),
		).toBeVisible();
	});

	test("the MCP tools add a panel and read the dashboard", async ({
		request,
	}) => {
		const { projectId, viewId } = await seed(request, "mcp");
		const mcp = await openMcp(request, `${PREFIX}key_${RUN_ID}`);
		try {
			const created = await mcp.callTool("dashboard_create_panel", {
				projectId,
				viewId,
				type: "text",
				title: "From an agent",
				content: "Written over MCP",
			});
			expect(created.isError, JSON.stringify(created)).toBeFalsy();
			const read = await mcp.callTool("dashboard_get_view", { projectId });
			expect(JSON.stringify(read)).toContain("From an agent");
		} finally {
			await mcp.close();
		}
	});
});
