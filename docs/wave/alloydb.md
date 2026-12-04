# AlloyDB (wave 1, slug `alloydb`)

Service name `alloydb` (appended to `localstack.ServiceNames` after `bigquery`; the lead fixes
the order when merging). Package `pkg/alloydb`.

## 1. README section draft

### AlloyDB

The AlloyDB Admin API (v1, gRPC and REST) runs on its own port. Each cluster's PRIMARY instance
is a real PostgreSQL server in a Docker container (`postgres:14`, `:15` or `:16`, by
`databaseVersion`), so `local-stack pull alloydb` fetches those images.

Point Go clients at it with the endpoint of the `alloydb` service:

```go
client, err := alloydb.NewAlloyDBAdminRESTClient(ctx, ep.REST("alloydb")...) // or NewAlloyDBAdminClient with ep.GRPC("alloydb")
```

Terraform's `google_alloydb_cluster`, `google_alloydb_instance`, `google_alloydb_user` and
`google_alloydb_backup` work through `local-stack terraform` (it sets `alloydb_custom_endpoint`).
See `examples/terraform/alloydb`. `local-stack gcloud` sets the `alloydb` endpoint override (not tried
against gcloud).

**Connecting.** The AlloyDB Auth Proxy and the language connectors aren't emulated. Read the
address from `instances.getConnectionInfo` (or the instance's `ipAddress`) and connect to it with
any PostgreSQL driver. The API has no field for a port, so `ipAddress` and `publicIpAddress` hold
`host:port`, for example `127.0.0.1:5432`. A cluster asks for port 5432 first and takes another
free port when 5432 is taken (Cloud SQL's server may have it); it keeps its port across restarts.

```go
info, _ := client.GetConnectionInfo(ctx, &alloydbpb.GetConnectionInfoRequest{Parent: instanceName})
db, _ := sql.Open("pgx", "postgres://app:secret@"+info.IpAddress+"/postgres?sslmode=disable")
```

**What's emulated**

- Clusters: create, get, list, update, delete (with `force`), restore from a backup. The initial
  user (default `postgres`) is created in PostgreSQL with its password. Network config, labels,
  `continuousBackupConfig` and `automatedBackupPolicy` are stored and returned.
- Instances: a PRIMARY instance starts the cluster's server. READ_POOL instances serve the
  primary's data from the primary's server (no second server replicates it). `failover`,
  `restart` and `injectFault` finish at once and change nothing.
- Users: built-in users (`ALLOYDB_BUILT_IN`) are PostgreSQL logins with their passwords and
  `databaseRoles` (`alloydbsuperuser` exists). Update changes the password and the roles.
- Backups: on-demand backups copy the cluster's data (`pg_dumpall` in a container of the same
  image). Restoring a cluster from a backup loads that data into the new cluster's server, users
  included. A backup's `local-stack.dev/data` annotation says `copied` or why not.
- Data lasts across `local-stack stop` and `start`, as Cloud SQL's does. Deleting the primary
  instance keeps the cluster's data for the next primary; deleting the cluster removes it.

**Not emulated:** the Auth Proxy and connectors; read replication (a read pool is the primary's
address); secondary clusters, cross-region replication, promote and switchover; IAM database
users; continuous backups and restore to a point in time; automated backups (the policy is kept,
no backup runs); export and import; upgrade; `executeSql`; database flags (kept, not applied to
PostgreSQL); machine sizes (kept, the container isn't limited); PostgreSQL 13, 17 and 18.

## 2. BRIEF phase draft

**Phase N: AlloyDB** (`pkg/alloydb`, service `alloydb`)

Built:
- AlloyDB Admin API v1 over gRPC and REST (`pkg/rest` transcoding from the proto's
  `google.api.http` annotations; operations under `/v1/projects/*/locations/*/operations/*`).
  Clusters, instances, users and backups are LROs or calls on one `Service`, stored per project
  in SQLite (`alloydb_clusters`, `alloydb_instances`, `alloydb_backups`, `alloydb_operations`).
- A cluster's PRIMARY instance runs `postgres:14|15|16` in Docker, labelled `local-stack.kind=alloydb`;
  data lives in `projects/<p>/alloydb/<location>/<cluster>/data` and outlives the primary.
  Setup script on first start: `alloydbsuperuser` role (owns the `postgres` database) and the
  initial user. `pkg/cloudsql` exports `DialPostgres`, `ExecFormat`, `PostgresErr` and
  `AdminUser`, which the package shares with Cloud SQL.
- `getConnectionInfo` and `Instance.ipAddress` carry `127.0.0.1:port`.
- Users are read from and written to PostgreSQL (`pg_roles`, `pg_auth_members`).
- Backups: `pg_dumpall` in a one-shot container into `projects/<p>/alloydb-backups/...`; restore
  puts the dump in the new server's init directory as `restore.dump` with a `10-restore.sh`
  (not `*.sql`, which the image would run and stop on its first error).
- Local restarts: primaries restart on `Open` (instance state MAINTENANCE until the server
  answers); creates and backups that local-stack stopped in the middle of fail with ABORTED and
  are removed.
- Terraform: `alloydb_custom_endpoint` (`/v1/`); `examples/terraform/alloydb` (cluster, primary,
  user, backup) with an acceptance check that logs in with pgx.

Not emulated: Auth Proxy and connectors; read replication (a read pool answers with the
primary's address); secondary clusters, promote, switchover; IAM users; PITR and continuous
backups; scheduled backups; export, import, upgrade, `executeSql`; applying database flags;
PostgreSQL 13, 17, 18. `Cluster.etag` is left empty, because the Terraform provider treats it
as a setting and plans to remove it.

## 3. Console needs

Discovery collections (alloydb.googleapis.com v1):
- `alloydb projects.locations.clusters`
- `alloydb projects.locations.clusters.instances`
- `alloydb projects.locations.clusters.users`
- `alloydb projects.locations.backups`

A per-cluster row can show: id, location, `databaseVersion`, primary instance state, and the
address (`ipAddress`, `host:port`). The service has no `Summaries` method yet; the lead can model
one on `cloudsql.Summaries` (list clusters, then `ListInstances` of each) or call the REST API.

## 4. User-visible strings added

Errors (gRPC status messages and REST error bodies):

- `Invalid parent %q: use projects/PROJECT_ID/locations/REGION.`
- `Invalid parent %q: name a region, not -.`
- `Invalid parent %q: use projects/PROJECT_ID/locations/REGION/clusters/CLUSTER_ID.`
- `Invalid %s ID %q: use 1 to 63 lowercase letters, digits and hyphens, starting with a letter and not ending with a hyphen.`
- `Invalid cluster name %q: use projects/PROJECT_ID/locations/REGION/clusters/CLUSTER_ID.`
- `Invalid cluster name %q: name a region, not -.`
- `Invalid %s name %q: use projects/PROJECT_ID/locations/REGION/clusters/CLUSTER_ID/%s/ID.`
- `Invalid backup name %q: use projects/PROJECT_ID/locations/REGION/backups/BACKUP_ID.`
- `Invalid backup name %q: name a region, not -.`
- `Cluster %s doesn't exist.` / `Cluster %s already exists.`
- `Instance %s doesn't exist in cluster %s.` / `Instance %s already exists in cluster %s.`
- `User %s doesn't exist.` / `%s already exists.` / `%s doesn't exist.`
- `Backup %s doesn't exist.` / `Backup %s already exists.`
- `local-stack runs POSTGRES_14, POSTGRES_15 and POSTGRES_16. database_version %v isn't one of them.`
- `local-stack can't create a cluster from a migration or a Cloud SQL backup. Restore a cluster from an AlloyDB backup, or create an empty one.`
- `To create a cluster from a backup, call RestoreCluster (restore_backup_source in Terraform), not CreateCluster.`
- `local-stack doesn't run secondary clusters. Create a primary cluster.`
- `local-stack doesn't run secondary instances. Create a PRIMARY or READ_POOL instance.`
- `Invalid initial_user %q: use letters, digits, underscores, dots and hyphens, starting with a letter or underscore.`
- `Cluster %s still has %d instance(s). Delete them first, or delete the cluster with force.`
- `Field %s can't be updated. You can update %s.`
- `The update_mask in the request is empty, and the cluster|instance|user|backup sets no field to update.`
- `instance_type is required: use PRIMARY or READ_POOL.`
- `read_pool_config is for READ_POOL instances. Remove it from a PRIMARY instance.`
- `read_pool_config is for READ_POOL instances. A PRIMARY instance doesn't have it.`
- `A READ_POOL instance needs read_pool_config.node_count of at least 1.`
- `Cluster %s already has a primary instance, %s. A cluster has one.`
- `Cluster %s has no READY primary instance. Wait until the primary instance is READY (create it first if it doesn't exist), then create the read pool.`
- `Instance %s is the primary and the cluster still has read pool instances. Delete them first.`
- `Instance %s is %v: wait until it's READY to update it.` / `...wait until it's READY.`
- `%s applies to the primary instance. %s is a %v instance.`
- `Instance %s is %v, so it has no address yet. Wait until it's READY.`
- `Instance %s couldn't be created: %v` / `Instance %s was deleted before it finished being created.` /
  `Cluster %s was deleted before instance %s was created.`
- `local-stack stopped before this finished. Try again.`
- `local-stack is stopping.`
- `Cluster %s has no running primary instance, so it has no users yet. Create the primary instance first.`
- `Cluster %s has no running primary instance, so there's no data to back up. Create the primary instance first.`
- `The server of cluster %s is still starting. Try again in a moment.` /
  `The server of cluster %s isn't running: %v`
- `Invalid user ID %q: use letters, digits, underscores, dots and hyphens, starting with a letter or underscore. Names that start with pg_, and local_stack_admin, are reserved.`
- `local-stack doesn't run IAM database users. Use user_type ALLOYDB_BUILT_IN with a password.`
- `Role %s doesn't exist. Use alloydbsuperuser, or a role you created.`
- `The server refused the change: %v` / `Couldn't list the users: %v` / `Couldn't read the user: %v`
- `cluster_name is required: name the cluster to back up.`
- `local-stack takes ON_DEMAND backups. Backup type %v isn't supported.`
- `Backup %s is %v: wait until it's READY to restore it.`
- `Backup %s was taken on %v. Restore it to a cluster with the same database_version.`
- `Backup %s is still being created. Wait until it's READY to delete it.`
- `Backup %s was deleted before it finished being created.`
- `local-stack restores a cluster from a backup (backup_source). Restoring to a point in time isn't supported.`
- Server start: `the image %s couldn't be pulled: %v`, `the server couldn't start: %v`,
  `the server didn't accept logins in %v: %v`, `no container runtime is set up`.

Other:
- Backup annotation `local-stack.dev/data`: `copied`, or `not copied: <reason>`
  (for example `not copied: pg_dumpall exited with 1: <last lines>`).
- `local-stack pull` help text now lists `alloydb`.
- Log lines: `alloydb: <cluster>: <error>`, `alloydb: backup <id> holds no data: <reason>`.
