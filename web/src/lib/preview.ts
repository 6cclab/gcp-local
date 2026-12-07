const imageTypes = ["image/png", "image/jpeg", "image/gif", "image/webp", "image/avif"];
const videoTypes = ["video/mp4", "video/webm", "video/ogg", "video/quicktime"];
const audioTypes = ["audio/mpeg", "audio/ogg", "audio/wav", "audio/x-wav", "audio/webm", "audio/aac", "audio/mp4"];
const textTypes = ["application/json", "application/xml", "application/x-yaml", "application/yaml", "application/javascript", "application/x-ndjson", "image/svg+xml"];

const extensions: Record<string, string> = {
  png: "image/png", jpg: "image/jpeg", jpeg: "image/jpeg", gif: "image/gif",
  webp: "image/webp", avif: "image/avif", svg: "image/svg+xml", pdf: "application/pdf",
  mp4: "video/mp4", webm: "video/webm", ogv: "video/ogg", mov: "video/quicktime",
  mp3: "audio/mpeg", ogg: "audio/ogg", oga: "audio/ogg", wav: "audio/wav",
  aac: "audio/aac", m4a: "audio/mp4", weba: "audio/webm",
  csv: "text/csv", tsv: "text/tab-separated-values", log: "text/plain", md: "text/markdown",
  txt: "text/plain", html: "text/html", htm: "text/html", css: "text/css",
  js: "application/javascript", json: "application/json", jsonl: "application/x-ndjson",
  xml: "application/xml", yaml: "application/yaml", yml: "application/yaml",
};

export const TEXT_PREVIEW_MAX_BYTES = 5_000_000;
export const S3_PREVIEW_MAX_BYTES = 20_000_000;

export function previewType(contentType: string | undefined, name: string): string {
  const type = contentType?.split(";")[0].trim().toLowerCase();
  if (type && type !== "application/octet-stream") return type;
  const extension = /\.([^./]+)$/.exec(name)?.[1].toLowerCase();
  return extension && Object.hasOwn(extensions, extension) ? extensions[extension] : "application/octet-stream";
}

export function isJsonType(type: string): boolean {
  return type === "application/json" || type.endsWith("+json");
}

export type PreviewKind = "image" | "pdf" | "video" | "audio" | "text" | "none" | "large";

export function previewKind(contentType: string | undefined, name: string, size: number, maxBytes: { text: number; any?: number }): PreviewKind {
  if (maxBytes.any !== undefined && size > maxBytes.any) return "large";
  const type = previewType(contentType, name);
  if (type.startsWith("text/") || textTypes.includes(type) || isJsonType(type) || type.endsWith("+xml")) {
    return size > maxBytes.text ? "large" : "text";
  }
  if (type === "application/pdf") return "pdf";
  if (imageTypes.includes(type)) return "image";
  if (videoTypes.includes(type)) return "video";
  if (audioTypes.includes(type)) return "audio";
  return "none";
}
