// Base64 for text, as Pub/Sub and Secret Manager carry data: UTF-8 bytes,
// standard alphabet.

export function encodeText(s: string): string {
  const bytes = new TextEncoder().encode(s);
  let bin = "";
  for (const b of bytes) bin += String.fromCharCode(b);
  return btoa(bin);
}

/** The text in base64 data, or null when the bytes aren't UTF-8 (binary
 *  data is shown as base64). */
export function decodeText(b64: string): string | null {
  try {
    const bin = atob(b64);
    const bytes = Uint8Array.from(bin, (c) => c.charCodeAt(0));
    return new TextDecoder("utf-8", { fatal: true }).decode(bytes);
  } catch {
    return null;
  }
}

/** "k=v, k2=v2" as a map; a pair without "=" has an empty value. */
export function parsePairs(s: string): Record<string, string> {
  const out: Record<string, string> = {};
  for (const pair of s.split(/[,\n]/).map((p) => p.trim()).filter(Boolean)) {
    const i = pair.indexOf("=");
    if (i < 0) out[pair] = "";
    else out[pair.slice(0, i).trim()] = pair.slice(i + 1).trim();
  }
  return out;
}
