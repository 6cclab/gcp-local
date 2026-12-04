// The console's core flows against a real gcp-local, one test each. They
// check the parts are wired together; the rules are in the unit tests.
// Every wait is for something to appear.
import { expect, test, type Page } from "@playwright/test";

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
  const row = page.locator(".tr", { hasText: "orders" }).first();
  await expect(row.locator(".tf")).toHaveText("tf");
  await row.click();
  await expect(page.getByRole("heading", { name: "orders" })).toBeVisible();
  await expect(page.locator(".banner")).toContainText("Managed by Terraform: google_pubsub_topic.orders");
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
  await expect(page.locator(".tr", { hasText: "orders" }).first()).toBeVisible();
  await expect(page.locator(".tr", { hasText: "zz-on-page-two" })).toHaveCount(0);
  await expect(page.locator(".head")).toContainText("more to load");
  await page.getByRole("button", { name: "Load more" }).click();
  await expect(page.locator(".tr", { hasText: "zz-on-page-two" })).toBeVisible();
  await expect(page.getByRole("button", { name: "Load more" })).toHaveCount(0);
  await expect(page.locator(".head")).not.toContainText("more to load");
});

test("saves an edit through the JSON editor, after the Terraform warning", async ({ page }) => {
  await page.goto(url("/projects/my-project/pubsub/projects.topics/orders?projectsId=my-project&tab=json"));
  const editor = page.getByLabel("Topic as JSON");
  await expect(editor).toHaveValue(/"name": "projects\/my-project\/topics\/orders"/);
  // A value of its own on each repeat, so the edit always changes something.
  const retention = `${86400 + 60 * test.info().repeatEachIndex}s`;
  await editor.fill(JSON.stringify({ ...JSON.parse(await editor.inputValue()), messageRetentionDuration: retention }, null, 2));
  await expect(page.locator(".foot")).toContainText("messageRetentionDuration changed");
  await page.getByRole("button", { name: "Save", exact: true }).click();
  const dialog = page.getByRole("dialog");
  await expect(dialog).toContainText("google_pubsub_topic.orders");
  await expect(dialog.locator(".add")).toHaveText(`+  message_retention_duration = "${retention}"`);
  await dialog.getByRole("button", { name: "Save anyway" }).click();
  await expect(page.getByRole("status")).toHaveText("Saved.");
  expect((await gcp(page, "pubsub", "/v1/projects/my-project/topics/orders")).messageRetentionDuration).toBe(retention);
});

test("creates a bucket and uploads an object to it", async ({ page }) => {
  const bucket = `my-project-e2e-${test.info().repeatEachIndex}`;
  await page.goto(url("/projects/my-project/storage/buckets"));
  await page.getByLabel("name").fill(bucket);
  await page.getByRole("button", { name: "Create bucket" }).click();
  await expect(page.getByRole("status")).toHaveText(`Created ${bucket}.`);
  await page.locator(".tr", { hasText: bucket }).click();
  await page.getByRole("link", { name: "Objects" }).click();
  await page.getByLabel("Files to upload").setInputFiles({ name: "hello.txt", mimeType: "text/plain", buffer: Buffer.from("hello from the console") });
  const row = page.locator(".tr", { hasText: "hello.txt" });
  await expect(row).toContainText("22 B");
  const href = await row.getByTitle("Download hello.txt").getAttribute("href");
  expect(await (await page.request.get(new URL(href!, url("/")).toString())).text()).toBe("hello from the console");
});

test("invokes a function and shows the call's log entry", async ({ page }) => {
  await page.goto(url("/projects/my-project/functions"));
  await page.locator(".tr", { hasText: "record-order" }).click();
  await page.getByRole("tab", { name: "Invoke" }).click();
  await expect(page.locator(".note")).toContainText("Nothing is published to orders");
  await page.getByRole("button", { name: "Invoke" }).click();
  const result = page.getByTestId("invoke-result");
  await expect(result).toContainText("succeeded");
  const id = (await result.textContent())!.match(/messageId (\d+)/)![1];
  // The function's log line arrives after its answer: refresh until it's there.
  await expect(async () => {
    await page.getByRole("button", { name: "Refresh", exact: true }).click();
    await expect(page.locator(".log", { hasText: "order recorded" })).toContainText(`"messageId":"${id}"`, { timeout: 1000 });
  }).toPass();
  // What the function did: the order it recorded.
  const order = await page.request.get(url(`/api/v1/proxy/storage/storage/v1/b/my-project-orders/o/orders%2F${id}.json?alt=media`));
  expect(await order.text()).toBe('{\n  "hello": "world"\n}');
});
