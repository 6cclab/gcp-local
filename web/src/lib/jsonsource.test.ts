import { describe, expect, it } from "vitest";
import { fieldAt, pathSegments, problemRanges, rangeOf } from "./jsonsource";

const doc = JSON.stringify({ name: "x", pushConfig: { pushEndpoint: 3, attributes: { a: 1 } }, items: [{ id: 1 }, { id: "two" }], ackDeadlineSeconds: 30 }, null, 2);
const at = (r: { from: number; to: number }) => doc.slice(r.from, r.to);

describe("problem paths", () => {
  it("splits keys and indexes", () => {
    expect(pathSegments("pushConfig.attributes.a")).toEqual(["pushConfig", "attributes", "a"]);
    expect(pathSegments("items[1].id")).toEqual(["items", 1, "id"]);
    expect(pathSegments("")).toEqual([]);
  });

  it("points at the field a problem names, key and value", () => {
    expect(at(rangeOf(doc, "ackDeadlineSeconds"))).toBe('"ackDeadlineSeconds": 30');
    expect(at(rangeOf(doc, "pushConfig.pushEndpoint"))).toBe('"pushEndpoint": 3');
    expect(at(rangeOf(doc, "pushConfig.attributes.a"))).toBe('"a": 1');
  });

  it("points at a list's element by index", () => {
    expect(at(rangeOf(doc, "items[1].id"))).toBe('"id": "two"');
    expect(at(rangeOf(doc, "items[1]"))).toMatch(/^\{\s+"id": "two"\s+\}$/);
  });

  it("points a missing field at the key of the object it belongs in", () => {
    expect(at(rangeOf(doc, "pushConfig.oidcToken"))).toBe('"pushConfig"');
    expect(at(rangeOf(doc, "pushConfig.attributes.b"))).toBe('"attributes"');
  });

  it("points a missing top-level field, or the whole document, at the opening brace", () => {
    expect(rangeOf(doc, "topic")).toEqual({ from: 0, to: 1 });
    expect(at(rangeOf(doc, ""))).toBe(doc);
  });

  it("still finds fields in a document with a syntax error elsewhere", () => {
    const broken = '{\n  "a": 1,\n  "b": 2,,\n}';
    expect(broken.slice(rangeOf(broken, "a").from, rangeOf(broken, "a").to)).toBe('"a": 1');
  });

  it("adds the range to each problem", () => {
    const ps = problemRanges(doc, [{ path: "name", message: "m" }]);
    expect(ps).toEqual([{ path: "name", message: "m", from: doc.indexOf('"name"'), to: doc.indexOf('"x"') + 3 }]);
    expect(problemRanges(doc, [])).toEqual([]);
  });
});

describe("the field at the cursor", () => {
  const lineStart = (n: number) => doc.split("\n").slice(0, n).join("\n").length + (n ? 1 : 0);

  it("is the top-level field whose text holds the cursor", () => {
    expect(fieldAt(doc, doc.indexOf('"x"'))).toBe("name");
    expect(fieldAt(doc, doc.indexOf("pushEndpoint"))).toBe("pushConfig"); // inside the object
    expect(fieldAt(doc, doc.indexOf("30"))).toBe("ackDeadlineSeconds");
  });

  it("counts the indentation before a field as that field", () => {
    expect(fieldAt(doc, lineStart(1))).toBe("name");
  });

  it("is none on the braces", () => {
    expect(fieldAt(doc, 0)).toBe("");
    expect(fieldAt(doc, doc.length)).toBe("");
    expect(fieldAt("[1, 2]", 2)).toBe("");
  });
});
