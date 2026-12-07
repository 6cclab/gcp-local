// Running an action from a button: its result, or a toast that says why it
// failed, and whether it's still going (to disable the button meanwhile).

import { useCallback, useState } from "react";
import { notify } from "@/ui";

/** The action's result, or undefined once `report` has been told why it
 *  failed. */
export async function attempt<T>(fn: () => Promise<T>, report: (message: string) => void = (m) => notify(m, true)): Promise<T | undefined> {
  try {
    return await fn();
  } catch (e) {
    report(e instanceof Error ? e.message : String(e));
    return undefined;
  }
}

/** `run(fn)` is `attempt(fn)` with `busy` true until it settles. */
export function useRun() {
  const [busy, setBusy] = useState(false);
  const run = useCallback(async <T>(fn: () => Promise<T>): Promise<T | undefined> => {
    setBusy(true);
    try {
      return await attempt(fn);
    } finally {
      setBusy(false);
    }
  }, []);
  return { run, busy };
}
