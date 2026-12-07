import { defineConfig } from "@playwright/test";

// One real gcp-local for the run (e2e/setup.ts), on ports from
// 40000 + 1000 × TEST_PORT_OFFSET, so two runs can share a machine. Each
// offset has its own output folder too: a run empties its folder when it
// starts, which would delete the other run's traces.
const offset = process.env.TEST_PORT_OFFSET;

export default defineConfig({
  testDir: "e2e",
  outputDir: offset ? `test-results-${offset}` : "test-results",
  globalSetup: "./e2e/setup.ts",
  globalTeardown: "./e2e/teardown.ts",
  workers: 1, // the flows share one stack
  timeout: 120_000, // a backstop: a function's first call starts its container
  expect: { timeout: 60_000 },
  use: { viewport: { width: 1440, height: 900 }, trace: "retain-on-failure" },
  reporter: [["list"]],
});
