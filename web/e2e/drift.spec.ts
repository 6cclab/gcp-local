import { execFileSync } from "node:child_process";
import { cpSync, existsSync } from "node:fs";
import { join, resolve } from "node:path";
import { expect, test } from "@playwright/test";
import { envFor } from "./setup";

test.beforeAll(() => {
  const dir = process.env.E2E_DIR!;
  // One directory per run, so a repeat re-applies the same state: that also
  // undoes the previous repeat's API change.
  const cfg = join(dir, "drift-network");
  const options = { cwd: cfg, env: envFor(dir), stdio: "inherit" } as const;
  const binary = join(dir, "gcp-local");
  if (!existsSync(cfg)) {
    cpSync(resolve(import.meta.dirname, "../../examples/gcp/terraform/network"), cfg, { recursive: true });
    execFileSync(binary, ["terraform", "init", "-input=false"], options);
  }
  execFileSync(binary, ["terraform", "apply", "-auto-approve", "-input=false", "-target=google_compute_subnetwork.workloads"], options);
});

test("detects API changes to a Terraform subnet by secondary range name", async ({ page, request }) => {
  const root = process.env.CONSOLE_URL!;
  await page.goto(root + "/projects/my-project/compute/subnetworks?region=europe-west1");
  await page.getByRole("row").filter({ hasText: "workloads" }).click();
  await expect(page.getByText(/Managed by Terraform: google_compute_subnetwork\.workloads/)).toBeVisible();
  await expect(page.getByText("No Terraform drift detected.")).toBeVisible();

  const subnet = root + "/api/v1/proxy/compute/compute/v1/projects/my-project/regions/europe-west1/subnetworks/workloads";
  const read = await request.get(subnet);
  expect(read.ok()).toBeTruthy();
  const current = await read.json();
  const ranges = [...current.secondaryIpRanges].reverse();
  const patch = async (secondaryIpRanges: unknown[]) => {
    const response = await request.patch(subnet, { data: { secondaryIpRanges } });
    expect(response.ok(), await response.text()).toBeTruthy();
    await page.reload();
  };

  await patch(ranges);
  await expect(page.getByText("No Terraform drift detected.")).toBeVisible();

  await patch(ranges.map((range) => range.rangeName === "pods" ? { ...range, ipCidrRange: "10.40.0.0/16" } : range));
  await page.getByText("Terraform drift in 1 attribute").click();
  await expect(page.locator("del")).toHaveText(/10\.20\.0\.0\/16/);
  await expect(page.locator("ins")).toHaveText(/10\.40\.0\.0\/16/);
});
