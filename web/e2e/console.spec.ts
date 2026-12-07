// The console's core flows against a real gcp-local, one test each. They
// check the parts are wired together; the rules are in the unit tests.
// Every wait is for something to appear.
import { expect, test, type Page } from "@playwright/test";
import { notice } from "./notice";

const url = (path: string) => process.env.CONSOLE_URL + path;

async function gcp(page: Page, service: string, path: string) {
  const res = await page.request.get(url(`/api/v1/proxy/${service}${path}`));
  expect(res.ok()).toBeTruthy();
  return res.json();
}

test("lists a service's resources and opens one", async ({ page }) => {
  await page.goto(url("/projects/my-project"));
  await expect(page.getByTestId("stat-container")).toBeVisible();
  await page.getByText("Pub/Sub", { exact: true }).first().click();
  await page.getByRole("tab", { name: "topics" }).click();
  const row = page.getByRole("row").filter({ hasText: "orders" }).first();
  await expect(row.getByText("tf", { exact: true })).toHaveText("tf");
  await row.click();
  await expect(page.getByRole("heading", { name: "orders" })).toBeVisible();
  await expect(page.getByText(/Managed by Terraform: google_pubsub_topic\.orders/)).toBeVisible();
});

test("lists past the first page with Load more", async ({ page }) => {
  // The service's page size is its own; stand in for a long list: the first
  // page names a next one, which holds one more topic.
  await page.route(/\/proxy\/pubsub\/v1\/projects\/my-project\/topics(\?.*)?$/, async (route) => {
    if (new URL(route.request().url()).searchParams.get("pageToken") === "page-2") {
      await route.fulfill({ json: { topics: [{ name: "projects/my-project/topics/zz-on-page-two" }] } });
      return;
    }
    const first = await (await route.fetch()).json();
    await route.fulfill({ json: { ...first, nextPageToken: "page-2" } });
  });
  await page.goto(url("/projects/my-project/pubsub/projects.topics"));
  await expect(page.getByRole("row").filter({ hasText: "orders" }).first()).toBeVisible();
  await expect(page.getByRole("row").filter({ hasText: "zz-on-page-two" })).toHaveCount(0);
  await expect(page.getByText(/more to load/)).toBeVisible();
  await page.getByRole("button", { name: "Load more" }).click();
  await expect(page.getByRole("row").filter({ hasText: "zz-on-page-two" })).toBeVisible();
  await expect(page.getByRole("button", { name: "Load more" })).toHaveCount(0);
  await expect(page.getByText(/more to load/)).toHaveCount(0);
});

test("saves an edit through the JSON editor, after the Terraform warning", async ({ page }) => {
  await page.goto(url("/projects/my-project/pubsub/projects.topics/orders?projectsId=my-project&tab=json"));
  const editor = page.getByLabel("Topic as JSON");
  await expect(editor).toContainText(`"name": "projects/my-project/topics/orders"`);
  // A value of its own on each repeat, so the edit always changes something.
  const retention = `${86400 + 60 * test.info().repeatEachIndex}s`;
  await editor.fill(JSON.stringify({ ...JSON.parse(await editor.innerText()), messageRetentionDuration: retention }, null, 2));
  await expect(page.getByText("messageRetentionDuration changed")).toBeVisible();
  await page.getByRole("button", { name: "Save", exact: true }).click();
  const dialog = page.getByRole("dialog", { name: "Save a field Terraform manages?" });
  await expect(dialog).toContainText("google_pubsub_topic.orders");
  await expect(dialog.locator("ins")).toHaveText(`+  message_retention_duration = "${retention}"`);
  await dialog.getByRole("button", { name: "Save anyway" }).click();
  await expect(notice(page, "Saved.")).toBeVisible();
  expect((await gcp(page, "pubsub", "/v1/projects/my-project/topics/orders")).messageRetentionDuration).toBe(retention);
});

test("creates a bucket and uploads an object to it", async ({ page }) => {
  const bucket = `my-project-e2e-${test.info().repeatEachIndex}`;
  await page.goto(url("/projects/my-project/storage/buckets"));
  await page.getByLabel("name").fill(bucket);
  await page.getByRole("button", { name: "Create bucket" }).click();
  await expect(notice(page, `Created ${bucket}.`)).toBeVisible();
  await page.getByRole("row").filter({ hasText: bucket }).click();
  await page.getByRole("link", { name: "Objects" }).click();
  await page.getByLabel("Files to upload").setInputFiles({ name: "hello.txt", mimeType: "text/plain", buffer: Buffer.from("hello from the console") });
  const row = page.getByRole("row").filter({ hasText: "hello.txt" });
  await expect(row).toContainText("22 B");
  const href = await row.getByTitle("Download hello.txt").getAttribute("href");
  expect(await (await page.request.get(new URL(href!, url("/")).toString())).text()).toBe("hello from the console");
  // Clicking the object previews it beside the list.
  await row.getByRole("button", { name: "hello.txt" }).click();
  await expect(page.getByLabel("hello.txt", { exact: true })).toContainText("hello from the console");
  await page.getByRole("button", { name: "Close preview" }).click();
  await expect(page.getByRole("button", { name: "Close preview" })).toHaveCount(0);
});

test("imports a JSON file into a collection and downloads it back", async ({ page }) => {
  const collection = `e2e-orders-${test.info().repeatEachIndex}`;
  const file = { "1041": { total: 12.5, items: 2, paid: true, tags: ["gift"], ship: { city: "Lisbon" } }, "1042": { total: 3, items: 1, paid: false, tags: [], ship: {} } };
  await page.goto(url(`/projects/my-project/firestore/documents?path=${collection}`));
  await page.getByRole("button", { name: "Import JSON" }).click();
  await page.getByLabel("JSON file to import").setInputFiles({ name: "orders.json", mimeType: "application/json", buffer: Buffer.from(JSON.stringify(file)) });
  await expect(page.getByRole("dialog", { name: `Import documents into ${collection}` })).toContainText("keyed by ID, 1041 to 1042");
  await page.getByRole("dialog", { name: `Import documents into ${collection}` }).getByRole("button", { name: "Import 2 documents" }).click();
  await expect(notice(page, `Imported 2 documents into ${collection}.`)).toBeVisible();
  await expect(page.getByRole("row").filter({ hasText: "1041" })).toContainText('"city":"Lisbon"');
  const doc = await gcp(page, "firestore", `/v1/projects/my-project/databases/(default)/documents/${collection}/1042`);
  expect(doc.fields.total).toEqual({ integerValue: "3" });
  const download = page.waitForEvent("download");
  await page.getByRole("button", { name: "Download JSON" }).click();
  const saved = await download;
  expect(saved.suggestedFilename()).toBe(`${collection}.json`);
  const { readFile } = await import("node:fs/promises");
  expect(JSON.parse(await readFile((await saved.path())!, "utf8"))).toEqual(file);
});

test("imports JSON into the Realtime Database, edits a value and downloads it", async ({ page }) => {
  const node = `e2e-users-${test.info().repeatEachIndex}`;
  const file = { u_1041: { name: "Ada", plan: "pro" }, u_1042: { name: "Lin", plan: "free" } };
  // The first request starts the emulator.
  await page.goto(url(`/projects/my-project/database/data?path=${node}`));
  await expect(page.getByText(`No data at /${node}`)).toBeVisible();
  await page.getByRole("button", { name: "Import JSON" }).click();
  await page.getByLabel("JSON file to import").setInputFiles({ name: "users.json", mimeType: "application/json", buffer: Buffer.from(JSON.stringify(file)) });
  await expect(page.getByRole("dialog", { name: `Import JSON into /${node}` })).toContainText("u_1041 to u_1042");
  await page.getByRole("dialog", { name: `Import JSON into /${node}` }).getByRole("button", { name: "Import 2 keys" }).click();
  await expect(notice(page, `Imported 2 keys into /${node}.`)).toBeVisible();
  await page.getByRole("row").filter({ hasText: "u_1041" }).click();
  const editor = page.getByLabel(`${node}/u_1041 as JSON`);
  await expect(editor).toContainText(`"plan": "pro"`);
  await editor.fill(JSON.stringify({ name: "Ada", plan: "team" }, null, 2));
  await page.getByRole("button", { name: "Save", exact: true }).click();
  await expect.poll(() => gcp(page, "database", `/${node}/u_1041/plan.json?ns=my-project`)).toBe("team");
  await expect(page.getByRole("row").filter({ hasText: "u_1041" })).toContainText('"plan":"team"');
  await page.getByRole("button", { name: "Rules", exact: true }).click();
  await expect(page.getByRole("dialog", { name: "Rules for my-project" })).toBeVisible();
  await expect(page.getByLabel("Rules as JSON")).toContainText('".write"');
  await page.getByRole("dialog", { name: "Rules for my-project" }).getByRole("button", { name: "Close" }).click();
  await expect(page.getByRole("dialog", { name: "Rules for my-project" })).toHaveCount(0);
  const download = page.waitForEvent("download");
  await page.getByRole("button", { name: "Download JSON" }).click();
  const saved = await download;
  expect(saved.suggestedFilename()).toBe(`my-project-${node}.json`);
  const { readFile } = await import("node:fs/promises");
  expect(JSON.parse(await readFile((await saved.path())!, "utf8"))).toEqual({ ...file, u_1041: { name: "Ada", plan: "team" } });
});

test("invokes a function and shows the call's log entry", async ({ page }) => {
  await page.goto(url("/projects/my-project/functions"));
  await page.getByRole("row").filter({ hasText: "record-order" }).click();
  await page.getByRole("tab", { name: "Invoke" }).click();
  await expect(page.getByText(/Nothing is published to orders/)).toContainText("Nothing is published to orders");
  await page.getByRole("button", { name: "Invoke" }).click();
  const result = page.getByTestId("invoke-result");
  await expect(result).toContainText("succeeded");
  const id = (await result.textContent())!.match(/messageId (\d+)/)![1];
  // The function's log line arrives after its answer: refresh until it's there.
  await expect(async () => {
    await page.getByRole("button", { name: "Refresh", exact: true }).click();
    await expect(page.getByText(/order recorded/)).toContainText(`"messageId":"${id}"`, { timeout: 1000 });
  }).toPass();
  // What the function did: the order it recorded.
  const order = await page.request.get(url(`/api/v1/proxy/storage/storage/v1/b/my-project-orders/o/orders%2F${id}.json?alt=media`));
  expect(await order.text()).toBe('{\n  "hello": "world"\n}');
});

test("the sidebar expands, navigates and stays expanded after a reload", async ({ page }) => {
  await page.goto(url("/projects/my-project"));
  const nav = page.getByRole("navigation");
  await nav.getByRole("button", { name: "Expand sidebar" }).click();
  const collapse = nav.getByRole("button", { name: "Collapse sidebar" });
  await expect(collapse).toHaveAttribute("aria-expanded", "true");
  await expect(collapse).toContainText("Collapse");
  await nav.getByRole("link", { name: "Terraform" }).click();
  await expect(page.getByRole("heading", { level: 1, name: "Terraform" })).toBeVisible();
  // Remembered per browser.
  await page.reload();
  await expect(collapse).toHaveAttribute("aria-expanded", "true");
  await collapse.click();
  await expect(nav.getByRole("button", { name: "Expand sidebar" })).toHaveAttribute("aria-expanded", "false");
});
