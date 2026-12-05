import { describe, expect, it } from "vitest";
import raw from "../../../pkg/aws/console/catalog.json";
import { canChange, createCall, createStart, deleteCall, describe as describeItem, getCall, itemName, listCall, listed, resourceOf, saveCalls, shortId, shown } from "./aws";
import { type Catalog, columns, createNeeds, findType, http, idParam, isAws, isOp, itemParams, listNeeds, resolve, type Type } from "./catalog";
import { changedFields, validate } from "./edit";
import { awsTypeOf, drift, flattenAttributes, hclDiff, managedByAws, serviceOf, type TFResource } from "./terraform";

const cat = raw as unknown as Catalog;
const type = (service: string, key: string): Type => {
  const f = findType(cat, service, key);
  if (!f) throw new Error(`no ${service} ${key}`);
  return f.type;
};

describe("the {op} method kind", () => {
  it("tells operations from HTTP calls, and AWS types from GCP's", () => {
    const queues = type("sqs", "queues");
    expect(isOp(queues.methods.list)).toBe(true);
    expect(http(queues.methods.list)).toBeUndefined();
    expect(isAws(queues)).toBe(true);
    expect(isOp({ http: "GET", path: "/v1/x" })).toBe(false);
    expect(http({ http: "GET", path: "/v1/x" })?.path).toBe("/v1/x");
    expect(isAws({ key: "topics", name: "topics", parent: "", schema: "Topic", items: "topics", methods: {} })).toBe(false);
  });
  it("names a resource by its id member, through the same helpers GCP's types use", () => {
    expect(idParam(type("sqs", "queues"))).toBe("QueueUrl");
    expect(itemParams(type("s3", "buckets"), { Name: "docs", CreationDate: "x" }, {})).toEqual({ Bucket: "docs" });
    expect(itemParams(type("s3", "objects"), { Key: "a/b.txt" }, { Bucket: "docs" })).toEqual({ Bucket: "docs", Key: "a/b.txt" });
    expect(itemParams(type("sqs", "queues"), { QueueUrl: "http://h/0/jobs" }, {})).toEqual({ QueueUrl: "http://h/0/jobs" });
    expect(listNeeds(type("sqs", "queues"))).toEqual({ params: [], locations: [] });
    expect(createNeeds(type("sqs", "queues"), {})).toMatchObject({ method: "create", ids: [] });
    expect(createNeeds(type("iam", "policies"), {})).toMatchObject({ method: "create" });
  });
});

describe("listing", () => {
  it("builds a page's call from the type's defaults, the parent's ids and the token", () => {
    expect(listCall(type("sqs", "queues"), {})).toEqual({ op: "ListQueues", body: {} });
    expect(listCall(type("s3", "objects"), { Bucket: "docs" }, "tok")).toEqual({ op: "ListObjectsV2", body: { Bucket: "docs", ContinuationToken: "tok" } });
    expect(listCall(type("dynamodb", "tables"), {}, "orders").body).toEqual({ ExclusiveStartTableName: "orders" });
    expect(listCall(type("iam", "roles"), {}, "m").body).toEqual({ Marker: "m" });
  });
  it("turns a list of ids into items, and reads the next token", () => {
    expect(listed(type("sqs", "queues"), { QueueUrls: ["http://h/0/a", "http://h/0/b"], NextToken: "n" })).toEqual({
      items: [{ QueueUrl: "http://h/0/a" }, { QueueUrl: "http://h/0/b" }],
      next: "n",
    });
    expect(listed(type("dynamodb", "tables"), { TableNames: ["t"], LastEvaluatedTableName: "t" })).toEqual({ items: [{ TableName: "t" }], next: "t" });
    expect(listed(type("s3", "buckets"), { Buckets: [{ Name: "docs" }] })).toEqual({ items: [{ Name: "docs" }], next: "" });
    expect(listed(type("s3", "objects"), {})).toEqual({ items: [], next: "" });
  });
  it("shortens ids for display", () => {
    expect(itemName(type("sqs", "queues"), { QueueUrl: "http://localhost:4566/000000000000/jobs" })).toBe("jobs");
    expect(itemName(type("sns", "topics"), { TopicArn: "arn:aws:sns:us-east-1:000000000000:orders" })).toBe("orders");
    expect(itemName(type("iam", "policies"), { Arn: "arn:aws:iam::000000000000:policy/deploy/ci" })).toBe("ci");
    expect(itemName(type("s3", "objects"), { Key: "a/b.txt" })).toBe("a/b.txt");
  });
  it("leaves the id out of the columns it would repeat", () => {
    const items = [{ QueueUrl: "http://h/0/a", Region: "us-east-1" }];
    expect(columns(items, 4, ["QueueUrl"])).toEqual(["Region"]);
  });
});

describe("reading and deleting", () => {
  it("sets what a get needs besides the id", () => {
    expect(getCall(type("sqs", "queues"), { QueueUrl: "u" })).toEqual({ op: "GetQueueAttributes", body: { AttributeNames: ["All"], QueueUrl: "u" } });
    expect(getCall(type("s3", "objects"), { Bucket: "b", Key: "k" })).toEqual({ op: "HeadObject", body: { Bucket: "b", Key: "k" } });
    expect(getCall(type("logs", "groups"), { logGroupName: "g" })).toBeUndefined();
  });
  it("unwraps the resource and drops response metadata", () => {
    expect(resourceOf(type("iam", "roles"), { Role: { RoleName: "r", Arn: "a" }, ResponseMetadata: { RequestId: "1" } })).toEqual({ RoleName: "r", Arn: "a" });
    expect(resourceOf(type("sqs", "queues"), { Attributes: { DelaySeconds: "0" }, ResponseMetadata: {} })).toEqual({ Attributes: { DelaySeconds: "0" } });
  });
  it("deletes with the type's defaults", () => {
    expect(deleteCall(type("secretsmanager", "secrets"), { SecretId: "db" })).toEqual({ op: "DeleteSecret", body: { ForceDeleteWithoutRecovery: true, SecretId: "db" } });
    expect(deleteCall(type("kms", "keys"), { KeyId: "k" }).body).toEqual({ PendingWindowInDays: 7, KeyId: "k" });
  });
});

describe("saving an edit", () => {
  it("sends a map's changed entries only, with the id", () => {
    const before = { Attributes: { VisibilityTimeout: "30", DelaySeconds: "0", QueueArn: "arn" } };
    const after = { Attributes: { VisibilityTimeout: "60", DelaySeconds: "0", QueueArn: "arn" } };
    expect(saveCalls(cat, "sqs", type("sqs", "queues"), before, after, { QueueUrl: "u" })).toEqual([
      { op: "SetQueueAttributes", body: { QueueUrl: "u", Attributes: { VisibilityTimeout: "60" } } },
    ]);
  });
  it("puts a field in the structure that holds it", () => {
    expect(saveCalls(cat, "s3", type("s3", "buckets"), {}, { Status: "Enabled" }, { Bucket: "docs" })).toEqual([
      { op: "PutBucketVersioning", body: { Bucket: "docs", VersioningConfiguration: { Status: "Enabled" } } },
    ]);
  });
  it("sets one attribute per call where the service takes one at a time", () => {
    const before = { Attributes: { DisplayName: "a", Policy: "{}", TopicArn: "t" } };
    const after = { Attributes: { DisplayName: "b", Policy: '{"x":1}', TopicArn: "t" } };
    const calls = saveCalls(cat, "sns", type("sns", "topics"), before, after, { TopicArn: "t" });
    expect(calls.map((c) => c.body)).toEqual([
      { TopicArn: "t", AttributeName: "DisplayName", AttributeValue: "b" },
      { TopicArn: "t", AttributeName: "Policy", AttributeValue: '{"x":1}' },
    ]);
  });
  it("replaces a resource an operation named Put* replaces, with what it keeps", () => {
    const before = { Name: "p", Type: "String", Value: "1", Version: 3, ARN: "arn" };
    const calls = saveCalls(cat, "ssm", type("ssm", "parameters"), before, { ...before, Value: "2" }, { Name: "p" });
    expect(calls).toEqual([{ op: "PutParameter", body: { Overwrite: true, Name: "p", Type: "String", Value: "2" } }]);
  });
  it("saves nothing without a change, and says why a field can't be saved", () => {
    expect(saveCalls(cat, "sqs", type("sqs", "queues"), { Attributes: {} }, { Attributes: {} }, { QueueUrl: "u" })).toEqual([]);
    expect(() => saveCalls(cat, "kms", type("kms", "keys"), { Description: "a", KeyState: "Enabled" }, { Description: "a", KeyState: "Disabled" }, { KeyId: "k" })).toThrow(/KeyState can't be changed here. UpdateKeyDescription doesn't take it/);
    expect(() => saveCalls(cat, "firehose", type("firehose", "streams"), { a: 1 }, { a: 2 }, { DeliveryStreamName: "s" })).toThrow(/can't be changed here/);
  });
  it("knows which fields an edit can reach", () => {
    expect(canChange(cat, "kms", type("kms", "keys"), "Description")).toBe(true);
    expect(canChange(cat, "kms", type("kms", "keys"), "KeyState")).toBe(false);
    expect(canChange(cat, "s3", type("s3", "buckets"), "Status")).toBe(true);
    expect(canChange(cat, "sqs", type("sqs", "queues"), "Attributes")).toBe(true);
    expect(canChange(cat, "firehose", type("firehose", "streams"), "Anything")).toBe(false);
  });
  it("doesn't save a field through a holder the resource has its own field for", () => {
    // UpdateEventBus's DeadLetterConfig has an Arn, but a bus's Arn is its own.
    expect(canChange(cat, "events", type("events", "buses"), "Arn")).toBe(false);
    expect(canChange(cat, "events", type("events", "buses"), "Description")).toBe(true);
    expect(canChange(cat, "events", type("events", "buses"), "Name")).toBe(false);
    expect(canChange(cat, "iam", type("iam", "roles"), "RoleName")).toBe(false);
    expect(() => saveCalls(cat, "events", type("events", "buses"), { Name: "b", Arn: "a" }, { Name: "b", Arn: "x" }, { Name: "b" })).toThrow(/Arn can't be changed here/);
  });
});

describe("how values show", () => {
  const field = (service: string, key: string, name: string) => {
    const t = type(service, key);
    return resolve(cat, service, cat.schemas[service][t.schema].properties![name]);
  };
  it("shows a timestamp as a UTC date and time", () => {
    expect(shown(field("kms", "aliases", "CreationDate"), 1796444656.369)).toBe("2026-12-05T04:24:16.369Z");
    expect(shown(field("iam", "policies", "CreateDate"), 1796444656)).toBe("2026-12-05T04:24:16.000Z");
    expect(shown(field("kms", "aliases", "TargetKeyId"), "k")).toBe("k");
    expect(shown(field("sqs", "queues", "QueueUrl"), 3)).toBe(3);
  });
  it("decodes the URL-encoded policy documents IAM returns", () => {
    const doc = '{"Version":"2012-10-17","Statement":[]}';
    expect(shown(field("iam", "roles", "AssumeRolePolicyDocument"), encodeURIComponent(doc))).toBe(doc);
    expect(shown(undefined, "%7Bnot json")).toBe("%7Bnot json");
  });
  it("names a resource by the end of its URL or ARN", () => {
    expect(shortId("arn:aws:sns:us-east-1:000000000000:orders")).toBe("orders");
    expect(shortId("http://localhost:4566/000000000000/jobs")).toBe("jobs");
    expect(shortId("shop/db-password")).toBe("shop/db-password");
  });
});

describe("creating", () => {
  it("starts from the required members, empty", () => {
    expect(createStart(cat, "sqs", type("sqs", "queues"))).toEqual({ QueueName: "" });
    expect(createStart(cat, "s3", type("s3", "buckets"))).toEqual({ Bucket: "" });
    expect(createStart(cat, "sns", type("sns", "subscriptions"))).toEqual({ Protocol: "", TopicArn: "" });
  });
  it("calls the create operation with its defaults", () => {
    expect(createCall(type("sqs", "queues"), { QueueName: "jobs" })).toEqual({ op: "CreateQueue", body: { QueueName: "jobs" } });
  });
  it("checks the body against the Smithy shape, and says what's missing", () => {
    const shape = "CreateQueueRequest";
    expect(validate(cat, "sqs", shape, { QueueName: "jobs", Attributes: { DelaySeconds: "5" } })).toEqual([]);
    expect(validate(cat, "sqs", shape, { QueueName: 5 }).map((p) => p.message)).toEqual(["QueueName should be a string."]);
    expect(validate(cat, "sqs", shape, { Nope: 1 }).map((p) => p.message)).toContain("CreateQueueRequest has no field Nope.");
    expect(validate(cat, "sqs", shape, {}).map((p) => p.message)).toEqual(["QueueName is required."]);
  });
});

describe("terraform for AWS", () => {
  const tf = (type: string, attributes: TFResource["attributes"]): TFResource => ({ address: `${type}.x`, dir: "/cfg", type, attributes });
  const rs = [
    tf("aws_sqs_queue", { id: "http://localhost:4566/000000000000/jobs", name: "jobs", url: "http://localhost:4566/000000000000/jobs", visibility_timeout_seconds: 30, delay_seconds: 0 }),
    tf("aws_sns_topic", { id: "arn:aws:sns:us-east-1:000000000000:orders", name: "orders", arn: "arn:aws:sns:us-east-1:000000000000:orders", display_name: "Orders" }),
    tf("aws_secretsmanager_secret", { id: "arn:aws:secretsmanager:us-east-1:000000000000:secret:db-AbCdEf", name: "db" }),
    tf("aws_s3_bucket", { id: "docs", bucket: "docs" }),
    tf("aws_iam_role", { id: "deploy", name: "deploy" }),
    tf("aws_s3_bucket_policy", { id: "docs" }),
  ];
  it("maps Terraform types to the console's service and type", () => {
    expect(awsTypeOf("aws_sqs_queue")).toEqual({ service: "sqs", type: "queues" });
    expect(awsTypeOf("aws_sns_topic_subscription")).toEqual({ service: "sns", type: "subscriptions" });
    expect(awsTypeOf("aws_vpc")).toBeUndefined();
    expect(serviceOf("aws_lambda_function")).toBe("lambda");
    expect(serviceOf("aws_kinesis_stream")).toBe("kinesis");
    expect(serviceOf("aws_vpc")).toBe("");
    expect(serviceOf("google_pubsub_topic")).toBe("pubsub");
  });
  it("matches a resource by its id, ARN or name, on the right type", () => {
    expect(managedByAws(rs, "sqs", "queues", "http://localhost:4566/000000000000/jobs", {})?.type).toBe("aws_sqs_queue");
    // The queue's URL host can differ between the state and the console; its name doesn't.
    expect(managedByAws(rs, "sqs", "queues", "http://127.0.0.1:4566/000000000000/jobs", {})?.type).toBe("aws_sqs_queue");
    expect(managedByAws(rs, "sns", "topics", "arn:aws:sns:us-east-1:000000000000:orders", {})?.type).toBe("aws_sns_topic");
    expect(managedByAws(rs, "secretsmanager", "secrets", "db", { ARN: "arn:aws:secretsmanager:us-east-1:000000000000:secret:db-AbCdEf" })?.type).toBe("aws_secretsmanager_secret");
    expect(managedByAws(rs, "s3", "buckets", "docs", {})?.type).toBe("aws_s3_bucket");
    expect(managedByAws(rs, "iam", "roles", "deploy", {})?.type).toBe("aws_iam_role");
    expect(managedByAws(rs, "sqs", "queues", "http://h/0/other", {})).toBeUndefined();
    // A bucket policy has the bucket's id but isn't the bucket, and a role isn't a user.
    expect(managedByAws(rs, "iam", "users", "deploy", {})).toBeUndefined();
    expect(managedByAws(rs.slice(5), "s3", "buckets", "docs", {})).toBeUndefined();
  });
  it("spreads a queue's attributes to compare them with Terraform's", () => {
    expect(flattenAttributes({ Attributes: { DelaySeconds: "0" }, Other: 1 })).toEqual({ Other: 1, DelaySeconds: "0" });
    expect(flattenAttributes({ Status: "Enabled" })).toEqual({ Status: "Enabled" });
  });
  it("shows what the next apply would put back, with the HCL, for an edit", () => {
    const before = flattenAttributes({ Attributes: { VisibilityTimeout: "30", DelaySeconds: "0" } });
    const after = flattenAttributes({ Attributes: { VisibilityTimeout: "60", DelaySeconds: "0" } });
    const d = drift(rs[0], changedFields(before, after), after, before);
    expect(d.unknown).toEqual([]);
    expect(d.drift).toMatchObject([{ field: "VisibilityTimeout", attribute: "visibility_timeout_seconds", from: 30, keep: 60 }]);
    expect(hclDiff(d.drift).lines.filter((l) => l.sign !== " ").map((l) => l.sign + l.text)).toEqual(["-  visibility_timeout_seconds = 30", "+  visibility_timeout_seconds = 60"]);
  });
  it("names the fields Terraform's state doesn't have", () => {
    const d = drift(rs[3], ["Status"], { Status: "Enabled" }, {});
    expect(d.unknown).toEqual(["Status"]);
  });
});

describe("describing", () => {
  it("shows what state a resource is in, else its ARN", () => {
    expect(describeItem({ TableStatus: "ACTIVE", BillingMode: "PAY_PER_REQUEST" })).toBe("ACTIVE · PAY_PER_REQUEST");
    expect(describeItem({ Attributes: { QueueArn: "arn:aws:sqs:us-east-1:0:jobs" } })).toBe("arn:aws:sqs:us-east-1:0:jobs");
    expect(describeItem({})).toBe("");
  });
});
