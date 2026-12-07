import { describe, expect, it } from "vitest";
import { emptyActions, unmanagedHelp } from "./empty";

describe("emptyActions", () => {
  it("gives buckets their command and a line, for each cloud", () => {
    expect(emptyActions("aws", "s3", "buckets", true)).toEqual({ line: "Create one here, or with the AWS CLI pointed at aws-local.", command: "aws s3 mb s3://my-bucket", create: true });
    expect(emptyActions("gcp", "storage", "buckets", true)).toEqual({ line: "Create one here, or with gcloud pointed at gcp-local.", command: "gcloud storage buckets create gs://my-bucket", create: true });
  });

  it("offers only the button for a type the console can create, and nothing for one it can't", () => {
    expect(emptyActions("gcp", "pubsub", "topics", true)).toEqual({ create: true });
    expect(emptyActions("aws", "sqs", "queues", false)).toEqual({ create: false });
  });

  it("doesn't give another service's type named buckets a command", () => {
    expect(emptyActions("gcp", "bigtable", "buckets", false)).toEqual({ create: false });
  });
});

describe("unmanagedHelp", () => {
  it("points AWS services at the endpoint variable", () => {
    expect(unmanagedHelp("aws", "sts", "STS")).toEqual({ line: "aws-local still serves the STS API. Call it from the AWS CLI or an SDK.", command: "export AWS_ENDPOINT_URL=http://localhost:4566" });
  });

  it("gives a GCP service its emulator variable when the README names one", () => {
    expect(unmanagedHelp("gcp", "pubsub", "Pub/Sub")).toEqual({ line: "gcp-local still serves the Pub/Sub API. Call it with gcloud or a client library.", command: "export PUBSUB_EMULATOR_HOST=localhost:9002" });
  });

  it("gives no command for a GCP service without one", () => {
    expect(unmanagedHelp("gcp", "dns", "Cloud DNS").command).toBeUndefined();
  });
});
