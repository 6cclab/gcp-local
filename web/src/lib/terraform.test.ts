import { describe, expect, it } from "vitest";
import { drift, hclDiff, same, trimContext, type DiffLine, type TFResource } from "./terraform";

const tf = (type: string, attributes: TFResource["attributes"]): TFResource => ({ address: `${type}.x`, dir: "/cfg", type, attributes });
const text = (ds: ReturnType<typeof drift>["drift"]) => hclDiff(ds).lines.map((l) => l.sign + l.text);

describe("drift in nested attributes", () => {
  it("diffs a map: the labels of a topic", () => {
    const r = tf("google_pubsub_topic", { labels: { team: "x", Cost_Center: "1" } });
    const before = { labels: { team: "x", Cost_Center: "1" } };
    const d = drift(r, ["labels"], { labels: { team: "x", Cost_Center: "2", env: "dev" } }, before);
    expect(text(d.drift)).toEqual([
      " " + "  labels = {",
      " " + '    team = "x"',
      "-" + '    Cost_Center = "1"',
      "+" + '    Cost_Center = "2"',
      "+" + '    env = "dev"',
      " " + "  }",
    ]);
    // A removed label goes from the HCL too; a key keeps its own spelling.
    const gone = drift(r, ["labels"], { labels: { team: "x" } }, before);
    expect(hclDiff(gone.drift).keep).toEqual(["  labels = {", '    team = "x"', "  }"]);
  });

  it("diffs a nested block of a Cloud Run service, matching names and positions across the two shapes", () => {
    const r = tf("google_cloud_run_v2_service", {
      template: [{ containers: [{ image: "img", env: [{ name: "MODE", value: "prod", value_source: [] }], resources: [{ limits: { cpu: "1" } }] }], timeout: "300s" }],
    });
    const before = { template: { containers: [{ image: "img", env: [{ name: "MODE", value: "prod" }] }], timeout: "300s" } };
    const after = { template: { containers: [{ image: "img", env: [{ name: "MODE", value: "dev" }, { name: "REGION", value: "eu" }] }], timeout: "300s" } };
    const d = drift(r, ["template"], after, before);
    expect(d.unknown).toEqual([]);
    expect(d.drift).toHaveLength(1);
    expect(d.drift[0].attribute).toBe("template");
    // Only the changed lines and two around them; the elided lines are in the state and unchanged.
    expect(text(d.drift)).toEqual([
      "   …",
      "       env {",
      '         name = "MODE"',
      '-        value = "prod"',
      '+        value = "dev"',
      "       }",
      "+      env {",
      '+        name = "REGION"',
      '+        value = "eu"',
      "+      }",
      "       resources {",
      "         limits = {",
      "   …",
    ]);
  });

  it("keeps the HCL that applies the edit, with the unchanged parts of the state as they are", () => {
    const r = tf("google_cloud_run_v2_service", { template: [{ containers: [{ image: "img", env: [{ name: "A", value: "1" }], resources: [{ cpu_idle: true }] }] }] });
    const before = { template: { containers: [{ image: "img", env: [{ name: "A", value: "1" }] }] } };
    const after = { template: { containers: [{ image: "img", env: [{ name: "A", value: "2" }] }] } };
    const { keep } = hclDiff(drift(r, ["template"], after, before).drift);
    expect(keep).toEqual([
      "  template {",
      "    containers {",
      '      image = "img"',
      "      env {",
      '        name = "A"',
      '        value = "2"',
      "      }",
      "      resources {",
      "        cpu_idle = true",
      "      }",
      "    }",
      "  }",
    ]);
  });

  it("maps a bucket's lifecycle rules to its lifecycle_rule blocks", () => {
    const r = tf("google_storage_bucket", { lifecycle_rule: [{ action: [{ type: "Delete", storage_class: "" }], condition: [{ age: 30, with_state: "ANY" }] }] });
    const before = { lifecycle: { rule: [{ action: { type: "Delete" }, condition: { age: 30 } }] } };
    const after = { lifecycle: { rule: [{ action: { type: "Delete" }, condition: { age: "60" } }] } };
    const d = drift(r, ["lifecycle"], after, before);
    expect(d.drift[0]).toMatchObject({ field: "lifecycle", attribute: "lifecycle_rule" });
    expect(text(d.drift)).toContain("-      age = 30");
    expect(text(d.drift)).toContain("+      age = 60"); // the API's number as a string is a number in the state
  });

  it("shows a block the state doesn't have yet, with Terraform's names", () => {
    const r = tf("google_storage_bucket", { lifecycle_rule: [] });
    const d = drift(r, ["lifecycle"], { lifecycle: { rule: [{ action: { type: "Delete" }, condition: { daysSinceNoncurrentTime: 7 } }] } }, {});
    expect(hclDiff(d.drift).keep).toEqual([
      "  lifecycle_rule {",
      "    action {",
      '      type = "Delete"',
      "    }",
      "    condition {",
      "      days_since_noncurrent_time = 7",
      "    }",
      "  }",
    ]);
  });

  it("leaves out a field whose state already has the edit's value, and reports the ones the state lacks", () => {
    const r = tf("google_pubsub_topic", { labels: { a: "1" }, message_retention_duration: "600s" });
    const d = drift(r, ["labels", "messageRetentionDuration", "kmsKeyName"], { labels: { a: "1" }, messageRetentionDuration: "900s", kmsKeyName: "k" }, { labels: { a: "0" }, messageRetentionDuration: "600s" });
    expect(d.drift.map((x) => x.field)).toEqual(["messageRetentionDuration"]);
    expect(d.unknown).toEqual(["kmsKeyName"]);
  });

  it("works out the changes of a value the edit removes", () => {
    const r = tf("google_cloud_scheduler_job", { schedule: "0 3 * * *", paused: false });
    const d = drift(r, ["paused"], {}, { paused: false });
    expect(text(d.drift)).toEqual(["-  paused = false", "+  paused = null"]);
  });
});

describe("hclDiff", () => {
  it("aligns scalar attributes on the equals sign", () => {
    const r = tf("google_cloud_scheduler_job", { schedule: "0 3 * * *", time_zone: "UTC", paused: false });
    const d = drift(r, ["schedule", "paused", "httpTarget"], { schedule: "0 4 * * *", paused: true }, { schedule: "0 3 * * *", paused: false });
    expect(d.unknown).toEqual(["httpTarget"]);
    expect(text(d.drift)).toEqual(['-  schedule = "0 3 * * *"', '+  schedule = "0 4 * * *"', "-  paused   = false", "+  paused   = true"]);
    expect(hclDiff(d.drift).keep).toEqual(['  schedule = "0 4 * * *"', "  paused   = true"]);
  });

  it("collapses long unchanged runs", () => {
    const lines: DiffLine[] = ["a", "b", "c", "d", "e", "f"].map((t) => ({ sign: " ", text: t }));
    lines.splice(5, 0, { sign: "+", text: "new" });
    expect(trimContext(lines, 1).map((l) => l.sign + l.text)).toEqual([" " + "  …", " e", "+new", " f"]);
  });
});

describe("same", () => {
  it("compares deeply, whatever the key order", () => {
    expect(same({ a: [1, { b: 2, c: 3 }] }, { a: [1, { c: 3, b: 2 }] })).toBe(true);
    expect(same({ a: [1] }, { a: [1, 2] })).toBe(false);
    expect(same({ a: undefined }, {})).toBe(true);
  });
});
