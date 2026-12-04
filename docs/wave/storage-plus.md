# Cloud Storage data protection (storage-plus)

## 1. README section draft

### Data protection in Cloud Storage

Cloud Storage keeps what GCS keeps for objects you want to protect. Point Google's client or Terraform at the
`storage` port as for any other bucket; nothing else to set up, except Cloud KMS keys for encryption.

- **Retention policy.** `retentionPolicy.retentionPeriod` on a bucket. Objects can't be deleted or overwritten
  until `retentionExpirationTime` (created time plus the period). `POST /b/BUCKET/lockRetentionPolicy` (the Go
  client's `LockRetentionPolicy`, Terraform's `is_locked`) makes the policy permanent: it can be extended, not
  shortened or removed.
- **Holds.** `temporaryHold` and `eventBasedHold` on objects, `defaultEventBasedHold` on the bucket. A held
  object can't be deleted or overwritten. Releasing an event-based hold starts the retention clock from that
  moment.
- **Object retention.** Create the bucket with object retention on (`enable_object_retention` in Terraform,
  `SetObjectRetention(true)` in Go), then give objects `retention {mode, retainUntilTime}`. An Unlocked retention
  can be removed, reduced or locked by an update with `overrideUnlockedRetention=true`; a Locked one can only
  be extended. Deleting a retained object before its time fails; making it noncurrent in a versioned bucket works.
- **Soft delete.** On by default, 7 days, as in GCS. A deleted or overwritten object stays hidden until its
  hard delete time. List with `softDeleted=true`, restore with `POST /b/BUCKET/o/OBJECT/restore?generation=N`
  (the Go client's `Restore`). A restored object is a new generation. `retentionDurationSeconds: 0` turns it off,
  and a policy change only affects objects deleted afterwards. Time is the stack's clock; expired objects are
  purged the next time the bucket is read or written. Soft-deleted objects stay on disk until then.
- **Cloud KMS keys (CMEK).** `encryption.defaultKmsKeyName` on a bucket, `kmsKeyName` on an upload. The key
  must exist in local-stack's Cloud KMS, and the project's Cloud Storage service agent
  (`google_storage_project_service_account` gives its address) needs
  `roles/cloudkms.cryptoKeyEncrypterDecrypter` on it. Objects record the key version. Reading or writing with
  a disabled or destroyed key version fails with 400, "Cloud KMS key is disabled, destroyed, or scheduled to be
  destroyed." Bytes on disk are not encrypted with the key.
- **Customer-supplied keys (CSEK).** `x-goog-encryption-*` headers. The object records the key's SHA-256 and
  reads need the same key (400 otherwise). Bytes on disk are not encrypted.

Not emulated: Autoclass, Storage Insights, hierarchical namespace, anywhere caches, soft-deleted *buckets*,
bulk restore, key location checks (a bucket in `US` can use a key in any location).

## 2. BRIEF phase draft

**Phase N: Cloud Storage data protection**

Built:
- Bucket retention policies with `effectiveTime`, `lockRetentionPolicy` (needs `ifMetagenerationMatch`), a locked
  policy that only grows; objects show `retentionExpirationTime` and refuse delete, overwrite and archive before it
  with GCS's 403.
- Object `temporaryHold`, `eventBasedHold`, bucket `defaultEventBasedHold`; releasing an event-based hold restarts the
  retention clock.
- Object retention (`objectRetention` bucket mode, per-object `retention`, `overrideUnlockedRetention` on patch).
- Soft delete (default 7 days, 0 or 7-90 days), `softDeleted=true` listing and get, `restore`, purge on the clock,
  `softDeleteTime` and `hardDeleteTime`.
- CMEK through `Keys`, an interface Cloud Storage takes from Cloud KMS (`storage.Service.SetKeys`, the way
  notifications get Pub/Sub): key must exist, be usable and be shared with the storage service agent; reads fail when
  the version is disabled or destroyed.
- CSEK: key hash recorded, required on reads and on copy sources.
- Terraform example `examples/terraform/storage-protect` with acceptance checks through the Go client.

Not emulated: encrypting bytes on disk with either kind of key, key location checks, soft-deleted buckets, bulk restore,
Autoclass, Storage Insights, HNS, anywhere caches.

## 3. Console needs

Resource collections from the Storage discovery document (no new ones): `buckets` and `objects` gain fields.
- bucket: `retentionPolicy`, `defaultEventBasedHold`, `softDeletePolicy`, `objectRetention`, `encryption`.
- object: `eventBasedHold`, `temporaryHold`, `retention`, `retentionExpirationTime`, `softDeleteTime`,
  `hardDeleteTime`, `kmsKeyName`, `customerEncryption`.
- The object list wants a "Show deleted" toggle (`softDeleted=true`) with a Restore action.
- `Service.ListSoftDeleted(bucket, prefix)`, `Service.RestoreObject(bucket, name, generation, conds, copySourceACL)`
  for the console's own use (`pkg/console` holds a `*storage.Service`).

## 4. User-visible strings added

Errors (pkg/storage/protect.go, service.go):
- `Object 'B/O' is under active Temporary hold and cannot be deleted, overwritten or archived until hold is removed.`
- `Object 'B/O' is under active Event-Based hold and cannot be deleted, overwritten or archived until hold is removed.`
- `Object 'B/O' is subject to bucket's retention policy and cannot be deleted, overwritten or archived until TIME`
- `Object 'B/O' is subject to object retention and cannot be deleted or overwritten until TIME`
- `Invalid retention period. Use a whole number of seconds from 1 to 3155760000.`
- `The bucket's retention policy is locked. Its retention period can be increased, not reduced.`
- `The bucket's retention policy is locked. It can't be removed.`
- `The bucket has no retention policy to lock.`
- `Required parameter: ifMetagenerationMatch`
- `Required parameter: generation` (restore)
- `Invalid soft delete retention duration. Use 0 to turn soft delete off, or 7 to 90 days in seconds (604800 to 7776000).`
- `Invalid retention mode. Use Unlocked or Locked.`
- `Invalid retainUntilTime. Use an RFC 3339 timestamp.`
- `The retainUntilTime must be in the future.`
- `The retainUntilTime can be at most 100 years from now.`
- `This bucket doesn't have object retention enabled. Enable it when you create the bucket.`
- `An object with an event-based hold can't have a retention configuration.`
- `The object's retention is locked. It can't be removed.`
- `The object's retention is locked. Its retain-until time can be extended, not reduced.`
- `To remove or reduce unlocked retention, or to lock it, set overrideUnlockedRetention=true.`
- `The Cloud KMS key K doesn't exist. Create it in Cloud KMS first.`
- `Permission denied on Cloud KMS key. Please ensure that your Cloud Storage service account has been authorized to use this key: grant SA the role ROLE on it.`
- `Cloud KMS key is disabled, destroyed, or scheduled to be destroyed.`
- `An object can't use both a Cloud KMS key and a customer-supplied key.`
- `Customer-supplied encryption needs x-goog-encryption-algorithm: AES256.`
- `The encryption key must be a base64-encoded 32-byte AES-256 key.`
- `The encryption key's SHA-256 hash doesn't match the key.`
- `The object is encrypted with a customer-supplied key. Send the key in the x-goog-encryption-* headers.`
- `The encryption key doesn't match the one the object was written with.`
- `The object isn't encrypted with a customer-supplied key, but the request sent one.`

Wording sources: the Temporary hold message is quoted in a Google lab transcript, the Event-Based hold and bucket
retention messages follow it and a client-library test, the Cloud KMS disabled-key text is from Google's XML API
error table. The others are local-stack's own wording; GCS's exact text was not found.

Terraform example: `examples/terraform/storage-protect/main.tf` (comments only).
