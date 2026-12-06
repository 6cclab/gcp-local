// What the console shows for each service of the cloud it's open for: its
// product name, the API it serves, its icon and its group in the side list.

import { currentCloud } from "./cloud";

export interface ServiceMeta {
  name: string; // gcp-local's name, as in the run state; aws-local's SigV4 signing name
  title: string;
  api: string;
  icon: string; // a lucide icon name
  group: string;
}

const gcpMeta: ServiceMeta[] = [
  { name: "gateway", title: "Gateway", api: "resourcemanager", icon: "network", group: "" },
  { name: "storage", title: "Cloud Storage", api: "storage", icon: "hard-drive", group: "storage & data" },
  { name: "pubsub", title: "Pub/Sub", api: "pubsub", icon: "radio-tower", group: "messaging" },
  { name: "functions", title: "Cloud Run functions", api: "cloudfunctions", icon: "square-function", group: "compute" },
  { name: "iam", title: "IAM", api: "iam", icon: "key-round", group: "security" },
  { name: "secretmanager", title: "Secret Manager", api: "secretmanager", icon: "lock-keyhole", group: "security" },
  { name: "run", title: "Cloud Run", api: "run", icon: "container", group: "compute" },
  { name: "firestore", title: "Firestore", api: "firestore", icon: "flame", group: "storage & data" },
  { name: "database", title: "Realtime Database", api: "firebasedatabase", icon: "list-tree", group: "storage & data" },
  { name: "compute", title: "Compute Engine", api: "compute", icon: "server", group: "compute" },
  { name: "tasks", title: "Cloud Tasks", api: "cloudtasks", icon: "list-checks", group: "messaging" },
  { name: "scheduler", title: "Cloud Scheduler", api: "cloudscheduler", icon: "alarm-clock", group: "messaging" },
  { name: "kms", title: "Cloud KMS", api: "cloudkms", icon: "shield", group: "security" },
  { name: "artifactregistry", title: "Artifact Registry", api: "artifactregistry", icon: "package", group: "compute" },
  { name: "eventarc", title: "Eventarc", api: "eventarc", icon: "zap", group: "messaging" },
  { name: "logging", title: "Cloud Logging", api: "logging", icon: "scroll-text", group: "operations" },
  { name: "monitoring", title: "Cloud Monitoring", api: "monitoring", icon: "activity", group: "operations" },
  { name: "dns", title: "Cloud DNS", api: "dns", icon: "globe", group: "operations" },
  { name: "redis", title: "Memorystore for Redis", api: "redis", icon: "database-zap", group: "storage & data" },
  { name: "sql", title: "Cloud SQL", api: "sqladmin", icon: "database", group: "storage & data" },
  { name: "spanner", title: "Spanner", api: "spanner", icon: "table-2", group: "storage & data" },
  { name: "bigtable", title: "Bigtable", api: "bigtableadmin", icon: "rows-3", group: "storage & data" },
  { name: "datastore", title: "Datastore", api: "datastore", icon: "archive", group: "storage & data" },
  { name: "bigquery", title: "BigQuery", api: "bigquery", icon: "chart-column", group: "storage & data" },
  { name: "alloydb", title: "AlloyDB", api: "alloydb", icon: "database", group: "storage & data" },
  { name: "billing", title: "Cloud Billing", api: "cloudbilling", icon: "chart-column", group: "operations" },
  { name: "workflows", title: "Workflows", api: "workflows", icon: "workflow", group: "compute" },
];

const awsMeta: ServiceMeta[] = [
  { name: "s3", title: "S3", api: "s3", icon: "hard-drive", group: "storage & data" },
  { name: "dynamodb", title: "DynamoDB", api: "dynamodb", icon: "database", group: "storage & data" },
  { name: "sqs", title: "SQS", api: "sqs", icon: "list-checks", group: "messaging" },
  { name: "sns", title: "SNS", api: "sns", icon: "radio-tower", group: "messaging" },
  { name: "events", title: "EventBridge", api: "events", icon: "zap", group: "messaging" },
  { name: "firehose", title: "Firehose", api: "firehose", icon: "send", group: "messaging" },
  { name: "kinesis", title: "Kinesis", api: "kinesis", icon: "activity", group: "messaging" },
  { name: "lambda", title: "Lambda", api: "lambda", icon: "square-function", group: "compute" },
  { name: "iam", title: "IAM", api: "iam", icon: "key-round", group: "security" },
  { name: "kms", title: "KMS", api: "kms", icon: "shield", group: "security" },
  { name: "secretsmanager", title: "Secrets Manager", api: "secretsmanager", icon: "lock-keyhole", group: "security" },
  { name: "ssm", title: "Parameter Store", api: "ssm", icon: "table-2", group: "security" },
  { name: "cloudwatch", title: "CloudWatch", api: "monitoring", icon: "activity", group: "operations" },
  { name: "logs", title: "CloudWatch Logs", api: "logs", icon: "scroll-text", group: "operations" },
  { name: "sts", title: "STS", api: "sts", icon: "key-round", group: "" },
];

/** The services of the cloud this page is for. The app is one page load per
 *  cloud (picking the other cloud opens its console), so this doesn't change. */
export const serviceMeta: ServiceMeta[] = currentCloud() === "aws" ? awsMeta : gcpMeta;

export const groups = ["storage & data", "messaging", "compute", "security", "operations"];

export function meta(name: string): ServiceMeta {
  return serviceMeta.find((s) => s.name === name) ?? { name, title: name, api: name, icon: "box", group: "" };
}
