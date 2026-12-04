# emulator-data: Spanner and Bigtable rows that last

## 1. README drafts

### Spanner section: replace the first bullet

- Instances, databases, their DDL and their rows, all of which last. The emulator keeps everything
  in memory. gcp-local records instances and databases after each admin call and creates them again
  when the emulator starts. Rows are saved to a file under the project's state a few seconds after a
  write, and when gcp-local stops, then loaded back once the databases exist again. If gcp-local is
  killed instead of stopped, you lose what was written in the last few seconds. Both SQL dialects work.
  Saving 10,000 rows takes about 0.1 s and loading them about 0.4 s (measured with 5 columns, 1.5 MB).

### Bigtable section: replace the "Tables last, rows don't" bullet

- Tables and rows last. gcp-local records each table's column families, garbage-collection rules and
  deletion protection, and creates the tables again when the emulator starts. Rows (every cell, with its
  timestamp) are saved a few seconds after a write and when gcp-local stops, and loaded back after the
  tables exist. A kill instead of a stop loses the last few seconds of writes. Saving or loading
  10,000 rows takes under 0.1 s.

### Snapshots (where the README lists what a snapshot holds)

`gcp-local snapshot` stops the stack before copying, so Spanner and Bigtable rows are in the snapshot.

## 2. BRIEF drafts

### Phase 21 (Spanner): replace the "Not emulated" first item and add a bullet

- **Rows that last**: the emulator keeps rows in memory. `pkg/spanner/rows.go` saves each database's
  rows to `projects/P/spanner/INSTANCE.DATABASE.rows` (JSON lines: a header per table with its columns
  and Spanner types, then one array of wire-format values per row) from one read-only transaction,
  tables in load order (interleave parents and foreign-key targets first, `tableOrder`), rows in key
  order (`Read` with `AllKeys`), generated columns left out (`INFORMATION_SCHEMA.COLUMNS`,
  `IS_GENERATED`). Done through Google's own client library on a connection of its own, so every
  type, commit timestamps and both dialects work. Writes are noticed in the proxy: Commit and
  BatchWrite (gRPC and REST), and BeginTransaction with partitioned DML (its body is read ahead and
  put back; DML in a read-write transaction ends in a Commit). The database is named by
  `google-cloud-resource-prefix` or `x-goog-request-params` (REST: the path); a write that names none
  saves every database. A database is saved `SaveDelay` (5 s) after its first unsaved write
  (`gcplocal.Dirty`, on the injected clock), after a DDL change (compared in `record`), and on stop.
  After the databases and DDL are created again, the file loads as `InsertOrUpdate` batches of up to
  5,000 cells, tables in file order. A database or instance that is deleted loses its file. If a file
  can't be loaded, the error is logged and that database isn't saved over it until gcp-local
  restarts. A crash loses at most the last 5 s of writes. Snapshots include rows: `snapshot` stops the
  stack, which saves them (tested in `cmd/gcp-local/snapshot_rows_docker_test.go`).

Not emulated (replace the first item): a table with a foreign key to itself whose rows span more than
one load batch (not tried; the check runs at each commit, so it may fail to load); saving a partitioned DML that runs longer than the delay can catch it
half done (the next write or stop saves the rest); and rows of types the emulator can't read back
(TOKENLIST, PROTO and ENUM columns weren't tried).

### Phase 22 (Bigtable): replace "Tables survive restarts, rows don't"

- **Tables and rows survive restarts**: after each CreateTable, ModifyColumnFamilies, UpdateTable or
  DeleteTable the emulator answers, gcp-local records the table's schema (as before). Rows:
  `pkg/bigtable/rows.go` saves each instance's tables to `projects/P/bigtable/INSTANCE.rows` (JSON
  lines: `{"table":ID}`, then `{"k","c":[{"f","q","t","v"}]}` with every cell and its microsecond
  timestamp, bytes as base64) by reading every table with ReadRows through Google's client library.
  Writes are noticed in the proxy: MutateRow, MutateRows, CheckAndMutateRow, ReadModifyWriteRow,
  and the table calls DropRowRange, ModifyColumnFamilies, CreateTable, UpdateTable and DeleteTable.
  The instance is saved 5 s after its first unsaved write (`gcplocal.Dirty`, on the injected clock)
  and on stop, then loaded with MutateRows batches of 1,000 rows once the tables exist. Deleting an
  instance removes its file. A file that can't be loaded isn't saved over until gcp-local restarts.
  A crash loses at most the last 5 s of writes.

## 3. Console needs

None. (The console could show "rows saved at" later; nothing in this change needs it.)

## 4. User-visible strings added (log lines, written to `gcp-local start`'s output)

- `spanner: couldn't save the rows of <database>: <reason>`
- `spanner: couldn't load the saved rows of <database>: <reason>. gcp-local leaves <file> as it is while it runs. Fix or delete that file, then restart gcp-local.`
- `bigtable: couldn't save the rows of <instance>: <reason>`
- `bigtable: couldn't load the saved rows of <instance>: <reason>. gcp-local leaves <file> as it is while it runs. Fix or delete that file, then restart gcp-local.`

Reasons are wrapped errors such as `read the columns: ...`, `read table <name>: ...`, `table <name>: ...`.
Copy review: facts checked against the code (what the file is, that it is left alone while running);
the next step is named; one name per thing (rows, saved, loaded).
