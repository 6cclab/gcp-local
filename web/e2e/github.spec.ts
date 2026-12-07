// github-local's console against a real github-local and GitHub's runner in
// Docker: start a workflow_dispatch run from the dialog, follow it to the
// end with its step's log, re-run it, find the repository on the picker,
// cancel a run, run a matrix, and find the runs again after a restart. The rules (statuses, inputs, what can't run) are unit tests in
// src/lib/github.test.ts and pkg/github/actions.
import { execFileSync, spawn } from "node:child_process";
import { mkdirSync, openSync, writeFileSync } from "node:fs";
import { join } from "node:path";
import { expect, test } from "@playwright/test";
import { envFor, ports } from "./setup";

/** A repository with three workflow_dispatch workflows, committed. */
function repository(dir: string) {
  mkdirSync(join(dir, ".github/workflows"), { recursive: true });
  writeFileSync(
    join(dir, ".github/workflows/deploy.yml"),
    `name: Deploy
on:
  workflow_dispatch:
    inputs:
      environment:
        type: choice
        required: true
        options: [staging, production]
jobs:
  deploy:
    runs-on: ubuntu-latest
    steps:
      - name: Plan
        run: echo "deploying to \${{ inputs.environment }}"
`,
  );
  writeFileSync(
    join(dir, ".github/workflows/slow.yml"),
    `name: Slow
on: workflow_dispatch
jobs:
  slow:
    runs-on: ubuntu-latest
    steps:
      - name: Wait
        run: echo waiting && sleep 300
`,
  );
  writeFileSync(
    join(dir, ".github/workflows/matrix.yml"),
    `name: Matrix
on: workflow_dispatch
jobs:
  test:
    runs-on: ubuntu-latest
    strategy:
      matrix:
        node: [18, 20]
    steps:
      - name: Node
        run: echo "node \${{ matrix.node }}"
`,
  );
  for (const args of [["init", "-q", "-b", "main"], ["add", "-A"], ["-c", "user.email=t@t", "-c", "user.name=t", "commit", "-qm", "Add deploy"]]) {
    execFileSync("git", ["-C", dir, ...args]);
  }
}

test("runs a workflow from the console and follows it", async ({ page }) => {
  const e2e = process.env.E2E_DIR!;
  const repo = join(e2e, `shop-${test.info().repeatEachIndex}`);
  repository(repo);
  // Each repeat has its own github-local: its port, and its home, where it keeps its runs.
  const env = {
    ...envFor(e2e),
    GITHUB_LOCAL_PORT: String(ports().github + test.info().repeatEachIndex),
    GITHUB_LOCAL_HOME: join(e2e, "home", `github-${test.info().repeatEachIndex}`),
  };
  const bin = join(e2e, "github-local");
  const log = openSync(join(e2e, `github-${test.info().repeatEachIndex}.log`), "a");
  const base = `http://localhost:${env.GITHUB_LOCAL_PORT}/_github-local`;
  const start = async () => {
    spawn(bin, ["start"], { env, stdio: ["ignore", log, log], detached: true }).unref();
    await expect.poll(async () => (await fetch(base + "/health").catch(() => ({ ok: false }))).ok, { message: "github-local starts" }).toBe(true);
  };
  await start();
  try {
    await page.goto(base + "/runs");
    await expect(page.getByRole("heading", { name: "No runs yet" })).toBeVisible();
    await page.getByRole("button", { name: "Run workflow" }).click();
    const dialog = page.getByRole("dialog", { name: "Run a workflow" });
    await dialog.getByLabel("repository folder").fill(repo);
    await expect(dialog).toContainText(`local/shop-${test.info().repeatEachIndex} · on main`);
    // Deploy runs on workflow_dispatch only: a push has nothing to run.
    await expect(dialog).toContainText("runs on push");
    await expect(dialog.getByRole("button", { name: "Run", exact: true })).toBeDisabled();
    await dialog.getByRole("button", { name: "workflow_dispatch" }).click();
    await expect(dialog.getByRole("button", { name: "workflow_dispatch" })).toHaveAttribute("aria-pressed", "true");
    await expect(dialog.getByRole("combobox", { name: "workflow" })).toHaveText(/Deploy · deploy\.yml/);
    await dialog.getByRole("combobox", { name: /environment/ }).click();
    await page.getByRole("option", { name: "production" }).click();
    await dialog.getByRole("button", { name: "Run", exact: true }).click();

    await expect(page).toHaveURL(/\/_github-local\/runs\/1$/);
    await expect(page.getByRole("heading", { name: "Deploy", exact: true })).toBeVisible();
    // The page follows the run on its own, from queued to succeeded.
    await expect(page.locator("main [data-slot=badge]")).toHaveText("succeeded");
    await page.getByRole("button", { name: "Plan" }).click();
    await expect(page.getByRole("log")).toContainText("deploying to production");

    await page.getByRole("button", { name: "Re-run" }).click();
    await expect(page).toHaveURL(/\/_github-local\/runs\/2$/);
    await expect(page.locator("main [data-slot=badge]")).toHaveText("succeeded");

    await page.getByRole("link", { name: "runs", exact: true }).click();
    await expect(page.getByRole("table", { name: "Runs" }).getByRole("row")).toHaveCount(3); // the header and two runs
    // The picker lists the repository, with its runs.
    await page.goto(base + "/");
    const card = page.getByRole("region", { name: "GitHub" }).getByRole("link").filter({ hasText: `local/shop-${test.info().repeatEachIndex}` });
    await expect(card).toContainText("2 runs");
    await card.click();
    await expect(page).toHaveURL(new RegExp(`/runs\\?repository=local%2Fshop-${test.info().repeatEachIndex}$`));
    await expect(page.getByText(`2 runs of local/shop-${test.info().repeatEachIndex}`)).toBeVisible();

    // Cancel a run while its step sleeps: the runner stops the step.
    const started = await fetch(base + "/api/v1/runs", { method: "POST", body: JSON.stringify({ dir: repo, event: "workflow_dispatch", workflow: "slow.yml" }) });
    expect(started.status).toBe(201);
    await page.goto(base + "/runs/3");
    await expect(page.getByRole("log")).toContainText("waiting");
    await page.getByRole("button", { name: "Cancel run" }).click();
    await expect(page.locator("main [data-slot=badge]")).toHaveText("cancelled");
    await expect(page.getByRole("button", { name: "Re-run" })).toBeVisible();

    // A matrix: its jobs sit under one row for it, each with its own log.
    const matrix = await fetch(base + "/api/v1/runs", { method: "POST", body: JSON.stringify({ dir: repo, event: "workflow_dispatch", workflow: "matrix.yml" }) });
    expect(matrix.status).toBe(201);
    await page.goto(base + "/runs/4");
    await expect(page.locator("main [data-slot=badge]")).toHaveText("succeeded");
    const jobs = page.getByRole("navigation", { name: "Jobs" });
    await expect(jobs).toContainText("2 jobs");
    await jobs.getByRole("link", { name: "test (20)" }).click();
    await page.getByRole("button", { name: "Node" }).click();
    await expect(page.getByRole("log")).toContainText("node 20");

    // The runs are still there after github-local restarts.
    execFileSync(bin, ["stop"], { env, stdio: "inherit" });
    await start();
    await page.goto(base + "/runs");
    await expect(page.getByRole("table", { name: "Runs" }).getByRole("row")).toHaveCount(5); // the header and four runs
    await page.goto(base + "/runs/1");
    await page.getByRole("button", { name: "Plan" }).click();
    await expect(page.getByRole("log")).toContainText("deploying to production");
  } finally {
    execFileSync(bin, ["stop"], { env, stdio: "inherit" });
  }
});
