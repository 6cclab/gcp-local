// Firestore's REST API types every value ({"stringValue": "x"}); people
// edit documents as plain JSON. These convert between the two.

export type FSValue = Record<string, unknown>;

/** A Firestore value as plain JSON. Timestamps, references and bytes
 *  become strings, geo points {latitude, longitude}. */
export function fromValue(v: FSValue): unknown {
  if ("nullValue" in v) return null;
  if ("booleanValue" in v) return v.booleanValue;
  if ("integerValue" in v) return Number(v.integerValue);
  if ("doubleValue" in v) return Number(v.doubleValue);
  if ("stringValue" in v) return v.stringValue;
  if ("timestampValue" in v) return v.timestampValue;
  if ("referenceValue" in v) return v.referenceValue;
  if ("bytesValue" in v) return v.bytesValue;
  if ("geoPointValue" in v) return v.geoPointValue;
  if ("arrayValue" in v) return ((v.arrayValue as { values?: FSValue[] }).values ?? []).map(fromValue);
  if ("mapValue" in v) return fromFields((v.mapValue as { fields?: Record<string, FSValue> }).fields ?? {});
  return undefined;
}

export function fromFields(fields: Record<string, FSValue>): Record<string, unknown> {
  const out: Record<string, unknown> = {};
  for (const [k, v] of Object.entries(fields)) out[k] = fromValue(v);
  return out;
}

/** Plain JSON as a Firestore value: whole numbers become integers, other
 *  numbers doubles. */
export function toValue(v: unknown): FSValue {
  if (v === null || v === undefined) return { nullValue: null };
  if (typeof v === "boolean") return { booleanValue: v };
  if (typeof v === "number") return Number.isInteger(v) ? { integerValue: String(v) } : { doubleValue: v };
  if (typeof v === "string") return { stringValue: v };
  if (Array.isArray(v)) return { arrayValue: { values: v.map(toValue) } };
  return { mapValue: { fields: toFields(v as Record<string, unknown>) } };
}

export function toFields(o: Record<string, unknown>): Record<string, FSValue> {
  const out: Record<string, FSValue> = {};
  for (const [k, v] of Object.entries(o)) out[k] = toValue(v);
  return out;
}
