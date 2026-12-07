// What an empty list and an unmanaged service suggest doing next. Only what the
// code or the README states: a bucket's create command, a service's emulator variable.

import type { Cloud } from "./cloud";

export interface EmptyActions {
  /** The line under the title. */
  line?: string;
  /** A command to copy. */
  command?: string;
  /** A primary "Create {one}" button. */
  create: boolean;
}

const bucketCommands: Record<string, string> = {
  "aws/s3": "aws s3 mb s3://my-bucket",
  "gcp/storage": "gcloud storage buckets create gs://my-bucket",
};

/** What an empty list of a type shows beside its title. A bucket gets its
 *  command and a line; other types get the Create button when the console can
 *  create one, and nothing otherwise. */
export function emptyActions(cloud: Cloud, service: string, typeKey: string, creatable: boolean): EmptyActions {
  const command = typeKey === "buckets" ? bucketCommands[`${cloud}/${service}`] : undefined;
  if (!command) return { create: creatable };
  const tool = cloud === "aws" ? "the AWS CLI pointed at aws-local" : "gcloud pointed at gcp-local";
  return { line: `Create one here, or with ${tool}.`, command, create: creatable };
}

/** gcp-local's services whose clients find the emulator through a variable (README port table). */
const gcpEmulatorEnv: Record<string, string> = {
  storage: "STORAGE_EMULATOR_HOST=http://localhost:9001",
  pubsub: "PUBSUB_EMULATOR_HOST=localhost:9002",
  firestore: "FIRESTORE_EMULATOR_HOST=localhost:9007",
  spanner: "SPANNER_EMULATOR_HOST=localhost:9019",
  bigtable: "BIGTABLE_EMULATOR_HOST=localhost:9020",
  datastore: "DATASTORE_EMULATOR_HOST=localhost:9021",
  bigquery: "BIGQUERY_EMULATOR_HOST=http://localhost:9022",
  database: "FIREBASE_DATABASE_EMULATOR_HOST=localhost:9028",
};

/** The line and command for a service the console has no pages for. */
export function unmanagedHelp(cloud: Cloud, service: string, title: string): { line: string; command?: string } {
  if (cloud === "aws") {
    return { line: `aws-local still serves the ${title} API. Call it from the AWS CLI or an SDK.`, command: "export AWS_ENDPOINT_URL=http://localhost:4566" };
  }
  const env = gcpEmulatorEnv[service];
  return { line: `gcp-local still serves the ${title} API. Call it with gcloud or a client library.`, command: env && `export ${env}` };
}
