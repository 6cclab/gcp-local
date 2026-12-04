import { describe, expect, it } from "vitest";
import { dynamoValue, fromBase64, invokeInput, invokeResult, itemColumns, itemKey, parseObject, putRecordInput, sampleEvent, shardIteratorInput, streamRecords, toBase64 } from "./actions";
import { decodeText, encodeText } from "./text";

describe("invoking a function", () => {
  const now = new Date("2026-12-04T14:33:10Z");
  it("sends the event as JSON and asks for the log's tail", () => {
    expect(invokeInput("hello", '{"a":1}')).toEqual({ FunctionName: "hello", Payload: { a: 1 }, LogType: "Tail" });
    expect(() => invokeInput("hello", "{nope")).toThrow("The event has to be JSON.");
  });
  it("reads the payload and the log lines back, and the function's own error", () => {
    const out = invokeResult({ StatusCode: 200, Payload: { ok: true }, LogResult: encodeText("START RequestId: 1\nhello from the function\n\nEND RequestId: 1\n") });
    expect(out).toEqual({ status: 200, error: "", payload: '{\n  "ok": true\n}', logs: ["START RequestId: 1", "hello from the function", "END RequestId: 1"] });
    expect(invokeResult({ StatusCode: 200, FunctionError: "Unhandled", Payload: { errorMessage: "boom" } })).toMatchObject({ error: "Unhandled", logs: [] });
    expect(invokeResult({})).toEqual({ status: 0, error: "", payload: "", logs: [] });
  });
  it("builds a sample event in the shape each trigger sends", () => {
    const s3 = JSON.parse(sampleEvent("s3", "000000000000", "eu-west-1", now));
    expect(s3.Records[0]).toMatchObject({ eventSource: "aws:s3", awsRegion: "eu-west-1", eventTime: "2026-12-04T14:33:10.000Z", eventName: "ObjectCreated:Put" });
    expect(s3.Records[0].s3.bucket.name).toBe("example-bucket");
    const sqs = JSON.parse(sampleEvent("sqs", "111122223333", "us-east-1", now));
    expect(sqs.Records[0]).toMatchObject({ eventSource: "aws:sqs", eventSourceARN: "arn:aws:sqs:us-east-1:111122223333:example-queue", body: "hello" });
    const events = JSON.parse(sampleEvent("events", "111122223333", "us-east-1", now));
    expect(events).toMatchObject({ "detail-type": "Example", account: "111122223333", region: "us-east-1", time: "2026-12-04T14:33:10.000Z" });
  });
});

describe("object bodies", () => {
  it("round-trips bytes through base64, past the size one call can spread", () => {
    const bytes = Uint8Array.from({ length: 70000 }, (_, i) => i % 256);
    expect([...fromBase64(toBase64(bytes))]).toEqual([...bytes]);
    expect(decodeText(toBase64(new TextEncoder().encode("olá")))).toBe("olá");
  });
});

describe("DynamoDB items", () => {
  const keys = [{ AttributeName: "pk" }, { AttributeName: "sk" }];
  it("shows an attribute value as text", () => {
    expect(dynamoValue({ S: "a" })).toBe("a");
    expect(dynamoValue({ N: "3" })).toBe("3");
    expect(dynamoValue({ BOOL: true })).toBe("true");
    expect(dynamoValue({ NULL: true })).toBe("null");
    expect(dynamoValue({ L: [{ S: "x" }] })).toBe('{"L":[{"S":"x"}]}');
    expect(dynamoValue(undefined)).toBe("");
  });
  it("takes an item's key from the table's key schema", () => {
    expect(itemKey(keys, { pk: { S: "a" }, sk: { N: "1" }, other: { S: "x" } })).toEqual({ pk: { S: "a" }, sk: { N: "1" } });
    expect(itemKey(undefined, { a: 1 })).toEqual({});
  });
  it("lists the key first, then the other attributes, up to a limit", () => {
    expect(itemColumns(keys, [{ other: 1, pk: 1 }, { sk: 1, z: 2 }], 4)).toEqual(["pk", "sk", "other", "z"]);
    expect(itemColumns(keys, [{ a: 1, b: 1, c: 1, d: 1 }], 3)).toEqual(["pk", "sk", "a"]);
  });
});

describe("typed JSON", () => {
  it("accepts an object and says why anything else isn't", () => {
    expect(parseObject('{"a":1}')).toEqual({ value: { a: 1 } });
    expect(parseObject("[1]").error).toMatch(/JSON object/);
    expect(parseObject("{").error).toBeTruthy();
  });
});

describe("a Kinesis stream", () => {
  it("puts a record with its partition key and the data as base64", () => {
    expect(putRecordInput("orders", "k1", "hello")).toEqual({ StreamName: "orders", PartitionKey: "k1", Data: encodeText("hello") });
  });
  it("opens a reader at the oldest record, since a latest one read at once shows nothing", () => {
    expect(shardIteratorInput("orders", "shardId-000000000000")).toEqual({ StreamName: "orders", ShardId: "shardId-000000000000", ShardIteratorType: "TRIM_HORIZON" });
  });
  it("reads records back as text, newest first", () => {
    const out = { Records: [{ SequenceNumber: "1", PartitionKey: "a", Data: encodeText("one") }, { SequenceNumber: "2", PartitionKey: "b", Data: encodeText("two") }] };
    expect(streamRecords("s0", out).map((r) => [r.sequence, r.key, r.data])).toEqual([["2", "b", "two"], ["1", "a", "one"]]);
    expect(streamRecords("s0", undefined)).toEqual([]);
  });
});
