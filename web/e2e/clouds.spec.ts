// The cloud picker against real binaries: with both running, each console
// opens the other; with only one running, the picker says so and shows what
// starts the other.
import { execFileSync, spawn } from "node:child_process";
import { mkdirSync, openSync } from "node:fs";
import { join } from "node:path";
import { expect, test } from "@playwright/test";
import { envFor, ports } from "./setup";

test("opens the other cloud's console from either one", async ({ page }) => {
  await page.goto(process.env.CONSOLE_URL + "/projects/my-project");
  await expect(page.getByTestId("stat-container")).toBeVisible();
  await page.getByRole("button", { name: "Cloud" }).click();
  await page.getByRole("menuitem", { name: "AWS" }).click();
  await expect(page).toHaveURL(/\/_aws-local\/accounts\/000000000000\/regions\/us-east-1$/);
  await expect(page.getByRole("heading", { name: "Overview" })).toBeVisible();
  await expect(page.getByRole("button", { name: "Account" })).toHaveText("000000000000");
  await expect(page.getByRole("button", { name: "Region" })).toHaveText("us-east-1");
  await page.getByRole("button", { name: "Cloud" }).click();
  await page.getByRole("menuitem", { name: "GCP" }).click();
  await expect(page).toHaveURL(/\/_gcp-local\/projects\/my-project$/);
  await expect(page.getByRole("button", { name: "Project" })).toHaveText("my-project");
});

test("says the other cloud isn't running, and how to start it", async ({ page }) => {
  // An aws-local with a home of its own, where no gcp-local has run.
  const dir = join(process.env.E2E_DIR!, `alone-${test.info().repeatEachIndex}`);
  mkdirSync(dir, { recursive: true });
  const port = ports().extra + test.info().repeatEachIndex;
  const env = { ...envFor(process.env.E2E_DIR!), GCP_LOCAL_HOME: join(dir, "gcp"), AWS_LOCAL_HOME: join(dir, "aws"), AWS_LOCAL_PORT: String(port) };
  const bin = join(process.env.E2E_DIR!, "aws-local");
  const log = openSync(join(dir, "aws.log"), "w");
  const server = spawn(bin, ["start"], { env, stdio: ["ignore", log, log], detached: true });
  server.unref();
  try {
    const base = `http://localhost:${port}/_aws-local`;
    await expect.poll(async () => (await fetch(base + "/health").catch(() => ({ ok: false }))).ok, { message: "aws-local starts" }).toBe(true);
    await page.goto(base + "/accounts/000000000000/regions/us-east-1");
    await expect(page.getByRole("heading", { name: "Overview" })).toBeVisible();
    await page.getByRole("button", { name: "Cloud" }).click();
    const gcp = page.getByRole("menuitem", { name: /GCP/ });
    await expect(gcp).toContainText("GCP isn't running.");
    await expect(gcp).toContainText("Start it with gcp-local start");
    await expect(gcp).toHaveAttribute("aria-disabled", "true");
  } finally {
    execFileSync(bin, ["stop"], { env, stdio: "inherit" });
  }
});
