// The cloud picker page and the switcher against real binaries: with both
// running, each console lists and opens the other's projects or accounts;
// with only one running, both say so and show what starts the other.
import { execFileSync, spawn } from "node:child_process";
import { mkdirSync, openSync } from "node:fs";
import { delimiter, join } from "node:path";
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
  // The tab names the console and shows its cloud's icon.
  await expect(page).toHaveTitle("aws-local");
  await expect(page.locator('link[rel="icon"]')).toHaveAttribute("href", /favicon-aws\.svg$/);
  expect((await page.request.get(new URL(process.env.AWS_CONSOLE_URL!).origin + "/_console/favicon-aws.svg")).headers()["content-type"]).toContain("image/svg+xml");
  await page.getByRole("button", { name: "Cloud" }).click();
  await page.getByRole("menuitem", { name: "GCP" }).click();
  await expect(page).toHaveURL(/\/_gcp-local\/projects\/my-project$/);
  await expect(page.getByRole("button", { name: "Project" })).toHaveText("my-project");
});

test("lists both clouds' projects and accounts, and opens one", async ({ page }) => {
  await page.goto(process.env.CONSOLE_URL + "/");
  const gcp = page.getByRole("region", { name: "GCP" });
  const aws = page.getByRole("region", { name: "AWS" });
  await expect(gcp.getByRole("link").filter({ hasText: "my-project" })).toContainText("default project");
  await expect(aws.getByRole("link").filter({ hasText: "000000000000" })).toContainText("default account · us-east-1");
  await page.getByLabel("Search projects, accounts and repositories").fill("0000");
  await expect(gcp).toContainText('No projects match "0000".');
  await aws.getByRole("link").filter({ hasText: "000000000000" }).click();
  await expect(page).toHaveURL(/\/_aws-local\/accounts\/000000000000\/regions\/us-east-1$/);
  await expect(page.getByRole("heading", { name: "Overview" })).toBeVisible();
  // The switcher goes back to the page.
  await page.getByRole("button", { name: "Cloud" }).click();
  await page.getByRole("menu").getByRole("menuitem", { name: "All projects, accounts and repositories" }).click();
  await expect(page).toHaveURL(/\/_aws-local\/$/);
  await expect(page.getByRole("region", { name: "AWS" })).toContainText("000000000000");
  // The AWS console reads GCP's projects from GCP's console.
  await expect(page.getByRole("region", { name: "GCP" }).getByRole("link").filter({ hasText: "my-project" })).toContainText("default project");
});

test("says the other cloud isn't running, and how to start it", async ({ page }) => {
  // An aws-local with a home of its own, where no gcp-local has run.
  const dir = join(process.env.E2E_DIR!, `alone-${test.info().repeatEachIndex}`);
  mkdirSync(dir, { recursive: true });
  const port = ports().extra + test.info().repeatEachIndex;
  // gcp-local on its PATH: the picker lists a stopped cloud only when it's installed.
  const env = { ...envFor(process.env.E2E_DIR!), GCP_LOCAL_HOME: join(dir, "gcp"), AWS_LOCAL_HOME: join(dir, "aws"), AWS_LOCAL_PORT: String(port), PATH: `${process.env.E2E_DIR}${delimiter}${process.env.PATH}` };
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
    await expect(gcp).toContainText("not running");
    await expect(gcp).toContainText("gcp-local start");
    await expect(gcp).toHaveAttribute("aria-disabled", "true");
    // The picker page says the same.
    await page.goto(base + "/");
    const group = page.getByRole("region", { name: "GCP" });
    await expect(group).toContainText("gcp-local isn't running");
    await expect(group.getByRole("button", { name: "Copy gcp-local start" })).toBeVisible();
  } finally {
    execFileSync(bin, ["stop"], { env, stdio: "inherit" });
  }
});
