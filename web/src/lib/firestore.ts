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

/** A document ID Firestore accepts: not empty, no slash, not . or .., and
 *  not reserved (__name__). */
export function docIdProblem(id: string): string {
  if (!id) return "A document ID can't be empty.";
  if (id.includes("/")) return `Document ID "${id}" can't contain a slash.`;
  if (id === "." || id === "..") return `Document ID "${id}" isn't allowed.`;
  if (/^__.*__$/.test(id)) return `Document ID "${id}" is reserved.`;
  return "";
}

const isObject = (v: unknown): v is Record<string, unknown> => typeof v === "object" && v !== null && !Array.isArray(v);

/** The documents in an imported JSON file, as [id, fields] pairs: an object
 *  keyed by document ID, or an array of documents that get new IDs from
 *  newId. Throws with the first problem found. */
export function importDocs(json: unknown, newId: () => string): [string, Record<string, unknown>][] {
  let docs: [string, unknown][];
  if (Array.isArray(json)) docs = json.map((d) => [newId(), d]);
  else if (isObject(json)) docs = Object.entries(json);
  else throw new Error("The file needs an object keyed by document ID, or an array of documents.");
  if (docs.length === 0) throw new Error("The file has no documents.");
  return docs.map(([id, fields], i) => {
    const problem = docIdProblem(id);
    if (problem) throw new Error(problem);
    if (!isObject(fields)) throw new Error(Array.isArray(json) ? `Item ${i + 1} isn't a JSON object.` : `Document "${id}" isn't a JSON object.`);
    return [id, fields];
  });
}

/** Documents as a JSON object keyed by document ID: the shape importDocs
 *  reads back. */
export function exportDocs(docs: { name: string; fields?: Record<string, FSValue> }[]): Record<string, unknown> {
  const out: Record<string, unknown> = {};
  for (const d of docs) out[d.name.split("/").pop()!] = fromFields(d.fields ?? {});
  return out;
}

/** What importDocs found, for the import dialog: "keyed by ID, 1041 to
 *  1052", or "given new IDs" for an array. */
export function importSummary(json: unknown, docs: [string, unknown][]): string {
  if (Array.isArray(json)) return "given new IDs";
  if (docs.length === 1) return `keyed by ID: ${docs[0][0]}`;
  return `keyed by ID, ${docs[0][0]} to ${docs[docs.length - 1][0]}`;
}

export const plural = (n: number) => (n === 1 ? "1 document" : `${n} documents`);

/** A random 20-character ID, like the client libraries' add(). */
export function newDocId(random: (n: number) => Uint8Array = (n) => crypto.getRandomValues(new Uint8Array(n))): string {
  const chars = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789";
  return Array.from(random(20), (b) => chars[b % chars.length]).join("");
}

/** xs in runs of at most n. */
export function chunks<T>(xs: T[], n: number): T[][] {
  const out: T[][] = [];
  for (let i = 0; i < xs.length; i += n) out.push(xs.slice(i, i + n));
  return out;
}
