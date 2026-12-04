import { describe, expect, it } from "vitest";
import { firstCursors, nextCursors } from "./paging";

describe("paging", () => {
  it("starts each location at its first page", () => {
    expect(firstCursors([{ locationsId: "a" }, { locationsId: "b" }])).toEqual([
      { params: { locationsId: "a" }, token: "" },
      { params: { locationsId: "b" }, token: "" },
    ]);
  });
  it("keeps only the locations that have another page", () => {
    const read = firstCursors([{ l: "a" }, { l: "b" }, { l: "c" }]);
    expect(nextCursors(read, ["t1", "", undefined])).toEqual([{ params: { l: "a" }, token: "t1" }]);
    expect(nextCursors(nextCursors(read, ["t1", "t2", "t3"]), ["", "t4", undefined])).toEqual([{ params: { l: "b" }, token: "t4" }]);
  });
  it("is done when no page names a next one", () => {
    expect(nextCursors(firstCursors([{}]), [""])).toEqual([]);
  });
});
