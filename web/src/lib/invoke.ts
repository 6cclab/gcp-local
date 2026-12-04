// The requests the Invoke tab sends. Events go to the function's event
// endpoint as the Pub/Sub push local-stack's Eventarc plumbing receives, so
// the function gets exactly the CloudEvent a real delivery makes; HTTP
// calls go to the function's or service's URL.

import { encodeText, parsePairs } from "./text";

export type Kind = "pubsub" | "storage" | "firestore" | "http";

interface EventTrigger {
  eventType?: string;
  pubsubTopic?: string;
  eventFilters?: { attribute: string; value: string }[];
}

/** What calls a function: Pub/Sub, a Cloud Storage change, Firestore, or
 *  HTTP. */
export function triggerKind(fn: { eventTrigger?: EventTrigger }): Kind {
  const t = fn.eventTrigger;
  if (!t) return "http";
  if (t.eventType?.startsWith("google.cloud.storage.object.v1.")) return "storage";
  if (t.eventType?.startsWith("google.cloud.firestore.")) return "firestore";
  return "pubsub";
}

const storageNotifications: Record<string, string> = {
  "google.cloud.storage.object.v1.finalized": "OBJECT_FINALIZE",
  "google.cloud.storage.object.v1.deleted": "OBJECT_DELETE",
  "google.cloud.storage.object.v1.archived": "OBJECT_ARCHIVE",
  "google.cloud.storage.object.v1.metadataUpdated": "OBJECT_METADATA_UPDATE",
};

export interface Call {
  path: string; // on the functions or run port
  method: string;
  headers: Record<string, string>;
  body: string;
}

/** The event delivery for a function with an event trigger. `data` is
 *  the message data for Pub/Sub, the object name for Cloud Storage. */
export function eventCall(fnName: string, fn: { eventTrigger?: EventTrigger }, data: string, attributes: string, id: string, now: Date): Call {
  const t = fn.eventTrigger ?? {};
  const message: Record<string, unknown> = { messageId: id, publishTime: now.toISOString() };
  if (triggerKind(fn) === "storage") {
    const bucket = t.eventFilters?.find((f) => f.attribute === "bucket")?.value ?? "";
    const object = { bucket, name: data, contentType: "text/plain", size: "0", timeCreated: now.toISOString(), updated: now.toISOString(), generation: String(now.getTime()) };
    message.data = encodeText(JSON.stringify(object));
    message.attributes = { eventType: storageNotifications[t.eventType ?? ""] ?? "OBJECT_FINALIZE", bucketId: bucket, objectId: data, eventTime: now.toISOString() };
  } else {
    message.data = encodeText(data);
    message.attributes = parsePairs(attributes);
  }
  return {
    path: `/_eventarc/${fnName}`,
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ message, subscription: `${fnName.split("/locations/")[0]}/subscriptions/local-stack-console` }),
  };
}

/** The path of a function's or service's URL, with an extra path after it. */
export function httpPath(url: string, extra: string): string {
  const base = url.replace(/^[a-z]+:\/\/[^/]+/, "").replace(/\/$/, "");
  const tail = extra.trim();
  return base + (tail === "" || tail === "/" ? "/" : tail.startsWith("/") ? tail : "/" + tail);
}

/** "312 ms", "2.4 s". */
export function duration(ms: number): string {
  return ms < 1000 ? `${Math.round(ms)} ms` : `${(ms / 1000).toFixed(1)} s`;
}
