import { describe, expect, it } from "vitest";
import { drift, hclDiff, liveDrift, same, trimContext, type DiffLine, type TFResource } from "./terraform";

import { diffLists } from "./terraformLists";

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

  it("ignores unmapped fields and values that already match the state", () => {
    const r = tf("google_pubsub_topic", { labels: { a: "1" }, message_retention_duration: "600s" });
    const d = drift(r, ["labels", "messageRetentionDuration", "kmsKeyName"], { labels: { a: "1" }, messageRetentionDuration: "900s", kmsKeyName: "k" }, { labels: { a: "0" }, messageRetentionDuration: "600s" });
    expect(d.drift.map((x) => x.field)).toEqual(["messageRetentionDuration"]);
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

describe("list identities", () => {
  const range = (rangeName: string, ipCidrRange: string) => ({ rangeName, ipCidrRange });
  const pods = range("pods", "10.20.0.0/16");
  const services = range("services", "10.30.0.0/20");
  const r: TFResource = {
    ...tf("google_compute_subnetwork", {
      secondary_ip_range: [
        { range_name: pods.rangeName, ip_cidr_range: pods.ipCidrRange, computed_field: "preserve" },
        { range_name: services.rangeName, ip_cidr_range: services.ipCidrRange },
      ],
    }),
    schema: {
      block_types: {
        secondary_ip_range: {
          nesting_mode: "list",
          block: { attributes: { range_name: {}, ip_cidr_range: {}, computed_field: { computed: true } } },
        },
      },
    },
  };

  it("reports added, removed, and changed elements while matching a reorder", () => {
    const key = (value: unknown) => (value as typeof pods).rangeName;
    const added = range("nodes", "10.40.0.0/20");
    const changed = { ...pods, ipCidrRange: "10.50.0.0/16" };
    expect(diffLists([pods, services], [services, pods], same, key)).toMatchObject({ added: [], removed: [], changed: [] });
    expect(diffLists([services, pods], [changed, added], same, key)).toMatchObject({
      added: [1], removed: [0], changed: [{ before: 1, after: 0 }],
    });
    expect(diffLists(["a", "b"], ["b", "a"], same).changed).toHaveLength(2);
  });

  it("uses provider block names and keeps unchanged entries in state order", () => {
    const before = { secondaryIpRanges: [services, pods] };
    expect(liveDrift(r, before)).toEqual([]);
    expect(drift(r, ["secondaryIpRanges"], { secondaryIpRanges: [pods, services] }, before).drift).toEqual([]);
    const result = liveDrift(r, { secondaryIpRanges: [services, { ...pods, ipCidrRange: "10.40.0.0/16" }] });
    expect(result[0]).toMatchObject({
      field: "secondaryIpRanges",
      attribute: "secondary_ip_range",
      keep: [
        { range_name: "pods", ip_cidr_range: "10.40.0.0/16", computed_field: "preserve" },
        { range_name: "services", ip_cidr_range: "10.30.0.0/20" },
      ],
    });
    expect(liveDrift(r, { secondaryIpRanges: [services] })[0].keep).toEqual([{ range_name: "services", ip_cidr_range: "10.30.0.0/20" }]);
    expect(liveDrift(r, {})[0].keep).toEqual([]);
  });

  it("matches lifecycle rules by action and condition and firewall rules by protocol", () => {
    const bucket = tf("google_storage_bucket", {
      lifecycle_rule: [
        { action: [{ type: "Delete", storage_class: "" }], condition: [{ with_state: "ARCHIVED", age: 30 }] },
        { action: [{ type: "Delete", storage_class: "" }], condition: [{ with_state: "ANY", age: 90 }] },
      ],
    });
    expect(liveDrift(bucket, { lifecycle: { rule: [
      { action: { type: "Delete" }, condition: { age: 90 } },
      { action: { type: "Delete" }, condition: { age: 30, isLive: false } },
    ] } })).toEqual([]);

    const firewall = tf("google_compute_firewall", {
      allow: [{ protocol: "tcp", ports: ["22"] }, { protocol: "udp", ports: ["53"] }],
    });
    const udp = { IPProtocol: "udp", ports: ["53"] };
    const tcp = { IPProtocol: "tcp", ports: ["22"] };
    expect(liveDrift(firewall, { allowed: [udp, tcp] })).toEqual([]);
    expect(liveDrift(firewall, { allowed: [udp, { ...tcp, ports: ["443"] }] })[0].keep).toEqual([
      { protocol: "tcp", ports: ["443"] }, { protocol: "udp", ports: ["53"] },
    ]);
  });

  it("matches Cloud Run env vars and IAM bindings independently of list order", () => {
    const run = tf("google_cloud_run_v2_service", {
      template: [{ containers: [{ env: [{ name: "A", value: "1" }, { name: "B", value: "2" }] }] }],
    });
    expect(liveDrift(run, { template: { containers: [{ env: [{ name: "B", value: "2" }, { name: "A", value: "1" }] }] } })).toEqual([]);
    const bindings = [{ role: "roles/viewer", members: ["user:a"] }, { role: "roles/editor", members: ["user:b"] }];
    expect(liveDrift(tf("google_project_iam_policy", { bindings }), { bindings: [...bindings].reverse() })).toEqual([]);
  });
});

describe("live drift value normalization", () => {
  it("treats null and an empty map or list as the same value", () => {
    expect(liveDrift(tf("google_pubsub_topic", { labels: null }), { labels: {} })).toEqual([]);
    expect(liveDrift(tf("google_pubsub_topic", { labels: {} }), {})).toEqual([]);
    expect(liveDrift(tf("google_compute_subnetwork", { secondary_ip_range: null }), { secondaryIpRanges: [] })).toEqual([]);
    expect(liveDrift(tf("google_pubsub_topic", { labels: null }), { labels: { team: "x" } })).toHaveLength(1);
  });

  it("ignores the API's opaque ID and an unconfigured subnet logging block", () => {
    const r: TFResource = {
      ...tf("google_compute_subnetwork", { id: "projects/demo/regions/r/subnetworks/s", log_config: [] }),
      schema: {
        attributes: { id: { optional: true, computed: true } },
        block_types: { log_config: { nesting_mode: "list", block: { attributes: { aggregation_interval: {} } } } },
      },
    };
    expect(liveDrift(r, { id: "1234", logConfig: { enable: false } })).toEqual([]);
  });

  it("honors sensitive state paths and provider-level labels", () => {
    const r: TFResource = {
      ...tf("google_pubsub_topic", {
        labels: { team: "web" },
        effective_labels: { team: "web", "goog-terraform-provisioned": "true" },
      }),
      sensitive_paths: [["labels", "secret"]],
    };
    const api = { labels: { team: "web", "goog-terraform-provisioned": "true", secret: "ignored" } };
    expect(liveDrift(r, api)).toEqual([]);
    expect(liveDrift(r, { labels: { ...api.labels, team: "ops" } })[0].keep).toEqual({ team: "ops" });
  });

  it("compares durations and resource references without losing project identity", () => {
    const r = tf("google_compute_subnetwork", {
      network: "projects/demo/global/networks/main",
      timeout: 3600,
    });
    expect(liveDrift(r, { network: "https://www.googleapis.com/compute/v1/projects/demo/global/networks/main", timeout: "3600s" })).toEqual([]);
    expect(liveDrift(r, { network: "main" })).toEqual([]);
    expect(liveDrift(r, { network: "projects/other/global/networks/main", timeout: "7200s" }).map((d) => d.keep))
      .toEqual(["projects/other/global/networks/main", 7200]);
  });

  it("compares AWS aliases and tag maps, including removal", () => {
    const r = tf("aws_sqs_queue", { visibility_timeout_seconds: 30, tags: { Cost_Center: "12", env: "dev" } });
    const tags = [{ Key: "env", Value: "dev" }, { Key: "Cost_Center", Value: "12" }];
    expect(liveDrift(r, { VisibilityTimeout: "30", Tags: tags })).toEqual([]);
    expect(liveDrift(r, { VisibilityTimeout: "31", Tags: tags.slice(1) }).map((d) => d.keep))
      .toEqual([{ Cost_Center: "12" }, 31]);
  });

  it("compares EC2 security group rules in Terraform shape", () => {
    const r = tf("aws_security_group", {
      ingress: [{ protocol: "tcp", from_port: 443, to_port: 443, description: "", cidr_blocks: ["10.0.0.0/8"] }],
    });
    const permission = { IpProtocol: "tcp", FromPort: 443, ToPort: 443, IpRanges: [{ CidrIp: "10.0.0.0/8" }] };
    expect(liveDrift(r, { IpPermissions: [permission] })).toEqual([]);
    expect(liveDrift(r, { IpPermissions: [{ ...permission, IpRanges: [{ CidrIp: "10.0.0.0/8", Description: "HTTPS" }] }] })[0].keep)
      .toEqual([{ protocol: "tcp", from_port: 443, to_port: 443, description: "HTTPS", cidr_blocks: ["10.0.0.0/8"] }]);
  });

  it("ignores API-only, computed-only, sensitive and unavailable fields", () => {
    const r: TFResource = {
      ...tf("aws_ssm_parameter", { name: "example", version: 1, password: "omit from API", description: "before" }),
      schema: { attributes: {
        name: { required: true }, version: { computed: true }, password: { optional: true },
        value: { sensitive: true }, write_only: { write_only: true }, description: { computed: true, optional: true },
      } },
    };
    const api = { Name: "example", Version: 2, ApiOnly: "ignore", Value: "secret", WriteOnly: "ignore" };
    expect(liveDrift(r, api)).toEqual([]);
    expect(liveDrift(r, { ...api, Description: "after" })[0]).toMatchObject({ attribute: "description", keep: "after" });
  });
});
