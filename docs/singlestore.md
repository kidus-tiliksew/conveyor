# SingleStore operations

Select `database.backend: singlestore` and supply the connection with `CONVEYOR_DATABASE_URL`.
The backend accepts SingleStore/MySQL URLs and MySQL DSNs.
`conveyor init`, `conveyor user issue-link`, and `conveyord` use the same backend factory.
Conveyor does not import PostgreSQL state.

Current audit events use the operator-created `events_columnstore`.
Most application state uses rowstore tables.
On a new database, startup creates eligible tables as columnstore: history tables and some mutable tables that have at most one unique key and no reader that locks their rows with `FOR UPDATE`.
`task_context_proposals` is the one exception: it is columnstore although `FOR UPDATE` reads it, because each such read first locks the owning `tasks` or `planning_sessions` row in the same transaction (DEC-139(2)).
Startup never converts or rekeys an existing table, so a database created before this layout keeps its rowstore tables until an operator converts them (DEC-139(3)).
An operator converts an existing database to the hybrid layout with the [hybrid columnstore migration](sql/columnstore-migration/README.md).
That layout keeps small, hot OLTP tables in rowstore, keeps `task_specs`, `system_design_versions`, and `requirement_versions` in rowstore, and moves 9 large blob and verification tables to columnstore with no primary or unique key: the verification context, evidence, publication delivery, publication, attempt, selection, evidence link, and permission grant tables, plus `artifacts`.
A new database creates those 9 tables the same way, with only a sort key and `SHARD KEY (workspace_id)`.
Run the migration only after the release that writes these tables without a unique key is deployed.
That release inserts an artifact only when a check under its artifact key lock finds no row, so a repeated write of the same artifact keeps the stored row.
It updates a verification context, attempt, or publication delivery when its row exists and inserts it when it does not, under the held task or pull-request delivery lock (DEC-139(2)).
`task_event_positions` is a rowstore support table that holds one task-event counter row per workspace.
Every transaction that commits a task event advances the counter of each workspace it wrote a task event in once, just before it commits, and the peer check reads the counters.
A workspace's first task-event commit inserts its counter at position 1; when two first commits race on that insert, the one that loses runs the counter update again in the same transaction and takes the next position, so neither caller sees an error.
The counter alone does not show that a peer can see the events it counts: the counter row is sharded by workspace and an event row by its task, so a peer can read an advanced counter before the event rows are visible to it.
`task_event_witnesses` (migration 0046) is a rowstore support table sharded by workspace like the counter.
Each row holds a workspace, a position, and the shard key and ID of one task event; the transaction that advances a workspace's counter writes one row for each task event it counts there, at the position it took.
The peer check reads the witness rows above the position it last accepted for each workspace and joins each one to its event row.
It walks the witnessed positions up to the counter in order and accepts each one until it reaches a position with a witness whose event row it cannot see yet; a position that has no witness row is never accepted itself.
A writer prunes witnesses only when its new position is a multiple of 64, while it holds the workspace's counter row lock and before it writes its own witnesses.
That prune deletes, oldest first, at most 1000 earlier witnesses of the workspace whose event rows the writer can read.
A witness whose event the writer cannot see stays for a later prune, and the counter's latest position keeps its witnesses until a later commit, so the rows a workspace keeps depend on its workload.
At each start, `conveyord` checks the lifecycle history of each workspace and records one correction for each new fault.
`lifecycle_audit_heads` and `lifecycle_audit_states` (migration 0078) are rowstore support tables that hold the progress of that check, so a repeated start reads only new events.
The check finds new events through the counters in `workspace_activity_revisions` and `task_event_positions`, which every Conveyor commit advances.
An event that you insert into `events_columnstore` yourself does not advance them, so a start cannot see it.
Before you import events, stop every Conveyor process that writes to the database, and wait until the import has committed and a new connection can read its rows.
Then clear the progress of each affected workspace before you start Conveyor again:

```sql
DELETE FROM lifecycle_audit_heads WHERE workspace_id = '<workspace-id>';
```

The next start then checks the whole history of that workspace.
The two tables hold no history of their own, so this statement loses no record.
For existing databases and fresh installations, see the [events preparation guide](singlestore-events-cutover.md).
Startup applies pending numbered migrations and refuses a missing or incompatible event table.
It does not copy, rename, or drop event tables or synchronize allocators.
Published migration files are append-only: a correction is a new numbered file.
The one exception is the edit of migrations 0001, 0009, 0011 to 0015, 0023, 0024, 0029, 0037, and 0040 that made eligible tables columnstore on new databases; startup accepts each of those files' earlier published checksums beside its current one, so an existing database keeps its ledger rows and tables (DEC-139(1)).

A connection requests protocol compression by default.
For `conveyord`, `database.singlestore_compress` in the deployment file wins, then `CONVEYOR_SINGLESTORE_COMPRESS`, then the connection string's `compress` parameter, then `true`.
`conveyor init` and `conveyor user` read only the `compress` parameter, then `true`.
A server that does not negotiate compression leaves the connection uncompressed with no error, and `conveyord` logs whether compression was requested and negotiated once at startup.
See [Database selection](configuration.md#database-selection) for the full rules.

Workspace data is scoped by `workspace_id`.
The server must use UTC; outgoing timestamps are truncated to microseconds.
Go transactions enforce the constraints unavailable in SingleStore, and failed event writes roll back their associated entity change.
Statement arguments are interpolated by the driver to avoid unsupported long-data prepared statements.

Isolated SingleStore CI jobs run the store and event-log conformance packs plus CLI and daemon integration tests.
PostgreSQL remains the behavioral reference.
Local conformance does not measure a production cluster's capacity, query plans, or failover behavior.
