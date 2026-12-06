import { describe, expect, it, vi } from "vitest";
import { attempt } from "./run";

describe("attempt", () => {
  it("gives the action's result and reports nothing", async () => {
    const report = vi.fn();
    expect(await attempt(async () => 42, report)).toBe(42);
    expect(report).not.toHaveBeenCalled();
  });

  it("reports why the action failed and gives undefined", async () => {
    const report = vi.fn();
    expect(await attempt(async () => { throw new Error("Queue doesn't exist."); }, report)).toBeUndefined();
    expect(report).toHaveBeenCalledWith("Queue doesn't exist.");
  });

  it("reports a thrown value that isn't an Error as text", async () => {
    const report = vi.fn();
    await attempt(() => Promise.reject("timeout"), report);
    expect(report).toHaveBeenCalledWith("timeout");
  });
});
