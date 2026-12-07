import { describe, expect, it } from "vitest";
import { previewKind } from "./preview";

const limits = { text: 5_000_000, any: 20_000_000 };

describe("previewKind", () => {
  it.each([
    ["image/png", "image"], ["image/jpeg", "image"], ["image/gif", "image"],
    ["image/webp", "image"], ["image/avif", "image"], ["application/pdf", "pdf"],
    ["video/mp4", "video"], ["video/webm", "video"], ["video/ogg", "video"], ["video/quicktime", "video"],
    ["audio/mpeg", "audio"], ["audio/ogg", "audio"], ["audio/wav", "audio"],
    ["audio/webm", "audio"], ["audio/aac", "audio"],
    ["text/html", "text"], ["image/svg+xml", "text"], ["application/json", "text"],
    ["application/xml", "text"], ["application/x-yaml", "text"], ["application/zip", "none"],
  ])("classifies %s as %s", (type, kind) => {
    expect(previewKind(type, "file.unknown", 100, limits)).toBe(kind);
  });

  it.each([
    ["file.JPG", "image"], ["file.pdf", "pdf"], ["file.mov", "video"], ["file.mp3", "audio"],
    ["file.csv", "text"], ["file.log", "text"], ["file.md", "text"], ["file.txt", "text"],
    ["file.html", "text"], ["file.svg", "text"], ["file.zip", "none"], ["folder.txt/file", "none"],
  ])("falls back to the extension of %s", (name, kind) => {
    expect(previewKind(undefined, name, 100, limits)).toBe(kind);
  });

  it("handles generic MIME types and normalizes declared MIME types", () => {
    expect(previewKind("application/octet-stream", "file.json", 100, limits)).toBe("text");
    expect(previewKind(" Text/HTML; charset=utf-8", "file.pdf", 100, limits)).toBe("text");
    expect(previewKind("application/zip", "file.json", 100, limits)).toBe("none");
  });

  it("limits text only above the text threshold", () => {
    expect(previewKind("text/plain", "file.txt", limits.text, limits)).toBe("text");
    expect(previewKind("text/plain", "file.txt", limits.text + 1, limits)).toBe("large");
    expect(previewKind("image/svg+xml", "file.svg", limits.text + 1, limits)).toBe("large");
    expect(previewKind("image/png", "file.png", limits.text + 1, limits)).toBe("image");
  });

  it("applies the optional overall threshold to every type", () => {
    expect(previewKind("video/mp4", "file.mp4", limits.any, limits)).toBe("video");
    expect(previewKind("video/mp4", "file.mp4", limits.any + 1, limits)).toBe("large");
    expect(previewKind("application/zip", "file.zip", limits.any + 1, limits)).toBe("large");
    expect(previewKind("video/mp4", "file.mp4", limits.any + 1, { text: limits.text })).toBe("video");
  });
});
