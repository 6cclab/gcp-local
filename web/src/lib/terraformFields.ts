// API names that cannot be derived from the provider's resource schema.
// Paths start at the API field and can unwrap API envelopes.
export const fieldPaths: Record<string, Record<string, string>> = {
  google_storage_bucket: {
    lifecycle_rule: "lifecycle.rule",
    uniform_bucket_level_access: "iam_configuration.uniform_bucket_level_access.enabled",
    public_access_prevention: "iam_configuration.public_access_prevention",
    requester_pays: "billing.requester_pays",
  },
  google_compute_network: { routing_mode: "routing_config.routing_mode" },
  google_compute_firewall: { allow: "allowed", deny: "denied" },
  google_project_iam_custom_role: { permissions: "included_permissions" },
  google_bigquery_table: { schema: "schema.fields" },
  aws_security_group: { name: "group_name", ingress: "ip_permissions", egress: "ip_permissions_egress" },
  aws_s3_bucket: { bucket: "name" },
  aws_sqs_queue: {
    visibility_timeout_seconds: "visibility_timeout",
    max_message_size: "maximum_message_size",
    message_retention_seconds: "message_retention_period",
    receive_wait_time_seconds: "receive_message_wait_time_seconds",
  },
  aws_secretsmanager_secret: { replica: "replication_status" },
  aws_kms_key: {
    is_enabled: "enabled",
    customer_master_key_spec: "key_spec",
  },
  aws_kms_alias: { name: "alias_name" },
  aws_dynamodb_table: {
    name: "table_name",
    billing_mode: "billing_mode_summary.billing_mode",
    read_capacity: "provisioned_throughput.read_capacity_units",
    write_capacity: "provisioned_throughput.write_capacity_units",
    attribute: "attribute_definitions",
  },
  aws_iam_role: { name: "role_name", assume_role_policy: "assume_role_policy_document" },
  aws_iam_user: { name: "user_name" },
  aws_iam_policy: { name: "policy_name" },
  aws_cloudwatch_log_group: { name: "log_group_name" },
  aws_cloudwatch_log_stream: { name: "log_stream_name" },
  aws_kinesis_firehose_delivery_stream: { name: "delivery_stream_name" },
  aws_kinesis_stream: { name: "stream_name" },
  aws_lambda_function: { source_code_hash: "code_sha256" },
};

// These names occur inside provider blocks.
export const blockFieldPaths: Record<string, Record<string, string>> = {
  "google_compute_firewall.allow": { protocol: "ip_protocol" },
  "google_compute_firewall.deny": { protocol: "ip_protocol" },
  "google_storage_bucket.lifecycle_rule.condition": { with_state: "is_live" },
  "aws_dynamodb_table.attribute": { name: "attribute_name", type: "attribute_type" },
};

export type ListKey = (value: unknown) => string | undefined;

export function object(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null && !Array.isArray(value);
}

const property = (name: string): ListKey => (value) => object(value) && typeof value[name] === "string" && value[name] !== "" ? value[name] : undefined;

function lifecycleKey(value: unknown): string | undefined {
  if (!object(value)) return;
  const action = Array.isArray(value.action) ? value.action[0] : value.action;
  const condition = Array.isArray(value.condition) ? value.condition[0] : value.condition;
  if (!object(action) || !object(condition)) return;
  const parts = Object.entries(condition).filter(([name, field]) =>
    !name.startsWith("send_") && field != null && field !== "" && field !== false &&
    field !== "ANY" && field !== 0 && (!Array.isArray(field) || field.length > 0));
  return JSON.stringify([action.type, action.storage_class || "", parts.sort(([a], [b]) => a.localeCompare(b))]);
}

function securityGroupKey(value: unknown): string | undefined {
  if (!object(value)) return;
  if (typeof value.security_group_rule_id === "string") return value.security_group_rule_id;
  const protocol = value.protocol ?? value.ip_protocol;
  if (protocol === undefined) return;
  return JSON.stringify([protocol, value.from_port ?? 0, value.to_port ?? 0,
    ...["cidr_blocks", "ipv6_cidr_blocks", "prefix_list_ids", "security_groups"].map((f) =>
      Array.isArray(value[f]) ? [...value[f]].sort() : []), value.self ?? false]);
}

// EC2 groups rules by protocol and ports. Terraform also groups by the
// description shared by their sources.
function securityGroupRules(permissions: unknown[], groupId: unknown): unknown[] {
  return permissions.filter(object).flatMap((permission) => {
    const rules = new Map<unknown, Record<string, unknown>>();
    const sources = [
      ["IpRanges", "CidrIp", "cidr_blocks"],
      ["Ipv6Ranges", "CidrIpv6", "ipv6_cidr_blocks"],
      ["PrefixListIds", "PrefixListId", "prefix_list_ids"],
      ["UserIdGroupPairs", "GroupId", "security_groups"],
    ];
    for (const [list, key, field] of sources) {
      const items = permission[list];
      if (!Array.isArray(items)) continue;
      for (const source of items.filter(object)) {
        const description = source.Description ?? "";
        const rule = rules.get(description) ?? {
          protocol: permission.IpProtocol, from_port: permission.FromPort ?? 0,
          to_port: permission.ToPort ?? 0, description,
        };
        if (field === "security_groups" && source[key] === groupId) {
          rule.self = true;
        } else {
          const values = rule[field];
          rule[field] = [...(Array.isArray(values) ? values : []), source[key]];
        }
        rules.set(description, rule);
      }
    }
    return [...rules.values()];
  });
}

export const listKeys: Record<string, Record<string, ListKey>> = {
  google_compute_firewall: { allow: property("protocol"), deny: property("protocol") },
  google_compute_subnetwork: { secondary_ip_range: property("range_name") },
  google_storage_bucket: { lifecycle_rule: lifecycleKey },
  google_cloud_run_service: { env: property("name") },
  google_cloud_run_v2_service: { containers: property("name"), env: property("name"), volumes: property("name"), volume_mounts: property("name") },
  google_cloud_run_v2_job: { containers: property("name"), env: property("name"), volumes: property("name"), volume_mounts: property("name") },
  aws_dynamodb_table: { attribute: property("name"), global_secondary_index: property("name"), local_secondary_index: property("name") },
  aws_secretsmanager_secret: { replica: property("region") },
  aws_security_group: { ingress: securityGroupKey, egress: securityGroupKey, security_group_rules: securityGroupKey },
};

export function listKey(type: string, field: string): ListKey | undefined {
  return listKeys[type]?.[field] ?? (type.startsWith("google_") && (field === "binding" || field === "bindings") ? property("role") : undefined);
}

export interface SchemaAttribute {
  type?: unknown;
  optional?: boolean;
  required?: boolean;
  computed?: boolean;
  sensitive?: boolean;
  write_only?: boolean;
  nested_type?: SchemaBlock & { nesting_mode: string };
}

export interface SchemaBlock {
  attributes?: Record<string, SchemaAttribute>;
  block_types?: Record<string, { block: SchemaBlock; nesting_mode: string }>;
}

export function snake(name: string): string {
  return name.replace(/([A-Z]+)([A-Z][a-z])/g, "$1_$2").replace(/([a-z0-9])([A-Z])/g, "$1_$2").toLowerCase();
}

function fieldName(api: string, names: Set<string>): string {
  if (names.has(api)) return api;
  const name = snake(api);
  if (names.has(name)) return name;
  return [name.replace(/ies$/, "y"), name.replace(/(?:ch|sh|ss|x|z)es$/, (end) => end.slice(0, -2)), name.replace(/s$/, ""), name.replace(/es$/, "")]
    .find((candidate) => names.has(candidate)) ?? name;
}

const isCollection = (v: unknown, kind: string) => Array.isArray(v) && v[0] === kind;
const isTags = (v: unknown[]) => v.every((e) => object(e) && typeof (e.Key ?? e.key) === "string" && ("Value" in e || "value" in e));

function scalar(value: unknown, guide: unknown, kind: unknown): unknown {
  if (typeof value === "string" && (kind === "number" || typeof guide === "number")) {
    const number = value.match(/^(-?\d+(?:\.\d+)?)s?$/);
    if (number && Number.isFinite(Number(number[1]))) return Number(number[1]);
  }
  if (typeof value === "string" && (kind === "bool" || typeof guide === "boolean")) {
    if (/^(true|false)$/i.test(value)) return value.toLowerCase() === "true";
  }
  if (typeof value === "number" && typeof guide === "string" && /^-?\d+(?:\.\d+)?s$/.test(guide)) return value + "s";
  if ((object(value) || Array.isArray(value)) && (kind === "string" || typeof guide === "string")) return JSON.stringify(value);
  return value;
}

// These API lists are omitted when empty even on a full resource read.
const emptyWhenOmitted = new Set([
  "google_compute_firewall.allow",
  "google_compute_firewall.deny",
  "google_compute_subnetwork.secondary_ip_range",
  "google_storage_bucket.lifecycle_rule",
  "google_cloud_run_v2_service.template.containers.env",
  "google_cloud_run_v2_job.template.template.containers.env",
  "aws_security_group.ingress",
  "aws_security_group.egress",
]);

export interface ProjectionContext {
  type: string;
  live: boolean;
  sets: Set<string>;
  maps: Set<string>;
  sensitive: Set<string>;
}

interface Projection {
  values: Record<string, unknown>;
  fields: Record<string, string>;
}

/** Project an API object into the names and shapes of a provider block.
 *  An older state without a cached schema supplies its own shape. */
export function project(
  context: ProjectionContext,
  api: Record<string, unknown>,
  state: Record<string, unknown>,
  schema?: SchemaBlock,
  path = context.type,
): Projection {
  const { type, sets, maps, sensitive } = context;
  const paths = path === type ? fieldPaths[type] : blockFieldPaths[path];
  const names = new Set([...Object.keys(schema?.attributes ?? state), ...Object.keys(schema?.block_types ?? {})]);
  const values: Record<string, unknown> = Object.create(null);
  const fields: Record<string, string> = Object.create(null);
  const apiFields = Object.keys(api);
  const byName = new Map(apiFields.map((field) => [snake(field), field]));
  const entries: [string, string, unknown][] = [];
  for (const field of apiFields) {
    const name = fieldName(field, names);
    if (Object.values(paths ?? {}).some((alias) => alias.split(".")[0] === snake(field))) continue;
    entries.push([name, field, api[field]]);
  }
  for (const [name, alias] of Object.entries(paths ?? {})) {
    const [first, ...rest] = alias.split(".");
    const field = byName.get(first);
    if (field === undefined) continue;
    const value = rest.reduce<unknown>((parent, part) => {
      if (!object(parent)) return undefined;
      const key = Object.keys(parent).find((k) => snake(k) === part);
      return key === undefined ? undefined : parent[key];
    }, api[field]);
    if (value !== undefined) entries.push([name, field, value]);
  }
  if (context.live) {
    const present = new Set(entries.map(([name]) => name));
    for (const [name, value] of Object.entries(state)) {
      if (!present.has(name) && Array.isArray(value) && value.length > 0 && emptyWhenOmitted.has(path + "." + name)) {
        entries.push([name, name, []]);
      }
    }
  }
  for (const [name, field, raw] of entries) {
    // The state ID identifies the Terraform instance. An API's id can be
    // an unrelated opaque identifier (for example, a numeric Compute ID).
    if (path === type && name === "id") continue;
    if ((schema || path === type) && !names.has(name)) continue;
    const fieldPath = path + "." + name;
    if (sensitive.has(fieldPath)) continue;
    const attribute = schema?.attributes?.[name];
    if (attribute?.sensitive || attribute?.write_only || (attribute?.computed && !attribute.required && !attribute.optional)) continue;
    const block = schema?.block_types?.[name];
    const nested = attribute?.nested_type;
    const guide = state[name];
    if (block?.nesting_mode === "set" || nested?.nesting_mode === "set" || isCollection(attribute?.type, "set")) sets.add(fieldPath);
    const listMode = block?.nesting_mode ?? nested?.nesting_mode;
    if (isCollection(attribute?.type, "map") || name === "tags" || name === "labels") maps.add(fieldPath);
    const sub = block?.block ?? nested;
    const exemplar = Array.isArray(guide) ? guide.find(object) : undefined;
    const body = (value: unknown, sample: unknown) => object(value)
      ? project(context, value, object(sample) ? sample : {}, sub, fieldPath).values
      : scalar(value, sample, Array.isArray(attribute?.type) ? attribute.type[1] : undefined);
    let value = raw;
    if (type === "aws_security_group" && (name === "ingress" || name === "egress") && Array.isArray(value)) {
      value = securityGroupRules(value, api.GroupId);
    }
    if (fieldPath === "google_storage_bucket.lifecycle_rule.condition.with_state" && typeof value === "boolean") {
      value = value ? "LIVE" : "ARCHIVED";
    }
    if (type.startsWith("aws_") && name === "tags" && Array.isArray(value) && isTags(value)) {
      value = Object.fromEntries(value.filter(object).map((e) => [e.Key ?? e.key, e.Value ?? e.value]));
    }
    if (attribute?.type === "string" || typeof guide === "string") {
      value = scalar(value, guide, attribute?.type);
    } else if (listMode === "map" && object(value)) {
      value = Object.fromEntries(Object.entries(value).map(([k, v]) => [k, body(v, object(guide) ? guide[k] : undefined)]));
    } else if (Array.isArray(value)) {
      const previous = Array.isArray(guide) ? guide : [];
      const key = listKey(type, name);
      const byKey = key && new Map(previous.map((item) => [key(item), item]));
      value = value.map((item, index) => {
        const sample = previous[index] ?? exemplar;
        const projected = body(item, sample);
        const id = key?.(projected);
        const match = id === undefined ? undefined : byKey?.get(id);
        return match === undefined || match === sample ? projected : body(item, match);
      });
    } else if (object(value) && (listMode || Array.isArray(guide) || (!attribute && guide === undefined))) {
      const single = listMode === "single" || listMode === "group";
      const projected = body(value, single ? guide : exemplar);
      if (object(projected) && Object.keys(projected).length === 0 && Object.keys(value).length > 0) continue;
      value = single ? projected : [projected];
    } else {
      value = scalar(value, guide, attribute?.type);
    }
    if (object(value) && maps.has(fieldPath)) {
      // Provider-level labels and tags also appear in the API's map.
      const effective = state[name === "labels" ? "effective_labels" : "tags_all"];
      const configured = object(guide) ? guide : {};
      value = Object.fromEntries(Object.entries(value).filter(([key, entry]) =>
        !sensitive.has(fieldPath + "." + key) &&
        (!object(effective) || Object.hasOwn(configured, key) || effective[key] !== entry)));
    }
    fields[name] = field;
    values[name] = value;
  }
  return { values, fields };
}
