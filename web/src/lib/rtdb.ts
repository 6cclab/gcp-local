// Realtime Database data, as the console reads and writes it through the
// emulator's REST API (/path.json?ns=NAME). Pure helpers, so the rules are
// unit tested.

/** The REST path of a node: "/users/u_1.json?ns=my-project", plus any
 *  query. The root is "/.json". */
export function nodePath(ns: string, path: string, query: Record<string, string> = {}): string {
  const segs = path.split("/").filter(Boolean).map(encodeURIComponent);
  const q = new URLSearchParams({ ns, ...query });
  return `/${segs.join("/")}.json?${q}`;
}

/** A path with a key under it: "users" + "u_1" is "users/u_1". */
export function join(path: string, key: string): string {
  return path ? `${path}/${key}` : key;
}

export interface Child {
  key: string;
  /** The value as one line of JSON. */
  preview: string;
  /** How many keys it holds; null for a value with none (a string, number
   *  or boolean). */
  count: number | null;
}

/** A node's children, sorted by key as the database orders them. */
export function children(value: unknown): Child[] {
  if (!value || typeof value !== "object") return [];
  return Object.entries(value as Record<string, unknown>)
    .sort(([a], [b]) => (a < b ? -1 : a > b ? 1 : 0))
    .map(([key, v]) => ({ key, preview: JSON.stringify(v), count: v && typeof v === "object" ? Object.keys(v).length : null }));
}

/** "1 key", "4 keys". */
export function keys(n: number): string {
  return n === 1 ? "1 key" : `${n} keys`;
}

/** Why a key can't be written, or "" if it can. The database refuses
 *  ".", "$", "#", "[", "]", "/" and control characters, and keys over 768
 *  bytes. */
export function keyProblem(key: string): string {
  if (!key) return "A key can't be empty.";
  if (/[.$#[\]/\u0000-\u001f\u007f]/.test(key)) return `"${key}" has a character keys can't have: . $ # [ ] / or a control character.`;
  if (new TextEncoder().encode(key).length > 768) return `"${key.slice(0, 20)}…" is longer than 768 bytes.`;
  return "";
}

/** The children a JSON file adds under a node: its top-level keys. Each
 *  replaces the child of the same key, and the node's other children stay. */
export function importChildren(json: unknown): Record<string, unknown> {
  if (!json || typeof json !== "object" || Array.isArray(json)) throw new Error("The file needs a JSON object: each of its keys becomes a child here.");
  const out = json as Record<string, unknown>;
  const names = Object.keys(out);
  if (names.length === 0) throw new Error("The file has no keys.");
  for (const k of names) {
    const problem = keyProblem(k);
    if (problem) throw new Error(problem);
  }
  return out;
}

/** The file a download is saved as: the database, then the path. */
export function downloadName(ns: string, path: string): string {
  return [ns, ...path.split("/").filter(Boolean)].join("-") + ".json";
}
