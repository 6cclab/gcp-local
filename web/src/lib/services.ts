// What the console shows for each service of the cloud it's open for: its
// product name, the API it serves, its icon and its group in the side list.

import { ActivityIcon, AlarmClockIcon, ArchiveIcon, BoxIcon, ChartColumnIcon, ContainerIcon, DatabaseIcon, DatabaseZapIcon, FlameIcon, GlobeIcon, HardDriveIcon, KeyRoundIcon, ListChecksIcon, ListTreeIcon, LockKeyholeIcon, NetworkIcon, PackageIcon, RadioTowerIcon, Rows3Icon, ScrollTextIcon, SendIcon, ServerIcon, ShieldIcon, SquareFunctionIcon, Table2Icon, WorkflowIcon, ZapIcon, type LucideIcon } from "lucide-react";
import { currentCloud } from "./cloud";

export interface ServiceMeta {
  name: string; // gcp-local's name, as in the run state; aws-local's SigV4 signing name
  title: string;
  api: string;
  icon: LucideIcon;
  group: string;
}

const gcpMeta: ServiceMeta[] = [
  { name: "gateway", title: "Gateway", api: "resourcemanager", icon: NetworkIcon, group: "" },
  { name: "storage", title: "Cloud Storage", api: "storage", icon: HardDriveIcon, group: "storage & data" },
  { name: "pubsub", title: "Pub/Sub", api: "pubsub", icon: RadioTowerIcon, group: "messaging" },
  { name: "functions", title: "Cloud Run functions", api: "cloudfunctions", icon: SquareFunctionIcon, group: "compute" },
  { name: "iam", title: "IAM", api: "iam", icon: KeyRoundIcon, group: "security" },
  { name: "secretmanager", title: "Secret Manager", api: "secretmanager", icon: LockKeyholeIcon, group: "security" },
  { name: "run", title: "Cloud Run", api: "run", icon: ContainerIcon, group: "compute" },
  { name: "firestore", title: "Firestore", api: "firestore", icon: FlameIcon, group: "storage & data" },
  { name: "database", title: "Realtime Database", api: "firebasedatabase", icon: ListTreeIcon, group: "storage & data" },
  { name: "compute", title: "Compute Engine", api: "compute", icon: ServerIcon, group: "compute" },
  { name: "tasks", title: "Cloud Tasks", api: "cloudtasks", icon: ListChecksIcon, group: "messaging" },
  { name: "scheduler", title: "Cloud Scheduler", api: "cloudscheduler", icon: AlarmClockIcon, group: "messaging" },
  { name: "kms", title: "Cloud KMS", api: "cloudkms", icon: ShieldIcon, group: "security" },
  { name: "artifactregistry", title: "Artifact Registry", api: "artifactregistry", icon: PackageIcon, group: "compute" },
  { name: "eventarc", title: "Eventarc", api: "eventarc", icon: ZapIcon, group: "messaging" },
  { name: "logging", title: "Cloud Logging", api: "logging", icon: ScrollTextIcon, group: "operations" },
  { name: "monitoring", title: "Cloud Monitoring", api: "monitoring", icon: ActivityIcon, group: "operations" },
  { name: "dns", title: "Cloud DNS", api: "dns", icon: GlobeIcon, group: "operations" },
  { name: "redis", title: "Memorystore for Redis", api: "redis", icon: DatabaseZapIcon, group: "storage & data" },
  { name: "sql", title: "Cloud SQL", api: "sqladmin", icon: DatabaseIcon, group: "storage & data" },
  { name: "spanner", title: "Spanner", api: "spanner", icon: Table2Icon, group: "storage & data" },
  { name: "bigtable", title: "Bigtable", api: "bigtableadmin", icon: Rows3Icon, group: "storage & data" },
  { name: "datastore", title: "Datastore", api: "datastore", icon: ArchiveIcon, group: "storage & data" },
  { name: "bigquery", title: "BigQuery", api: "bigquery", icon: ChartColumnIcon, group: "storage & data" },
  { name: "alloydb", title: "AlloyDB", api: "alloydb", icon: DatabaseIcon, group: "storage & data" },
  { name: "billing", title: "Cloud Billing", api: "cloudbilling", icon: ChartColumnIcon, group: "operations" },
  { name: "workflows", title: "Workflows", api: "workflows", icon: WorkflowIcon, group: "compute" },
];

const awsMeta: ServiceMeta[] = [
  { name: "s3", title: "S3", api: "s3", icon: HardDriveIcon, group: "storage & data" },
  { name: "dynamodb", title: "DynamoDB", api: "dynamodb", icon: DatabaseIcon, group: "storage & data" },
  { name: "sqs", title: "SQS", api: "sqs", icon: ListChecksIcon, group: "messaging" },
  { name: "sns", title: "SNS", api: "sns", icon: RadioTowerIcon, group: "messaging" },
  { name: "events", title: "EventBridge", api: "events", icon: ZapIcon, group: "messaging" },
  { name: "firehose", title: "Firehose", api: "firehose", icon: SendIcon, group: "messaging" },
  { name: "kinesis", title: "Kinesis", api: "kinesis", icon: ActivityIcon, group: "messaging" },
  { name: "lambda", title: "Lambda", api: "lambda", icon: SquareFunctionIcon, group: "compute" },
  { name: "iam", title: "IAM", api: "iam", icon: KeyRoundIcon, group: "security" },
  { name: "kms", title: "KMS", api: "kms", icon: ShieldIcon, group: "security" },
  { name: "secretsmanager", title: "Secrets Manager", api: "secretsmanager", icon: LockKeyholeIcon, group: "security" },
  { name: "ssm", title: "Parameter Store", api: "ssm", icon: Table2Icon, group: "security" },
  { name: "cloudwatch", title: "CloudWatch", api: "monitoring", icon: ActivityIcon, group: "operations" },
  { name: "logs", title: "CloudWatch Logs", api: "logs", icon: ScrollTextIcon, group: "operations" },
  { name: "sts", title: "STS", api: "sts", icon: KeyRoundIcon, group: "" },
];

/** The services of the cloud this page is for. The app is one page load per
 *  cloud (picking the other cloud opens its console), so this doesn't change. */
export const serviceMeta: ServiceMeta[] = currentCloud() === "aws" ? awsMeta : gcpMeta;

export const groups = ["storage & data", "messaging", "compute", "security", "operations"];

export function meta(name: string): ServiceMeta {
  return serviceMeta.find((s) => s.name === name) ?? { name, title: name, api: name, icon: BoxIcon, group: "" };
}
