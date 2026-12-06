// The AWS console's core flows against a real aws-local, one test each. They
// check the parts are wired together; the rules are in the unit tests and the
// Go tests of the console API. Every wait is for something to appear.
import { execFileSync } from "node:child_process";
import { mkdtempSync, readFileSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { expect, test, type Page } from "@playwright/test";
import { notice } from "./notice";

const scope = "/accounts/000000000000/regions/us-east-1";
const url = (path: string) => process.env.AWS_CONSOLE_URL + scope + path;

/** Runs a service operation through the console's `call` endpoint, as the app does. */
async function call(page: Page, service: string, op: string, body: object) {
  const res = await page.request.post(`${process.env.AWS_CONSOLE_URL}/api/v1/call/${service}/${op}?account=000000000000&region=us-east-1`, { data: body });
  expect(res.ok(), `${service} ${op}: ${await res.text()}`).toBeTruthy();
  return res.json();
}

// Each repeat of a run gets names of its own, since the stack keeps what the last one made.
const suffix = () => `r${test.info().repeatEachIndex}`;

test("creates a queue, sends a message and receives it", async ({ page }) => {
  const queue = `e2e-jobs-${suffix()}`;
  await page.goto(url("/sqs/queues"));
  await page.getByRole("link", { name: "Create" }).click();
  await page.getByLabel("Queue as JSON").fill(JSON.stringify({ QueueName: queue }, null, 2));
  await page.getByRole("button", { name: "Create", exact: true }).click();
  await expect(notice(page, "Created.")).toBeVisible();
  const row = page.getByRole("row").filter({ hasText: queue });
  await expect(row).toBeVisible();
  await row.click();
  await expect(page.getByRole("heading", { name: queue })).toBeVisible();
  await page.getByLabel("message body").fill(`order ${suffix()}`);
  await page.getByRole("button", { name: "Send", exact: true }).click();
  await expect(notice(page, /^Sent message /)).toBeVisible();
  await page.getByRole("button", { name: "Receive" }).click();
  await expect(page.getByText(`order ${suffix()}`, { exact: true })).toBeVisible();
});

test("edits a bucket setting in place", async ({ page }) => {
  const bucket = `e2e-docs-${suffix()}`;
  await call(page, "s3", "CreateBucket", { Bucket: bucket });
  await page.goto(url(`/s3/buckets/${bucket}`));
  await expect(page.getByRole("heading", { name: bucket })).toBeVisible();
  await page.getByRole("button", { name: "Edit Status" }).click();
  await page.getByLabel("Status", { exact: true }).fill("Enabled");
  await page.getByLabel("Status", { exact: true }).press("Enter");
  await page.getByRole("button", { name: "Save", exact: true }).click();
  await expect(notice(page, "Saved.")).toBeVisible();
  expect(await call(page, "s3", "GetBucketVersioning", { Bucket: bucket })).toMatchObject({ Status: "Enabled" });
});

test("invokes a function and reads its log line", async ({ page }) => {
  const name = `e2e-hello-${suffix()}`;
  const line = `hello from ${name}`;
  const dir = mkdtempSync(join(tmpdir(), "e2e-fn-"));
  writeFileSync(join(dir, "main.py"), `def handler(event, context):\n    print("${line}")\n    return {"echo": event}\n`);
  execFileSync("zip", ["-q", "fn.zip", "main.py"], { cwd: dir });
  await call(page, "lambda", "CreateFunction", {
    FunctionName: name,
    Runtime: "python3.13",
    Handler: "main.handler",
    Role: "arn:aws:iam::000000000000:role/e2e",
    Timeout: 30,
    Code: { ZipFile: readFileSync(join(dir, "fn.zip")).toString("base64") },
  });
  await page.goto(url(`/lambda/functions/${name}`));
  await expect(page.getByRole("heading", { name })).toBeVisible();
  await page.getByLabel("event", { exact: true }).fill('{"order":42}');
  await page.getByRole("button", { name: "Invoke" }).click();
  await expect(page.getByLabel("Function result")).toContainText('"order": 42', { timeout: 60_000 });
  await expect(page.getByLabel("Function log")).toContainText(line);
});

test("reads a log group's events with a filter pattern", async ({ page }) => {
  const group = `/e2e/api-${suffix()}`;
  await call(page, "logs", "CreateLogGroup", { logGroupName: group });
  await call(page, "logs", "CreateLogStream", { logGroupName: group, logStreamName: "s1" });
  const now = Date.now();
  await call(page, "logs", "PutLogEvents", {
    logGroupName: group,
    logStreamName: "s1",
    logEvents: [
      { timestamp: now - 2000, message: `started ${suffix()}` },
      { timestamp: now - 1000, message: `ERROR db down ${suffix()}` },
    ],
  });
  await page.goto(url("/logs"));
  await expect(page.getByRole("row").filter({ hasText: `started ${suffix()}` })).toBeVisible();
  await expect(page.getByRole("row").filter({ hasText: `ERROR db down ${suffix()}` })).toBeVisible();
  await page.getByLabel("Filter pattern").fill("?ERROR ?FATAL");
  await page.getByRole("button", { name: "Run query" }).click();
  await expect(page.getByRole("row").filter({ hasText: `ERROR db down ${suffix()}` }).first()).toContainText(group);
  await expect(page.getByRole("row").filter({ hasText: `started ${suffix()}` })).toHaveCount(0);
});
