import { execFileSync } from "node:child_process";
import { readFileSync } from "node:fs";
import { join } from "node:path";
import { envFor } from "./setup";

// Stops both stacks; reports how long each took, since a slow stop is a bug.
export default async function teardown() {
  const dir = process.env.E2E_DIR;
  if (!dir) return;
  for (const name of ["gcp", "aws"]) {
    const started = Date.now();
    try {
      execFileSync(join(dir, `${name}-local`), ["stop"], { env: envFor(dir), stdio: "inherit" });
    } finally {
      const pid = Number(readFileSync(join(dir, `${name}.pid`), "utf8"));
      for (;;) {
        try {
          process.kill(pid, 0);
        } catch {
          break; // gone
        }
        await new Promise((r) => setTimeout(r, 100)); // waiting for the process to exit
      }
      console.log(`${name}-local stopped in ${((Date.now() - started) / 1000).toFixed(1)} s`);
    }
  }
}
