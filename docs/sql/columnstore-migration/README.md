# Hybrid columnstore migration

[01-hybrid-columnstore-migration.sql](01-hybrid-columnstore-migration.sql) is an operator-run script.
Conveyor startup never runs it, because startup never converts or rekeys an existing table (DEC-139(3)).

## Hybrid layout

Small, hot OLTP tables (each under about 80 MB) stay in rowstore.
They take frequent point updates and `FOR UPDATE` locks.

The 12 large blob, verification, and version tables (about 2.5 GB of memory in total) move to columnstore:

| Wave | Table |
|---|---|
| A | `verification_contexts` |
| A | `verification_evidence` |
| A | `verification_publication_deliveries` |
| A | `verification_publications` |
| A | `verification_attempts` |
| A | `verification_selections` |
| A | `verification_evidence_links` |
| A | `task_specs` |
| A | `verification_permission_grants` |
| A | `system_design_versions` |
| A | `requirement_versions` |
| B | `artifacts` |

## How each table moves

For each table, the script does these steps:

1. Create a `<table>_cs` columnstore copy with the same columns and keys.
2. Copy the rows. Generated `read_at` columns are left out, so SingleStore computes them again.
3. Compare row counts and look for missing or extra rows. Stop if any query returns a difference.
4. Rename the old table to `<table>_rowstore_bak` and the copy to `<table>`.
5. Drop the backup. Before this drop, the rollback comment beside it restores the old table.

Stop Conveyor writers while a wave copies and renames its tables.
If migrations after 0015 added columns, run `SHOW CREATE TABLE <table>;` and update the script first.

## Wave A and Wave B

Wave A is safe to run on any release.

Wave B converts `artifacts`.
Run it only after the release in which `insertArtifactTx` writes with `INSERT IGNORE INTO artifacts` is deployed.
Earlier releases write with `ON DUPLICATE KEY UPDATE id=VALUES(id)`.
SingleStore refuses that update on a columnstore table, because it changes a primary or shard key column.

## Earlier backup tables

The `*__rowstore_old` tables from an earlier conversion attempt are already dropped.
This script does not create or drop them.
