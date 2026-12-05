import { describe, expect, it } from "vitest";
import raw from "../../../pkg/gcp/console/catalog.json";
import {
  type Catalog, type HttpMethod, type Type, apiRoot, cellText, columns, createNeeds, createURL, displayName, fillPath, findType, idParam, isOutputOnly, itemParams, listNeeds,
  listURL, placeholders, referenceId, singular, countOf, referenceStart, resolve, typeLabel, typeTitle,
} from "./catalog";

const cat = raw as unknown as Catalog;
const type = (service: string, key: string) => {
  const f = findType(cat, service, key);
  if (!f) throw new Error(`no ${service} ${key}`);
  return f.type as Type & { methods: Record<string, HttpMethod> };
};

describe("paths", () => {
  it("fills placeholders, one escaped segment each, with the project", () => {
    const t = type("pubsub", "projects.topics");
    expect(placeholders(t.methods.get.path)).toEqual(["projectsId", "topicsId"]);
    expect(fillPath(t.methods.get.path, { topicsId: "a b/c" }, "my-project")).toBe("/v1/projects/my-project/topics/a%20b%2Fc");
    expect(() => fillPath(t.methods.get.path, {}, "my-project")).toThrow(/topicsId/);
  });
  it("finds the API root before the version", () => {
    expect(apiRoot("/storage/v1/b/{bucket}")).toBe("/storage/v1/");
    expect(apiRoot("/sql/v1beta4/projects/{project}/instances")).toBe("/sql/v1beta4/");
    expect(apiRoot("/v2/projects/{projectsId}/locations")).toBe("/v2/");
  });
  it("names the project in the query where the API wants it", () => {
    expect(listURL(type("storage", "buckets"), {}, "my-project")).toBe("/storage/v1/b?project=my-project");
    expect(listURL(type("pubsub", "projects.topics"), {}, "p", { pageToken: "x" })).toBe("/v1/projects/p/topics?pageToken=x");
  });
  it("knows which list params are locations", () => {
    expect(listNeeds(type("run", "projects.locations.services"))).toEqual({ params: ["locationsId"], locations: ["locationsId"] });
    expect(listNeeds(type("compute", "subnetworks"))).toEqual({ params: ["region"], locations: ["region"] });
    expect(listNeeds(type("storage", "objects"))).toEqual({ params: ["bucket"], locations: [] });
  });
  it("rewrites Monitoring's services onto projects", () => {
    expect(type("monitoring", "services").methods.list.path).toBe("/v3/projects/{projectsId}/services");
  });
});

describe("item identity", () => {
  it("reads params from a full resource name", () => {
    const t = type("run", "projects.locations.services");
    expect(itemParams(t, { name: "projects/p/locations/europe-west1/services/web" }, {})).toEqual({ projectsId: "p", locationsId: "europe-west1", servicesId: "web" });
    expect(idParam(t)).toBe("servicesId");
  });
  it("uses the parent's params and the item's own fields for short names", () => {
    expect(itemParams(type("storage", "objects"), { name: "a/b.txt", bucket: "bk" }, { bucket: "bk" })).toEqual({ bucket: "bk", object: "a/b.txt" });
    expect(itemParams(type("compute", "subnetworks"), { name: "sub-1", region: "https://x/regions/eu" }, { region: "europe-west1" }).subnetwork).toBe("sub-1");
    expect(itemParams(type("dns", "resourceRecordSets"), { name: "www.example.com.", type: "A" }, { managedZone: "z" })).toEqual({ managedZone: "z", name: "www.example.com.", type: "A" });
    expect(itemParams(type("dns", "changes"), { id: "3" }, { managedZone: "z" }).changeId).toBe("3");
    expect(itemParams(type("storage", "bucketAccessControls"), { entity: "allUsers", role: "READER" }, { bucket: "b" }).entity).toBe("allUsers");
  });
});

describe("schemas", () => {
  it("resolves refs and spots output-only fields", () => {
    const sub = cat.schemas.pubsub.Subscription;
    expect(isOutputOnly(sub.properties!.state)).toBe(true);
    expect(isOutputOnly(sub.properties!.ackDeadlineSeconds)).toBe(false);
    expect(resolve(cat, "pubsub", sub.properties!.pushConfig)?.id).toBe("PushConfig");
  });
  it("labels types as the docs panel shows them", () => {
    const sub = cat.schemas.pubsub.Subscription.properties!;
    expect(typeLabel(sub.labels)).toBe("map of string");
    expect(typeLabel(sub.pushConfig)).toBe("PushConfig");
    expect(typeLabel(sub.ackDeadlineSeconds)).toBe("integer");
  });
});

describe("tables", () => {
  it("picks short fields the items have, state and location first", () => {
    const items = [
      { name: "projects/p/topics/a", state: "ACTIVE", labels: { a: "b" }, messageRetentionDuration: "600s", location: "eu" },
      { name: "projects/p/topics/b", state: "ACTIVE", kmsKeyName: "x".repeat(200) },
    ];
    expect(columns(items)).toEqual(["state", "location", "messageRetentionDuration"]);
  });
  it("shows names and full-name values by their last part", () => {
    expect(displayName({ name: "projects/p/topics/orders" })).toBe("orders");
    expect(displayName({ id: 42 })).toBe("42");
    expect(cellText("projects/p/topics/orders")).toBe("orders");
    expect(cellText(true)).toBe("true");
    expect(typeTitle(type("kms", "projects.locations.keyRings.cryptoKeys"))).toBe("crypto keys");
  });
});

describe("creating", () => {
  it("asks for the ids a create call takes", () => {
    expect(createNeeds(type("pubsub", "projects.topics"), {})).toMatchObject({ method: "create", ids: ["topicsId"], nameInBody: false });
    expect(createNeeds(type("secretmanager", "projects.secrets"), {})).toMatchObject({ ids: [], queryIds: ["secretId"] });
    expect(createNeeds(type("run", "projects.locations.services"), {})).toMatchObject({ ids: ["locationsId"], queryIds: [], optionalIds: ["serviceId"] });
    expect(createNeeds(type("storage", "buckets"), {})).toMatchObject({ method: "insert", nameInBody: true });
    expect(createNeeds(type("compute", "networks"), {})).toMatchObject({ method: "insert", nameInBody: true });
  });
  it("builds the create URL with the project and the ids", () => {
    const t = type("secretmanager", "projects.secrets");
    expect(createURL(t, "create", {}, "p", { secretId: "db-password" })).toBe("/v1/projects/p/secrets?secretId=db-password");
    expect(createURL(type("storage", "buckets"), "insert", {}, "p", {})).toBe("/storage/v1/b?project=p");
  });
});

describe("BigQuery's references", () => {
  const datasets = findType(cat, "bigquery", "datasets")!.type;
  const tables = findType(cat, "bigquery", "tables")!.type;
  const dataset = { id: "p:sales", datasetReference: { projectId: "p", datasetId: "sales" } };
  const table = { id: "p:sales.orders", tableReference: { projectId: "p", datasetId: "sales", tableId: "orders" } };

  it("reads ids from references, not the colon ids", () => {
    expect(itemParams(datasets, dataset, {})).toMatchObject({ datasetsId: "sales" });
    expect(itemParams(tables, table, { projectsId: "p", datasetsId: "sales" })).toMatchObject({ datasetsId: "sales", tablesId: "orders" });
    expect(displayName(dataset)).toBe("sales");
    expect(displayName(table)).toBe("orders");
    expect(referenceId({ name: "x" }, "topicsId")).toBeUndefined();
  });

  it("starts a new one with its reference", () => {
    const props = (t: typeof datasets) => cat.schemas.bigquery[t.methods.insert.body ?? t.schema].properties ?? {};
    expect(referenceStart(datasets, props(datasets), {}, "p")).toEqual({ datasetReference: { projectId: "p", datasetId: "" } });
    expect(referenceStart(tables, props(tables), { datasetsId: "sales" }, "p")).toEqual({ tableReference: { projectId: "p", datasetId: "sales", tableId: "" } });
    const topics = findType(cat, "pubsub", "projects.topics")!.type;
    expect(referenceStart(topics, cat.schemas.pubsub[topics.schema].properties ?? {}, {}, "p")).toBeNull();
  });
});

describe("the catalog", () => {
  it("names every list's items field", () => {
    const missing = cat.services.flatMap((s) => s.types.filter((t) => !t.items).map((t) => `${s.name} ${t.key}`));
    expect(missing).toEqual([]);
  });
});

describe("counts", () => {
  it("names one resource in the singular", () => {
    expect(["indexes", "addresses", "policies", "target https proxies", "key rings", "snoozes", "aliases", "buses", "databases"].map(singular)).toEqual(["index", "address", "policy", "target https proxy", "key ring", "snooze", "alias", "bus", "database"]);
    const wf = type("workflows", "projects.locations.workflows");
    expect([countOf(0, wf), countOf(1, wf), countOf(2, wf)]).toEqual(["0 workflows", "1 workflow", "2 workflows"]);
  });
});
