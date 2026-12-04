import { defineConfig } from "@playwright/test";

// One real local-stack for the run (e2e/setup.ts), on ports from
// 40000 + 1000 × TEST_PORT_OFFSET, so two runs can share a machine.
export default defineConfig({
  testDir: "e2e",
  globalSetup: "./e2e/setup.ts",
  globalTeardown: "./e2e/teardown.ts",
  workers: 1, // the flows share one stack
  timeout: 120_000, // a backstop: a function's first call starts its container
  expect: { timeout: 60_000 },
  use: { viewport: { width: 1440, height: 900 }, trace: "retain-on-failure" },
  reporter: [["list"]],
});
