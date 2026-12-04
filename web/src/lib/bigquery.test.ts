import { describe, expect, it } from "vitest";
import { cellValue, resultTable, rowCount } from "./bigquery";

describe("BigQuery rows", () => {
  it("counts rows", () => {
    expect(rowCount(1, "1")).toBe("1 row");
    expect(rowCount(0, "0")).toBe("0 rows");
    expect(rowCount(3, undefined)).toBe("3 rows");
    expect(rowCount(50, "120")).toBe("first 50 of 120 rows");
  });

  it("turns rows into text", () => {
    const fields = [
      { name: "id", type: "INTEGER" },
      { name: "tags", type: "STRING", mode: "REPEATED" },
      { name: "address", type: "RECORD", fields: [{ name: "city" }, { name: "zip" }] },
    ];
    const rows = [
      { f: [{ v: "1" }, { v: [{ v: "a" }, { v: "b" }] }, { v: { f: [{ v: "Porto" }, { v: null }] } }] },
      { f: [{ v: null }, { v: [] }, { v: null }] },
    ];
    expect(resultTable(fields, rows)).toEqual({
      header: ["id", "tags", "address"],
      rows: [
        ["1", "[a, b]", "{city: Porto, zip: NULL}"],
        ["NULL", "[]", "NULL"],
      ],
    });
    expect(resultTable()).toEqual({ header: [], rows: [] });
    expect(cellValue("x")).toBe("x");
    expect(cellValue("1796374800.0", { name: "at", type: "TIMESTAMP" })).toBe("2026-12-04 09:00:00 UTC");
    expect(cellValue("1.7963748005E9", { name: "at", type: "TIMESTAMP" })).toBe("2026-12-04 09:00:00.500 UTC");
  });
});
