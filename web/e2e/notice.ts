import type { Page } from "@playwright/test";

/** A toast with this text: what an action did, or why it failed. Toasts
 *  live in the "Notifications" region; each is a non-modal dialog. */
export function notice(page: Page, text: string | RegExp) {
  return page.getByRole("region", { name: "Notifications" }).getByText(text, { exact: typeof text === "string" });
}
