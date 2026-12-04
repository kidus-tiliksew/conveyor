# Hybrid columnstore migration

[01-hybrid-columnstore-migration.sql](01-hybrid-columnstore-migration.sql) is an operator-run script.
Conveyor startup never runs it, because startup never converts or rekeys an existing table (DEC-139(3)).

## Hybrid layout

Small, hot OLTP tables (each under about 80 MB) stay in rowstore.
They take frequent point updates and `FOR UPDATE` locks.
`task_specs`, `system_design_versions`, and `requirement_versions` (about 43 MB in total) also stay in rowstore.

The 9 large blob and verification tables (about 2.49 GB of memory in total) move to columnstore:

| Table | Sort key |
|---|---|
| `verification_contexts` | `workspace_id`, `task_id`, `id` |
| `verification_evidence` | `workspace_id`, `task_id`, `context_id`, `id` |
| `artifacts` | `workspace_id`, `created_at`, `id` |
| `verification_publication_deliveries` | `workspace_id`, `pr_key`, `generation` |
| `verification_publications` | `workspace_id`, `task_id`, `context_id`, `id` |
| `verification_attempts` | `workspace_id`, `task_id`, `context_id`, `id` |
| `verification_selections` | `workspace_id`, `task_id`, `context_id`, `id` |
| `verification_evidence_links` | `workspace_id`, `task_id`, `context_id`, `id` |
| `verification_permission_grants` | `workspace_id`, `task_id`, `context_id`, `id` |

Each columnstore table has a sort key and `SHARD KEY (workspace_id)`, and no primary or unique key.
A unique key on a columnstore table keeps a hash index that grows with the table.
Conveyor writes these tables under a lock it already holds, so it does not need the key (DEC-139(2)):

- An artifact is inserted only when a check under its artifact key lock finds no row.
- A verification context, attempt, or publication delivery is updated when its row exists and inserted when it does not, under the held task or pull-request delivery lock.

A new database creates these 9 tables in this layout.

## When to run it

Run the script only after the Conveyor release that writes these tables without a unique key is deployed.
Earlier releases write with `INSERT IGNORE` or `ON DUPLICATE KEY UPDATE`.
Without a unique key, those statements insert a second row instead of keeping or updating the first one.

## How each table moves

For each table, the script does these steps:

1. Create a `<table>_cs` columnstore copy with the same columns, a sort key, and a shard key.
2. Copy the rows. Generated `read_at` columns are left out, so SingleStore computes them again.
3. Compare row counts, and look for missing, extra, or duplicate IDs. Stop if any query returns a difference.
4. Rename the old table to `<table>_rowstore_bak` and the copy to `<table>`.
5. Drop the backup. Before this drop, the rollback comment beside it restores the old table.

Stop Conveyor writers while the script copies and renames the tables.
If migrations after 0015 added columns, run `SHOW CREATE TABLE <table>;` and update the script first.

## Earlier backup tables

The `*__rowstore_old` tables from an earlier conversion attempt are already dropped.
This script does not create or drop them.
