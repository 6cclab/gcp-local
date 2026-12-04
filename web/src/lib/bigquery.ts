// BigQuery answers rows as {f: [{v}]}, with nested values for repeated and
// RECORD fields. These turn them into a table's text.

export interface Field {
  name: string;
  type?: string;
  mode?: string;
  fields?: Field[];
}

export interface Row {
  f: { v: unknown }[];
}

/** A value as one line: NULL, a repeated field's items in brackets, a
 *  record as its fields. */
export function cellValue(v: unknown, field?: Field): string {
  if (v === null || v === undefined) return "NULL";
  if (field?.mode === "REPEATED" && Array.isArray(v)) {
    return "[" + v.map((e) => cellValue((e as { v: unknown }).v, { ...field, mode: "NULLABLE" })).join(", ") + "]";
  }
  if (typeof v === "object" && Array.isArray((v as Row).f)) {
    const fs = field?.fields ?? [];
    return "{" + (v as Row).f.map((c, i) => `${fs[i]?.name ?? i}: ${cellValue(c.v, fs[i])}`).join(", ") + "}";
  }
  // TIMESTAMPs come as seconds since the epoch ("1796374800.0").
  if (field?.type === "TIMESTAMP" && typeof v === "string" && /^-?\d+(\.\d+)?(E\d+)?$/i.test(v)) {
    return new Date(Number(v) * 1000).toISOString().replace("T", " ").replace(/\.000Z$/, " UTC").replace(/Z$/, " UTC");
  }
  return String(v);
}

/** A result's header and rows, as text. */
export function resultTable(fields: Field[] = [], rows: Row[] = []): { header: string[]; rows: string[][] } {
  return { header: fields.map((f) => f.name), rows: rows.map((r) => r.f.map((c, i) => cellValue(c.v, fields[i]))) };
}

/** How many rows a panel shows: "1 row", "3 rows", "first 50 of 120 rows". */
export function rowCount(shown: number, total: string | number | undefined): string {
  const n = Number(total ?? shown);
  if (shown < n) return `first ${shown} of ${n} rows`;
  return n === 1 ? "1 row" : `${n} rows`;
}
