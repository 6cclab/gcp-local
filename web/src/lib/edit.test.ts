import { describe, expect, it } from "vitest";
import raw from "../../../pkg/console/gcp/catalog.json";
import type { Catalog } from "./catalog";
import { findType } from "./catalog";
import { changedFields, changedLines, fieldAtLine, fieldDocs, saveRequest, tokens, validate, writable } from "./edit";

const cat = raw as unknown as Catalog;
const type = (s: string, k: string) => findType(cat, s, k)!.type;

describe("saving", () => {
  const before = { name: "projects/p/subscriptions/s", ackDeadlineSeconds: 30, labels: { a: "1" }, etag: "e1" };
  it("lists the top-level fields that changed", () => {
    expect(changedFields(before, { ...before, ackDeadlineSeconds: 60, filter: "x" })).toEqual(["ackDeadlineSeconds", "filter"]);
    const { labels: _, ...rest } = before;
    expect(changedFields(before, rest)).toEqual(["labels"]);
  });
  it("wraps the changed fields with their mask where the API does (Pub/Sub)", () => {
    const req = saveRequest(cat, "pubsub", type("pubsub", "projects.subscriptions"), before, { ...before, ackDeadlineSeconds: 60 })!;
    expect(req.method).toBe("PATCH");
    expect(req.query).toEqual({});
    expect(req.body).toEqual({ subscription: { name: "projects/p/subscriptions/s", ackDeadlineSeconds: 60, etag: "e1" }, updateMask: "ackDeadlineSeconds" });
  });
  it("puts the mask in the query where the API takes it there (Cloud Run)", () => {
    const svc = { name: "projects/p/locations/eu/services/web", description: "a" };
    const req = saveRequest(cat, "run", type("run", "projects.locations.services"), svc, { ...svc, description: "b" })!;
    expect(req.query).toEqual({ updateMask: "description" });
    expect(req.body).toEqual({ description: "b" });
  });
  it("sends a removed field as null", () => {
    const { labels: _, ...rest } = before;
    expect((saveRequest(cat, "pubsub", type("pubsub", "projects.subscriptions"), before, rest)!.body.subscription as Record<string, unknown>).labels).toBeNull();
  });
  it("patches without a mask where the API has none (Cloud Storage)", () => {
    const req = saveRequest(cat, "storage", type("storage", "buckets"), { name: "b", labels: {} }, { name: "b", labels: { x: "y" } })!;
    expect(req.query).toEqual({});
    expect(req.body).toEqual({ labels: { x: "y" } });
  });
  it("sends nothing when nothing changed", () => {
    expect(saveRequest(cat, "pubsub", type("pubsub", "projects.topics"), before, { ...before })).toBeNull();
  });
});

describe("validation", () => {
  it("catches unknown fields, wrong kinds and bad enums", () => {
    const ps = validate(cat, "pubsub", "Subscription", { ackDeadlineSeconds: "60", nope: 1, state: "MAYBE", labels: { a: 1 }, pushConfig: { pushEndpoint: 3 } });
    expect(ps.map((p) => p.path).sort()).toEqual(["ackDeadlineSeconds", "labels.a", "nope", "pushConfig.pushEndpoint", "state"]);
  });
  it("accepts a valid resource", () => {
    expect(validate(cat, "pubsub", "Subscription", { name: "projects/p/subscriptions/s", ackDeadlineSeconds: 60, labels: { a: "b" } })).toEqual([]);
  });
  it("says when an output-only field was changed", () => {
    const ps = validate(cat, "pubsub", "Subscription", { state: "RESOURCE_ERROR" }, { state: "ACTIVE" });
    expect(ps).toEqual([{ path: "state", message: "state is output only: the API sets it." }]);
  });
  it("wants an object at the top", () => {
    expect(validate(cat, "pubsub", "Topic", [1])).toHaveLength(1);
  });
});

describe("the editor's gutter and docs", () => {
  const text = JSON.stringify({ name: "x", pushConfig: { pushEndpoint: "http://a" }, ackDeadlineSeconds: 30 }, null, 2);
  it("finds the field a line belongs to", () => {
    expect(fieldAtLine(text, 1)).toBe("name");
    expect(fieldAtLine(text, 3)).toBe("pushConfig"); // inside the object
    expect(fieldAtLine(text, 5)).toBe("ackDeadlineSeconds");
    expect(fieldAtLine(text, 0)).toBe("");
  });
  it("marks the changed lines", () => {
    const after = text.replace("30", "60");
    expect([...changedLines(text, after)]).toEqual([5]);
    expect([...changedLines(text, text)]).toEqual([]);
  });
  it("lists fields with their docs and marks output-only ones", () => {
    const docs = fieldDocs(cat, "pubsub", "Subscription");
    expect(docs.find((d) => d.name === "state")?.outputOnly).toBe(true);
    expect(docs.find((d) => d.name === "ackDeadlineSeconds")?.type).toBe("integer");
  });
  it("drops output-only fields to start a new resource", () => {
    expect(writable(cat, "pubsub", "Subscription", { name: "a", state: "ACTIVE", ackDeadlineSeconds: 10 })).toEqual({ name: "a", ackDeadlineSeconds: 10 });
  });
  it("tokenizes JSON lines for highlighting", () => {
    expect(tokens('  "ack": 30,')).toEqual([{ t: "  ", c: "p" }, { t: '"ack"', c: "k" }, { t: ":", c: "p" }, { t: " ", c: "p" }, { t: "30", c: "v" }, { t: ",", c: "p" }]);
    expect(tokens('  "s": "a\\"b"').map((t) => t.c)).toEqual(["p", "k", "p", "p", "s"]);
    expect(tokens(line()).map((t) => t.t).join("")).toBe(line());
    function line() {
      return '    "x": [true, null, -1.5e3, "t"],';
    }
  });
});
