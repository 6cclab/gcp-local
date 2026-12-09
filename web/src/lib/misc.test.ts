import { describe, expect, it } from "vitest";
import { chunks, docIdProblem, exportDocs, fromFields, importDocs, importSummary, newDocId, plural, toFields } from "./firestore";
import { duration, eventCall, httpPath, triggerKind } from "./invoke";
import { clock, message, resourceFilter, source, topSource, when, withSince } from "./logs";
import { containerLabel, inWindow, managedCounts, meter, perMinute, resourceCounts, size, sizeText, spark, uptime } from "./overview";
import { cardMatches, cloudHome, cloudOf, cloudWhere, opensInPlace, scopeCards, type CloudInfo } from "./cloud";
import { awsScope, gcpScope, href, parse, scopeLabel, type Route } from "./routes";
import { managedBy, serviceOf, snake, type TFResource } from "./terraform";
import { decodeText, encodeText, parsePairs } from "./text";
import { children, downloadName, importChildren, join, keyProblem, keys, nodePath } from "./rtdb";
import { errorMessage } from "../api";

describe("terraform", () => {
  const tf = (type: string, attributes: TFResource["attributes"]): TFResource => ({ address: `${type}.x`, dir: "/cfg", type, attributes });
  const rs = [
    tf("google_pubsub_topic", { id: "projects/p/topics/orders", name: "orders" }),
    tf("google_storage_bucket", { id: "p-uploads", name: "p-uploads", self_link: "https://www.googleapis.com/storage/v1/b/p-uploads" }),
    tf("google_sql_database_instance", { id: "orders", name: "orders" }),
    tf("google_dns_managed_zone", { id: "projects/p/managedZones/example-com", name: "example-com" }),
    tf("google_compute_network", { id: "projects/p/global/networks/default", self_link: "https://www.googleapis.com/compute/v1/projects/p/global/networks/default" }),
    tf("google_bigquery_table", { id: "projects/p/datasets/sales/tables/orders", table_id: "orders" }),
  ];
  it("maps resource types to services", () => {
    expect(serviceOf("google_cloud_run_v2_job")).toBe("run");
    expect(serviceOf("google_project_service")).toBe("");
    expect(serviceOf("google_bigquery_dataset")).toBe("bigquery");
  });
  it("matches resources by id, self link, or a short id on the right type", () => {
    expect(managedBy(rs, "pubsub", "topics", "/v1/projects/p/topics/orders", { name: "projects/p/topics/orders" })?.type).toBe("google_pubsub_topic");
    expect(managedBy(rs, "pubsub", "topics", "/v1/projects/p/topics/other", { name: "projects/p/topics/other" })).toBeUndefined();
    expect(managedBy(rs, "storage", "buckets", "/storage/v1/b/p-uploads", { name: "p-uploads" })?.type).toBe("google_storage_bucket");
    expect(managedBy(rs, "bigquery", "tables", "/bigquery/v2/projects/p/datasets/sales/tables/orders", { id: "p:sales.orders" })?.type).toBe("google_bigquery_table");
    expect(managedBy(rs, "dns", "managedZones", "/dns/v1/projects/p/managedZones/example-com", { name: "example-com" })).toBeDefined();
    expect(managedBy(rs, "compute", "networks", "/compute/v1/projects/p/global/networks/default", { selfLink: "http://localhost:9008/compute/v1/projects/p/global/networks/default" })).toBeDefined();
    expect(managedBy(rs, "sql", "instances", "/sql/v1beta4/projects/p/instances/orders", { name: "orders" })?.type).toBe("google_sql_database_instance");
    // A database named like the instance isn't the instance.
    expect(managedBy(rs, "sql", "databases", "/sql/v1beta4/projects/p/instances/orders/databases/orders", { name: "orders" })).toBeUndefined();
  });
  it("turns an API name into Terraform's", () => {
    expect(snake("ackDeadlineSeconds")).toBe("ack_deadline_seconds");
  });
});

describe("logs", () => {
  const e = { logName: "projects/p/logs/run.googleapis.com%2Fstdout", resource: { labels: { service_name: "record-order" } }, jsonPayload: { message: "order recorded", messageId: "15" }, timestamp: "2026-12-04T14:33:10Z" };
  it("names the source and writes the message on one line", () => {
    expect(source(e)).toBe("record-order");
    expect(source({ logName: "projects/p/logs/my%2Flog" })).toBe("my/log");
    expect(message(e)).toBe('order recorded {"messageId":"15"}');
    expect(message({ textPayload: "hello\n" })).toBe("hello");
    expect(message({ httpRequest: { requestMethod: "POST", requestUrl: "http://localhost:9003/p/eu/f/x?y=1", status: 204, latency: "0.012s" } })).toBe("POST 204 /p/eu/f/x?y=1 0.012s");
    expect(clock("nope")).toBe("");
  });
  it("bounds a filter in time and finds the busiest source", () => {
    const since = new Date("2026-12-04T14:00:00Z");
    expect(withSince("", since)).toBe('timestamp>="2026-12-04T14:00:00.000Z"');
    expect(withSince("severity>=ERROR OR x", since)).toBe('(severity>=ERROR OR x) AND timestamp>="2026-12-04T14:00:00.000Z"');
    expect(topSource([e, e, { logName: "projects/p/logs/a" }])).toBe("record-order");
  });
  it("filters a resource's entries by the labels gcp-local writes", () => {
    expect(resourceFilter("functions", "functions", "hello")).toBe('resource.labels.service_name="hello"');
    expect(resourceFilter("run", "jobs", "reindex")).toBe('resource.labels.job_name="reindex"');
    expect(resourceFilter("pubsub", "topics", "t")).toBe("");
  });
});

describe("overview", () => {
  const now = new Date("2026-12-04T15:00:00Z");
  it("draws steps from the lowest to the highest value", () => {
    expect(spark([1, 3], 10, 20)).toEqual({ line: "0.0,17.0 5.0,17.0 5.0,7.0 10.0,7.0", area: "0,20 0.0,17.0 5.0,17.0 5.0,7.0 10.0,7.0 10,20" });
    expect(spark([2, 2], 10, 20).line).toBe("0.0,17.0 5.0,17.0 5.0,17.0 10.0,17.0"); // flat stays flat
  });
  it("counts per minute, oldest first, and keeps samples in the window", () => {
    expect(perMinute(["2026-12-04T14:59:30Z", "2026-12-04T14:58:10Z", "2026-12-04T14:58:50Z", "2026-12-04T13:00:00Z"], 3, now)).toEqual([0, 2, 1]);
    const s = (at: string) => ({ at, containers: 0, memoryMB: 0, stateBytes: 0 });
    expect(inWindow([s("2026-12-04T14:40:00Z"), s("2026-12-04T14:50:00Z")], "15m", now)).toHaveLength(1);
    expect(inWindow([s("2026-12-04T10:00:00Z")], "start", now)).toHaveLength(1);
  });
  it("formats sizes and uptime", () => {
    expect(size(412_300_000)).toEqual({ value: "412", unit: "MB" });
    expect(sizeText(1_200_000_000)).toBe("1.2 GB");
    expect(sizeText(512)).toBe("512 B");
    expect(uptime(new Date("2026-12-04T12:46:00Z"), now)).toBe("2 h 14 min");
    expect(uptime(new Date("2026-12-04T14:59:20Z"), now)).toBe("40 s");
  });
  it("lights at least one meter segment for anything above zero", () => {
    expect(meter(1, 600).filter(Boolean)).toHaveLength(1);
    expect(meter(600, 600).filter(Boolean)).toHaveLength(10);
    expect(meter(0, 0).filter(Boolean)).toHaveLength(0);
  });
  it("counts resources per service from the summary", () => {
    const c = resourceCounts({ Buckets: { Rows: [1, 2] }, Topics: { Rows: [1] }, Subs: { Rows: [1, 2] }, Datastore: { Kinds: ["a"] }, SQL: { Rows: null } });
    expect(c).toMatchObject({ storage: 2, pubsub: 3, datastore: 1, sql: 0, redis: 0 });
  });
  it("names containers by what they run", () => {
    expect(containerLabel({ name: "gcp-local-fn-aeaa39ad-p-eu-f", kind: "function", labels: { "gcp-local.function": "projects/p/locations/eu/functions/record-order" }, memoryMB: 1 })).toBe("record-order");
    expect(containerLabel({ name: "gcp-local-firestore-aeaa39ad", kind: "firestore", memoryMB: 1 })).toBe("firestore");
    expect(containerLabel({ name: "gcp-local-sql-aeaa39ad-p-orders-db", kind: "sql", memoryMB: 1 })).toBe("p-orders-db");
  });
});

describe("routes", () => {
  const gcp = gcpScope("my-project");
  const aws = awsScope("000000000000", "us-east-1");
  it("round-trips every page through its URL, in a project scope", () => {
    const rs: Route[] = [
      { page: "overview", scope: gcp },
      { page: "logs", scope: gcp, filter: 'severity>=ERROR resource.labels.service_name="a b"' },
      { page: "terraform", scope: gcp },
      { page: "service", scope: gcp, service: "pubsub" },
      { page: "list", scope: gcp, service: "storage", type: "objects", params: { bucket: "b", prefix: "a/b/" } },
      { page: "new", scope: gcp, service: "pubsub", type: "projects.topics", params: {} },
      { page: "resource", scope: gcp, service: "storage", type: "objects", id: "dir/file name.txt", params: { bucket: "b" }, tab: "json" },
      { page: "resource", scope: gcp, service: "pubsub", type: "projects.topics", id: "new", params: {}, tab: "" },
      { page: "documents", scope: gcp, database: "(default)", path: "orders/1" },
      { page: "realtime", scope: gcp, instance: "", path: "users/u 1", key: "name" },
      { page: "realtime", scope: gcp, instance: "other-db", path: "", key: "" },
    ];
    for (const r of rs) {
      const u = new URL(href(r), "http://x");
      expect(u.pathname.startsWith("/_gcp-local/projects/my-project")).toBe(true);
      expect(parse(u.pathname, u.search)).toEqual(r);
    }
  });
  it("round-trips every page through its URL, in an account and region scope", () => {
    const rs: Route[] = [
      { page: "overview", scope: aws },
      { page: "logs", scope: aws, filter: "?ERROR ?Exception" },
      { page: "terraform", scope: aws },
      { page: "service", scope: aws, service: "sqs" },
      { page: "list", scope: aws, service: "s3", type: "objects", params: { Bucket: "docs" } },
      { page: "new", scope: aws, service: "sqs", type: "queues", params: {} },
      // AWS ids are URLs and ARNs, which have slashes and colons of their own.
      { page: "resource", scope: aws, service: "sqs", type: "queues", id: "http://localhost:4566/000000000000/jobs", params: {}, tab: "" },
      { page: "resource", scope: aws, service: "sns", type: "topics", id: "arn:aws:sns:us-east-1:000000000000:orders", params: {}, tab: "json" },
      { page: "resource", scope: awsScope("111122223333", "eu-west-1"), service: "s3", type: "objects", id: "dir/file name.txt", params: { Bucket: "docs" }, tab: "" },
    ];
    for (const r of rs) {
      const u = new URL(href(r), "http://x");
      expect(u.pathname.startsWith("/_aws-local/accounts/")).toBe(true);
      expect(parse(u.pathname, u.search)).toEqual(r);
    }
    expect(href({ page: "overview", scope: aws })).toBe("/_aws-local/accounts/000000000000/regions/us-east-1");
    expect(href({ page: "resource", scope: aws, service: "sns", type: "topics", id: "arn:aws:sns:us-east-1:000000000000:t", params: {}, tab: "" })).toBe(
      "/_aws-local/accounts/000000000000/regions/us-east-1/sns/topics/arn%3Aaws%3Asns%3Aus-east-1%3A000000000000%3At",
    );
  });
  it("reads the cloud from the URL's prefix", () => {
    expect(cloudOf("/_aws-local/accounts/1/regions/r")).toBe("aws");
    expect(cloudOf("/_aws-local")).toBe("aws");
    expect(cloudOf("/_gcp-local/projects/p")).toBe("gcp");
    expect(cloudOf("/_aws-localish/x")).toBe("gcp");
  });
  it("sends anything else to home or not found, in the URL's cloud", () => {
    expect(parse("/_gcp-local/", "")).toEqual({ page: "home", cloud: "gcp" });
    expect(parse("/_aws-local/", "")).toEqual({ page: "home", cloud: "aws" });
    expect(parse("/_gcp-local/nope", "")).toEqual({ page: "notfound", cloud: "gcp" });
    expect(parse("/_aws-local/projects/p", "")).toEqual({ page: "notfound", cloud: "aws" });
    expect(parse("/_gcp-local/accounts/1/regions/r", "")).toEqual({ page: "notfound", cloud: "gcp" });
    expect(parse("/_aws-local/accounts/1/regions", "")).toEqual({ page: "notfound", cloud: "aws" });
  });
  it("keeps documents to GCP", () => {
    expect(parse("/_aws-local/accounts/1/regions/us-east-1/firestore/documents", "")).toEqual({ page: "list", scope: awsScope("1", "us-east-1"), service: "firestore", type: "documents", params: {} });
  });
  it("labels a scope for the top bar", () => {
    expect(scopeLabel(gcp)).toBe("my-project");
    expect(scopeLabel(aws)).toBe("000000000000 · us-east-1");
  });
});

describe("firestore values", () => {
  it("converts typed values to JSON and back", () => {
    const fields = toFields({ n: 3, x: 1.5, s: "a", b: true, z: null, list: [1, "two"], m: { k: "v" } });
    expect(fields.n).toEqual({ integerValue: "3" });
    expect(fields.x).toEqual({ doubleValue: 1.5 });
    expect(fromFields(fields)).toEqual({ n: 3, x: 1.5, s: "a", b: true, z: null, list: [1, "two"], m: { k: "v" } });
    expect(fromFields({ t: { timestampValue: "2026-12-04T00:00:00Z" }, g: { geoPointValue: { latitude: 1, longitude: 2 } } })).toEqual({ t: "2026-12-04T00:00:00Z", g: { latitude: 1, longitude: 2 } });
  });
});

describe("firestore import", () => {
  const ids = () => { let n = 0; return () => `new${++n}`; };
  it("reads an object keyed by document ID", () => {
    expect(importDocs({ a: { n: 1 }, b: {} }, ids())).toEqual([["a", { n: 1 }], ["b", {}]]);
  });
  it("gives an array's documents new IDs", () => {
    expect(importDocs([{ n: 1 }, { n: 2 }], ids())).toEqual([["new1", { n: 1 }], ["new2", { n: 2 }]]);
  });
  it("says what's wrong with a file it can't import", () => {
    expect(() => importDocs("x", ids())).toThrow("an object keyed by document ID, or an array");
    expect(() => importDocs(null, ids())).toThrow("an object keyed by document ID, or an array");
    expect(() => importDocs([], ids())).toThrow("no documents");
    expect(() => importDocs({ a: [1] }, ids())).toThrow('Document "a" isn\'t a JSON object.');
    expect(() => importDocs([{}, 3], ids())).toThrow("Item 2 isn't a JSON object.");
    expect(() => importDocs({ "a/b": {} }, ids())).toThrow("can't contain a slash");
  });
  it("checks document IDs", () => {
    expect(docIdProblem("order-1")).toBe("");
    expect(docIdProblem("")).toMatch("empty");
    expect(docIdProblem("..")).toMatch("isn't allowed");
    expect(docIdProblem("__name__")).toMatch("reserved");
    expect(docIdProblem("_x_")).toBe("");
  });
  it("exports the shape it imports", () => {
    const docs = [{ name: "projects/p/databases/(default)/documents/orders/1041", fields: toFields({ n: 3, m: { k: "v" } }) }, { name: "projects/p/databases/(default)/documents/orders/1042" }];
    const out = exportDocs(docs);
    expect(out).toEqual({ "1041": { n: 3, m: { k: "v" } }, "1042": {} });
    expect(importDocs(out, ids())).toEqual([["1041", { n: 3, m: { k: "v" } }], ["1042", {}]]);
  });
  it("makes 20-character IDs from the alphabet", () => {
    expect(newDocId((n) => new Uint8Array(n).map((_, i) => i))).toBe("ABCDEFGHIJKLMNOPQRST");
    expect(newDocId()).toMatch(/^[A-Za-z0-9]{20}$/);
  });
  it("sums up a file for the dialog", () => {
    const obj = { "1041": {}, "1052": {} };
    expect(importSummary(obj, importDocs(obj, ids()))).toBe("keyed by ID, 1041 to 1052");
    expect(importSummary({ a: {} }, [["a", {}]])).toBe("keyed by ID: a");
    expect(importSummary([{}], [["new1", {}]])).toBe("given new IDs");
    expect(plural(1)).toBe("1 document");
    expect(plural(12)).toBe("12 documents");
  });
  it("splits writes into runs", () => {
    expect(chunks([1, 2, 3, 4, 5], 2)).toEqual([[1, 2], [3, 4], [5]]);
    expect(chunks([], 500)).toEqual([]);
  });
});

describe("cloud picker", () => {
  const gcp: CloudInfo = { name: "gcp", title: "GCP", current: true, running: true, url: "http://localhost:9000/_gcp-local/", command: "stackyard gcp start", scopes: { projects: ["analytics dev", "my-project"], default: "my-project" } };
  const aws: CloudInfo = { name: "aws", title: "AWS", current: false, running: true, url: "http://localhost:4566/_aws-local/", command: "stackyard aws start", scopes: { accounts: ["000000000000", "111122223333"], defaultAccount: "000000000000", defaultRegion: "eu-west-1" } };
  it("makes a card for each project, linking to its overview", () => {
    expect(scopeCards(gcp)).toEqual([
      { name: "analytics dev", sub: "project", isDefault: false, href: "http://localhost:9000/_gcp-local/projects/analytics%20dev" },
      { name: "my-project", sub: "default project", isDefault: true, href: "http://localhost:9000/_gcp-local/projects/my-project" },
    ]);
  });
  it("opens each account in its console's default region", () => {
    expect(scopeCards(aws).map((c) => [c.sub, c.href])).toEqual([
      ["default account · eu-west-1", "http://localhost:4566/_aws-local/accounts/000000000000/regions/eu-west-1"],
      ["eu-west-1", "http://localhost:4566/_aws-local/accounts/111122223333/regions/eu-west-1"],
    ]);
  });
  it("has no cards for a cloud that isn't running, or didn't list its scopes", () => {
    expect(scopeCards({ ...aws, running: false, url: undefined, scopes: undefined })).toEqual([]);
    expect(scopeCards({ ...aws, scopes: undefined })).toEqual([]);
  });
  it("switches to a cloud's default project or account, else its console", () => {
    expect(cloudHome(aws)).toBe("http://localhost:4566/_aws-local/accounts/000000000000/regions/eu-west-1");
    expect(cloudHome(gcp)).toBe("http://localhost:9000/_gcp-local/projects/my-project");
    expect(cloudHome({ ...aws, scopes: undefined })).toBe("http://localhost:4566/_aws-local/");
  });
  it("searches names and what's under them", () => {
    const [dev, mine] = scopeCards(gcp);
    expect(cardMatches(dev, "")).toBe(true);
    expect(cardMatches(dev, " ANALYTICS ")).toBe(true);
    expect(cardMatches(mine, "default")).toBe(true);
    expect(cardMatches(dev, "default")).toBe(false);
  });
  it("says what runs a cloud and where", () => {
    expect(cloudWhere(aws)).toBe("aws-local · localhost:4566");
    expect(cloudWhere({ name: "aws", url: undefined })).toBe("aws-local");
  });
});

describe("realtime database", () => {
  it("builds a node's REST path, the root included", () => {
    expect(nodePath("my-project", "")).toBe("/.json?ns=my-project");
    expect(nodePath("my-project", "/users/u 1/")).toBe("/users/u%201.json?ns=my-project");
    expect(nodePath("db", "users", { orderBy: '"$key"', limitToFirst: "301" })).toBe("/users.json?ns=db&orderBy=%22%24key%22&limitToFirst=301");
    expect(join("", "users")).toBe("users");
    expect(join("users", "u_1")).toBe("users/u_1");
  });
  it("lists a node's children by key, with a preview and a count", () => {
    expect(children({ b: { x: 1, y: { z: 2 } }, a: "hi", c: 0, d: false })).toEqual([
      { key: "a", preview: '"hi"', count: null },
      { key: "b", preview: '{"x":1,"y":{"z":2}}', count: 2 },
      { key: "c", preview: "0", count: null },
      { key: "d", preview: "false", count: null },
    ]);
    expect(children(null)).toEqual([]);
    expect(children("a value")).toEqual([]);
    expect(keys(1)).toBe("1 key");
    expect(keys(4)).toBe("4 keys");
  });
  it("refuses keys the database refuses", () => {
    for (const k of ["a.b", "a$", "a#", "a[0]", "a/b", "tab\there"]) expect(keyProblem(k)).toMatch("a character keys can't have");
    expect(keyProblem("")).toMatch("empty");
    expect(keyProblem("x".repeat(769))).toMatch("768 bytes");
    expect(keyProblem("u_1041-é")).toBe("");
  });
  it("reads a file's keys as children, and says what's wrong with one it can't", () => {
    expect(importChildren({ u_1: { name: "Ada" }, n: 3 })).toEqual({ u_1: { name: "Ada" }, n: 3 });
    expect(() => importChildren([1, 2])).toThrow("needs a JSON object");
    expect(() => importChildren("x")).toThrow("needs a JSON object");
    expect(() => importChildren({})).toThrow("no keys");
    expect(() => importChildren({ "a.b": 1 })).toThrow('"a.b" has a character');
  });
  it("names a download after the database and the path", () => {
    expect(downloadName("my-project", "")).toBe("my-project.json");
    expect(downloadName("my-project", "users/u_1")).toBe("my-project-users-u_1.json");
  });
  it("reads the database's error shape as well as Google's", async () => {
    expect(await errorMessage(new Response('{"error":"Permission denied"}', { status: 401 }))).toBe("Permission denied");
    expect(await errorMessage(new Response('{"error":{"message":"Not found"}}', { status: 404 }))).toBe("Not found");
    expect(await errorMessage(new Response("plain", { status: 500 }))).toBe("plain");
  });
});

describe("invoke", () => {
  const now = new Date("2026-12-04T14:33:10Z");
  const name = "projects/p/locations/eu/functions/record-order";
  it("tells triggers apart", () => {
    expect(triggerKind({})).toBe("http");
    expect(triggerKind({ eventTrigger: { pubsubTopic: "projects/p/topics/orders", eventType: "google.cloud.pubsub.topic.v1.messagePublished" } })).toBe("pubsub");
    expect(triggerKind({ eventTrigger: { eventType: "google.cloud.storage.object.v1.finalized" } })).toBe("storage");
    expect(triggerKind({ eventTrigger: { eventType: "google.cloud.firestore.document.v1.written" } })).toBe("firestore");
  });
  it("sends a Pub/Sub event as the push the plumbing receives", () => {
    const c = eventCall(name, { eventTrigger: { pubsubTopic: "projects/p/topics/orders" } }, '{"a":1}', "region=eu", "15", now);
    expect(c.path).toBe(`/_eventarc/${name}`);
    const body = JSON.parse(c.body);
    expect(body.subscription).toBe("projects/p/subscriptions/gcp-local-console");
    expect(body.message).toEqual({ messageId: "15", publishTime: "2026-12-04T14:33:10.000Z", data: encodeText('{"a":1}'), attributes: { region: "eu" } });
  });
  it("sends a Cloud Storage event as a bucket notification", () => {
    const c = eventCall(name, { eventTrigger: { eventType: "google.cloud.storage.object.v1.deleted", eventFilters: [{ attribute: "bucket", value: "up" }] } }, "in/a.txt", "", "1", now);
    const m = JSON.parse(c.body).message;
    expect(m.attributes).toMatchObject({ eventType: "OBJECT_DELETE", bucketId: "up", objectId: "in/a.txt" });
    expect(JSON.parse(decodeText(m.data)!)).toMatchObject({ bucket: "up", name: "in/a.txt" });
  });
  it("builds HTTP paths and durations", () => {
    expect(httpPath("http://localhost:9003/p/eu/hello", "")).toBe("/p/eu/hello/");
    expect(httpPath("http://localhost:9003/p/eu/hello/", "print?x=1")).toBe("/p/eu/hello/print?x=1");
    expect(duration(312.4)).toBe("312 ms");
    expect(duration(2400)).toBe("2.4 s");
  });
});

describe("text", () => {
  it("round-trips UTF-8 through base64 and spots binary", () => {
    expect(decodeText(encodeText("olá €"))).toBe("olá €");
    expect(decodeText(btoa(String.fromCharCode(0xff, 0xfe)))).toBeNull();
    expect(parsePairs("a=1, b = two ,c")).toEqual({ a: "1", b: "two", c: "" });
  });
});

describe("terraform counts on the overview", () => {
  it("counts the listed resources Terraform manages, not every Terraform resource", () => {
    const summary = { Buckets: { Rows: [{ Name: "p-uploads" }, { Name: "scratch" }, { Name: "uploads" }] }, Topics: { Rows: [{ name: "projects/p/topics/orders" }] }, Subs: { Rows: [] }, Accounts: { Rows: [{ Email: "app@p.iam.gserviceaccount.com" }] } };
    const tf = [
      { type: "google_storage_bucket", attributes: { id: "p-uploads", name: "p-uploads" } },
      { type: "google_storage_bucket_iam_member", attributes: { id: "b/p-uploads/roles/x" } },
      { type: "google_storage_bucket_object", attributes: { id: "p-uploads-a.txt", name: "a.txt" } },
      { type: "google_pubsub_topic", attributes: { id: "projects/p/topics/orders" } },
      { type: "google_service_account", attributes: { id: "projects/p/serviceAccounts/app@p.iam.gserviceaccount.com", email: "app@p.iam.gserviceaccount.com" } },
    ];
    expect(managedCounts(summary, tf, serviceOf)).toMatchObject({ storage: 1, pubsub: 1, iam: 1, sql: 0 });
  });
});

describe("when", () => {
  it("gives the date and time of an incident's timestamps", () => {
    const t = when("2026-12-04T17:05:09Z");
    expect(t).toMatch(/4 Dec/);
    expect(t).toMatch(/\d\d:\d\d:\d\d/);
  });
  it("shows nothing for Go's zero time or a bad value", () => {
    expect(when("0001-01-01T00:00:00Z")).toBe("");
    expect(when("")).toBe("");
    expect(when("nonsense")).toBe("");
  });
});

describe("opensInPlace", () => {
  const here = { origin: "http://localhost:9500", pathname: "/_gcp-local/projects/p" };
  it("opens this cloud's pages without a reload", () => {
    expect(opensInPlace(new URL("http://localhost:9500/_gcp-local/projects/q"), here)).toBe(true);
  });
  it("reloads for another cloud, even on the same address", () => {
    expect(opensInPlace(new URL("http://localhost:9500/_aws-local/accounts/000000000000/regions/us-east-1"), here)).toBe(false);
  });
  it("reloads for another address", () => {
    expect(opensInPlace(new URL("http://localhost:9000/_gcp-local/projects/q"), here)).toBe(false);
  });
});
