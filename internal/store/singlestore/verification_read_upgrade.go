package singlestore

import "context"

// historicalVerificationReadTable is one verification table that published
// migration 0011 created as rowstore without read_at, and to which published
// 0013 added read_at and the read-page key.
type historicalVerificationReadTable struct {
	table, source, key string
}

// historicalVerificationReadTables lists the tables whose read_at column the
// edited 0011 creates on a new database and the edited 0013 no longer adds
// (DEC-139(1)). source is the JSON path of the timestamp read_at orders by.
var historicalVerificationReadTables = []historicalVerificationReadTable{
	{"verification_contexts", "'CreatedAt'", "workspace_id,task_id,read_at,id"},
	{"verification_attempts", "'StartedAt'", "workspace_id,task_id,context_id,read_at,id"},
	{"verification_evidence", "'Envelope','received_at'", "workspace_id,task_id,context_id,read_at,id"},
	{"verification_publications", "'CreatedAt'", "workspace_id,task_id,context_id,read_at,id"},
}

// addColumn returns the statement published 0013 ran to add read_at: fixed
// UTC nanoseconds keep timestamp order without timezone casts.
func (t historicalVerificationReadTable) addColumn() string {
	value := "JSON_EXTRACT_STRING(body," + t.source + ")"
	return "ALTER TABLE " + t.table + " ADD COLUMN read_at AS (CASE WHEN COALESCE(" + value + ",'')='' THEN '1970-01-01T00:00:00.000000000Z' ELSE CONCAT(LEFT(" + value + ",19),'.',RPAD(REPLACE(REPLACE(SUBSTRING(" + value + ",20),'Z',''),'.',''),9,'0'),'Z') END) PERSISTED VARCHAR(30) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin"
}

// historicalVerificationSealingKey is the key published 0012 created on the
// rowstore verification_contexts table.
var historicalVerificationSealingKey = historicalRowstoreKey{"verification_contexts", "verification_contexts_sealing", "workspace_id,task_id,state"}

// historicalRowstoreKey is a secondary key a published migration created on a
// table that published 0011 made rowstore.
type historicalRowstoreKey struct{ table, name, columns string }

func (k historicalRowstoreKey) create() string {
	return "CREATE INDEX " + k.name + " ON " + k.table + "(" + k.columns + ")"
}

// migrateHistoricalVerificationSealing runs before file 0012. A database that
// applied published 0011 holds verification_contexts as rowstore, and the
// edited 0012 no longer creates the sealing key published 0012 created there.
// A new database's columnstore table gets nothing (DEC-139(2)).
func (s *Store) migrateHistoricalVerificationSealing(ctx context.Context) error {
	return s.addHistoricalRowstoreKey(ctx, historicalVerificationSealingKey)
}

// migrateHistoricalVerificationReads runs before file 0013. A database that
// applied published 0011 holds these tables as rowstore without read_at, and
// the edited 0013 no longer adds the column, which the verification list
// reads select. Each table gets read_at when it has none and, while it is
// rowstore, the read-page key published 0013 created, so the upgrade reaches
// the schema published 0013 built. A new database's columnstore tables have
// read_at from 0011 and get nothing. SingleStore DDL commits implicitly and has
// no IF NOT EXISTS for either step, so each is checked in information_schema
// first and a restart adds only what is missing (component-persistence
// invariant 32).
func (s *Store) migrateHistoricalVerificationReads(ctx context.Context) error {
	for _, t := range historicalVerificationReadTables {
		exists, err := s.columnExists(ctx, t.table, "read_at")
		if err != nil {
			return err
		}
		if !exists {
			if _, err = s.db.ExecContext(ctx, t.addColumn()); err != nil {
				return err
			}
		}
		if err = s.addHistoricalRowstoreKey(ctx, historicalRowstoreKey{t.table, t.table + "_read_page", t.key}); err != nil {
			return err
		}
	}
	return nil
}

// addHistoricalRowstoreKey creates key when its table is rowstore and has no
// key of that name. A columnstore table is ordered by its sort key and gets
// no secondary key.
func (s *Store) addHistoricalRowstoreKey(ctx context.Context, key historicalRowstoreKey) error {
	columnstore, err := s.hotReadTableColumnstore(ctx, key.table)
	if err != nil || columnstore {
		return err
	}
	var exists int
	if err = backendRow(ctx, s.db, `SELECT COUNT(*) FROM information_schema.statistics WHERE table_schema=DATABASE() AND table_name=? AND index_name=?`, key.table, key.name).Scan(&exists); err != nil {
		return err
	}
	if exists != 0 {
		return nil
	}
	_, err = s.db.ExecContext(ctx, key.create())
	return err
}
