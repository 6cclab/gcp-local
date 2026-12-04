import { execFileSync } from "node:child_process";
import { readFileSync } from "node:fs";
import { join } from "node:path";

// Stops the stack; reports how long it took, since a slow stop is a bug.
export default async function teardown() {
  const dir = process.env.E2E_DIR;
  if (!dir) return;
  const base = 40000 + 1000 * Number(process.env.TEST_PORT_OFFSET ?? 0);
  const started = Date.now();
  try {
    execFileSync(join(dir, "gcp-local"), ["stop"], { env: { ...process.env, GCP_LOCAL_HOME: join(dir, "home"), GCP_LOCAL_PORT_BASE: String(base) }, stdio: "inherit" });
  } finally {
    const pid = Number(readFileSync(join(dir, "pid"), "utf8"));
    for (;;) {
      try {
        process.kill(pid, 0);
      } catch {
        break; // gone
      }
      await new Promise((r) => setTimeout(r, 100)); // waiting for the process to exit
    }
    console.log(`gcp-local stopped in ${((Date.now() - started) / 1000).toFixed(1)} s`);
  }
}
