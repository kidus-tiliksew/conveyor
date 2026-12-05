package singlestore

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/kidus-tiliksew/conveyor/internal/eventlog/s2log"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// activityGlobalUsers keys the revision row that every write to users
// advances. users carries no workspace, and a person's row is served to each
// workspace that binds or assigns them (store.ActivityScopeMember).
const activityGlobalUsers = "__global_users__"

// errActivityWriteWithoutWorkspace refuses a covered write whose workspace is
// unknown, which would otherwise leave the Board's validation stale.
var errActivityWriteWithoutWorkspace = errors.New("activity validation: covered write without a workspace")

// activityRevisionKey returns the workspace_activity_revisions row a write to
// table advances, or "" when table is not in store.ActivityValidationTables or
// every assigned column is excluded from the signature. columns is nil for an
// INSERT or DELETE, which changes the row set.
func activityRevisionKey(table, workspace string, columns []string) (string, error) {
	for _, covered := range store.ActivityValidationTables {
		if covered.Name != table {
			continue
		}
		if columns != nil && !slices.ContainsFunc(columns, func(column string) bool { return !slices.Contains(covered.Exclude, column) }) {
			return "", nil
		}
		if table == "users" {
			return activityGlobalUsers, nil
		}
		if workspace == "" {
			return "", errActivityWriteWithoutWorkspace
		}
		return workspace, nil
	}
	return "", nil
}

const activityRevisionBumpSQL = `INSERT INTO workspace_activity_revisions (workspace_id, revision, event_count, event_max_id) VALUES (?, ?, ?, ?) ON DUPLICATE KEY UPDATE revision = revision + VALUES(revision), event_count = event_count + VALUES(event_count), event_max_id = GREATEST(event_max_id, VALUES(event_max_id))`

// bumpActivityRevision advances key's revision with the caller's write
// (component-web-task-surfaces invariant 18). In a store transaction the
// advance is recorded and runs at commit preparation
// (prepareActivityRevisions), so the revision row lock is not held while the
// transaction does other work: holding it would serialize every write of a
// workspace and stall concurrent first commits on the task-event counter.
// Outside a store transaction the advance runs at once.
func bumpActivityRevision(ctx context.Context, ex s2log.Executor, key string) error {
	if tx, ok := ex.(*sql.Tx); ok {
		if value, ok := txBatches.Load(tx); ok {
			state := value.(*txNoticeState)
			if state.activityKeys == nil {
				state.activityKeys = make(map[string]struct{})
			}
			state.activityKeys[key] = struct{}{}
			return nil
		}
	}
	_, err := backendExec(ctx, ex, activityRevisionBumpSQL, key, 1, 0, 0)
	return err
}

// bumpActivityEventCounter records an events_columnstore insert for workspace
// without clobbering LAST_INSERT_ID() mid-transaction.
func bumpActivityEventCounter(ctx context.Context, ex s2log.Executor, workspace string, count, maxID int64) error {
	if workspace == "" {
		return nil
	}
	if tx, ok := ex.(*sql.Tx); ok {
		if value, ok := txBatches.Load(tx); ok {
			state := value.(*txNoticeState)
			if state.eventCounters == nil {
				state.eventCounters = make(map[string]activityEventDelta)
			}
			cur := state.eventCounters[workspace]
			cur.count += count
			if maxID > cur.maxID {
				cur.maxID = maxID
			}
			state.eventCounters[workspace] = cur
			return nil
		}
	}
	_, err := backendExec(ctx, ex, activityRevisionBumpSQL, workspace, 0, count, maxID)
	return err
}

// flushTaskActivityMarkers writes the event tuples tx recorded onto their
// task rows. It runs before the position statements, so those statements
// stay the commit preparation the wire tests read.
func flushTaskActivityMarkers(ctx context.Context, tx *sql.Tx) error {
	value, ok := txBatches.Load(tx)
	if !ok {
		return nil
	}
	state := value.(*txNoticeState)
	for key, mark := range state.taskActivity {
		ws, taskID, found := strings.Cut(key, "\x00")
		if !found || taskID == "" {
			continue
		}
		if _, err := activityExec(ctx, tx, ws, `UPDATE tasks SET last_event_at=?, last_event_id=? WHERE workspace_id=? AND id=? AND (last_event_id=0 OR ?>last_event_at OR (?=last_event_at AND ?>last_event_id))`, mark.at, mark.id, ws, taskID, mark.at, mark.at, mark.id); err != nil {
			if activityColumnsMissing(err) {
				return nil
			}
			return err
		}
	}
	return nil
}

// prepareActivityRevisions advances each revision and event counter tx recorded,
// once per workspace, in sorted order so concurrent transactions take the row
// locks in one order.
func prepareActivityRevisions(ctx context.Context, tx *sql.Tx) error {
	value, ok := txBatches.Load(tx)
	if !ok {
		return nil
	}
	state := value.(*txNoticeState)
	seen := make(map[string]struct{}, len(state.activityKeys)+len(state.eventCounters))
	for key := range state.activityKeys {
		seen[key] = struct{}{}
	}
	for key := range state.eventCounters {
		seen[key] = struct{}{}
	}
	for _, key := range slices.Sorted(maps.Keys(seen)) {
		var rev int64
		if _, ok := state.activityKeys[key]; ok {
			rev = 1
		}
		ev := state.eventCounters[key]
		if _, err := tx.ExecContext(ctx, activityRevisionBumpSQL, key, rev, ev.count, ev.maxID); err != nil {
			return err
		}
	}
	return nil
}

// touchActivity advances the revision a statement that already ran wrote,
// when the statement writes a covered column of a covered table and changed at
// least one row.
func touchActivity(ctx context.Context, ex s2log.Executor, workspace, query string, result sql.Result) error {
	table, columns, ok := activityStatement(query)
	if !ok {
		return nil
	}
	return touchActivityTable(ctx, ex, table, workspace, columns, result)
}

func touchActivityTable(ctx context.Context, ex s2log.Executor, table, workspace string, columns []string, result sql.Result) error {
	key, err := activityRevisionKey(table, workspace, columns)
	if err != nil || key == "" {
		return err
	}
	if n, err := result.RowsAffected(); err == nil && n == 0 {
		return nil
	}
	return bumpActivityRevision(ctx, ex, key)
}

// activityExec runs one write statement on ex through backendExec with
// workspace as the context workspace, so a covered write advances that
// workspace's revision on the same executor, inside the caller's transaction.
// The statement's table and assigned columns come from its text
// (activityStatement). Direct writes to store.ActivityValidationTables go
// through this helper, or through backendExec or documentExec when the row's
// workspace is the context's; TestActivityWritesAdvanceRevision keeps them
// there.
func activityExec(ctx context.Context, ex s2log.Executor, workspace, query string, args ...any) (sql.Result, error) {
	return backendExec(store.WithWorkspace(ctx, workspace), ex, query, args...)
}

// activityStatement returns the table an INSERT, REPLACE, UPDATE, or DELETE
// statement writes and, for an UPDATE, the columns its SET clause assigns.
// ok is false for any other statement.
func activityStatement(query string) (table string, columns []string, ok bool) {
	fields := strings.Fields(query)
	if len(fields) < 2 {
		return "", nil, false
	}
	verb := strings.ToUpper(fields[0])
	rest := fields[1:]
	switch verb {
	case "INSERT", "REPLACE":
		if len(rest) > 0 && strings.EqualFold(rest[0], "IGNORE") {
			rest = rest[1:]
		}
		if len(rest) == 0 || !strings.EqualFold(rest[0], "INTO") {
			return "", nil, false
		}
		rest = rest[1:]
	case "DELETE":
		if len(rest) == 0 || !strings.EqualFold(rest[0], "FROM") {
			return "", nil, false
		}
		rest = rest[1:]
	case "UPDATE":
	default:
		return "", nil, false
	}
	if len(rest) == 0 {
		return "", nil, false
	}
	table = rest[0]
	if i := strings.IndexByte(table, '('); i >= 0 {
		table = table[:i]
	}
	table = strings.ToLower(strings.Trim(table, "`"))
	if verb != "UPDATE" {
		return table, nil, true
	}
	return table, updateColumns(query), true
}

// updateColumns returns the lower-cased columns an UPDATE statement's SET
// clause assigns, splitting on top-level commas up to a top-level WHERE.
func updateColumns(query string) []string {
	upper := strings.ToUpper(query)
	start := strings.Index(upper, " SET ")
	if start < 0 {
		if start = strings.Index(upper, "\nSET "); start < 0 {
			return []string{}
		}
	}
	clause := query[start+len(" SET "):]
	var parts []string
	depth, quote, last := 0, byte(0), 0
	end := len(clause)
scan:
	for i := range len(clause) {
		c := clause[i]
		switch {
		case quote != 0:
			if c == quote {
				quote = 0
			}
		case c == '\'' || c == '"' || c == '`':
			quote = c
		case c == '(':
			depth++
		case c == ')':
			depth--
		case c == ',' && depth == 0:
			parts = append(parts, clause[last:i])
			last = i + 1
		case depth == 0 && (c == ' ' || c == '\n' || c == '\t') && len(clause) >= i+7 && strings.EqualFold(strings.TrimSpace(clause[i:i+7]), "WHERE"):
			end = i
			break scan
		}
	}
	parts = append(parts, clause[last:end])
	columns := make([]string, 0, len(parts))
	for _, part := range parts {
		name, _, found := strings.Cut(part, "=")
		if !found {
			continue
		}
		columns = append(columns, strings.ToLower(strings.Trim(strings.TrimSpace(name), "`")))
	}
	return columns
}
