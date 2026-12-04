// What the console shows for each local-stack service: its product name,
// the Google API it serves, its icon and its group in the side list.

export interface ServiceMeta {
  name: string; // local-stack's name, as in the run state
  title: string;
  api: string;
  icon: string; // a lucide icon name
  group: string;
}

export const serviceMeta: ServiceMeta[] = [
  { name: "gateway", title: "Gateway", api: "resourcemanager", icon: "network", group: "" },
  { name: "storage", title: "Cloud Storage", api: "storage", icon: "hard-drive", group: "storage & data" },
  { name: "pubsub", title: "Pub/Sub", api: "pubsub", icon: "radio-tower", group: "messaging" },
  { name: "functions", title: "Cloud Run functions", api: "cloudfunctions", icon: "square-function", group: "compute" },
  { name: "iam", title: "IAM", api: "iam", icon: "key-round", group: "security" },
  { name: "secretmanager", title: "Secret Manager", api: "secretmanager", icon: "lock-keyhole", group: "security" },
  { name: "run", title: "Cloud Run", api: "run", icon: "container", group: "compute" },
  { name: "firestore", title: "Firestore", api: "firestore", icon: "flame", group: "storage & data" },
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
  { name: "workflows", title: "Workflows", api: "workflows", icon: "workflow", group: "compute" },
];

export const groups = ["storage & data", "messaging", "compute", "security", "operations"];

export function meta(name: string): ServiceMeta {
  return serviceMeta.find((s) => s.name === name) ?? { name, title: name, api: name, icon: "box", group: "" };
}
