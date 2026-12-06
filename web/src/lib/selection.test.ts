import { describe, expect, it } from "vitest";
import { toggled } from "./selection";

describe("toggled", () => {
  it("adds a key that isn't picked, and takes out one that is", () => {
    const one = toggled(new Set<string>(), "a");
    expect([...one]).toEqual(["a"]);
    expect([...toggled(one, "b")].sort()).toEqual(["a", "b"]);
    expect([...toggled(one, "a")]).toEqual([]);
  });

  it("leaves the set it was given alone", () => {
    const before = new Set([1, 2]);
    toggled(before, 2);
    expect([...before]).toEqual([1, 2]);
  });
});
