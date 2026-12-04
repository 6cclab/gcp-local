import { describe, expect, it } from "vitest";
import { awsLine, errorPattern, logsPath } from "./awslogs";
import { gcpLine, topOf } from "./logs";
import { containerLabel, countsOf, summaryPath } from "./overview";
import { regionOptions, regions } from "./regions";
import { awsScope, gcpScope } from "./routes";
import { managedByService, type TFResource } from "./terraform";

const aws = awsScope("000000000000", "us-east-1");

describe("the console API paths of a scope", () => {
  it("reads each cloud's summary where its server has it", () => {
    expect(summaryPath(gcpScope("my-project"))).toBe("projects/my-project/summary");
    expect(summaryPath(aws)).toBe("accounts/000000000000/regions/us-east-1/summary");
  });
  it("takes counts from either summary: GCP's by section, AWS's as they are", () => {
    expect(countsOf(gcpScope("p"), { Buckets: { Rows: [1, 2] }, Topics: { Rows: [1] }, Subs: { Rows: [] } })).toMatchObject({ storage: 2, pubsub: 1 });
    expect(countsOf(aws, { counts: { sqs: 3, s3: 0 }, errors: {} })).toEqual({ sqs: 3, s3: 0 });
    expect(countsOf(aws, {})).toEqual({});
  });
  it("asks for log events across groups, or for one group", () => {
    expect(logsPath(aws, {})).toBe("accounts/000000000000/regions/us-east-1/logs");
    expect(logsPath(aws, { filter: errorPattern, since: 1_770_000_000_000.4, limit: 1000 })).toBe(
      "accounts/000000000000/regions/us-east-1/logs?filter=%3FERROR+%3FError+%3FException+%3FFATAL&since=1770000000000&limit=1000",
    );
    expect(logsPath(awsScope("111122223333", "eu-west-1"), { group: "/aws/lambda/hello", limit: 50 })).toBe("accounts/111122223333/regions/eu-west-1/logs?limit=50&group=%2Faws%2Flambda%2Fhello");
  });
});

describe("log lines from both clouds", () => {
  it("shows an event by its group, with its time and without its trailing newline", () => {
    expect(awsLine({ group: "/app/api", stream: "s", timestamp: Date.UTC(2026, 11, 4, 14, 33, 10), message: "ERROR db down\n", id: "e1" })).toEqual({
      id: "e1", at: "2026-12-04T14:33:10.000Z", source: "/app/api", text: "ERROR db down",
    });
    expect(gcpLine({ insertId: "i", timestamp: "2026-12-04T14:33:10Z", textPayload: "boom", resource: { labels: { function_name: "f" } } })).toEqual({ id: "i", at: "2026-12-04T14:33:10Z", source: "f", text: "boom" });
  });
  it("names the source with the most lines", () => {
    const l = (source: string) => ({ id: "", at: "", source, text: "" });
    expect(topOf([l("a"), l("b"), l("b")])).toBe("b");
    expect(topOf([])).toBe("");
  });
});

describe("the overview's AWS numbers", () => {
  it("counts Terraform's resources by service, only of the types the console lists", () => {
    const tf = (type: string): TFResource => ({ address: type + ".x", dir: "/c", type, attributes: {} });
    expect(managedByService([tf("aws_sqs_queue"), tf("aws_sqs_queue"), tf("aws_s3_bucket"), tf("aws_vpc"), tf("google_pubsub_topic")])).toEqual({ sqs: 2, s3: 1 });
  });
  it("names a container by what it runs, whichever cloud started it", () => {
    expect(containerLabel({ name: "aws-local-dynamodb-39300a9b", kind: "dynamodb", memoryMB: 1 })).toBe("dynamodb");
    expect(containerLabel({ name: "aws-local-lambda-39300a9b-hello", kind: "lambda", memoryMB: 1 })).toBe("hello");
  });
});

describe("regions", () => {
  it("offers the real ones, and the one in use if it isn't among them", () => {
    expect(regionOptions("eu-west-1")).toBe(regions);
    expect(regionOptions("test-1")).toContain("test-1");
    expect(regionOptions("test-1")).toHaveLength(regions.length + 1);
  });
});
