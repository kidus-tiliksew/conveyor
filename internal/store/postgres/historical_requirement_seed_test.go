package postgres

import (
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// seedHistoricalRequirement writes one pending requirement and its first
// version with only the columns that schemas from migration 107 hold.
// Migration fixtures cannot call CreateRequirement, which writes the columns
// of the current schema.
func seedHistoricalRequirement(t *testing.T, pool *pgxpool.Pool, workspace, id, title, content string, statements []core.RequirementStatement) {
	t.Helper()
	encoded, err := marshalRequirementStatements(statements)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(t.Context(), `INSERT INTO requirements (workspace_id,id,slug,title,statement_high_water_mark) VALUES ($1,$2,$3,$4,$5)`,
		workspace, id, core.RequirementSlug(title), title, core.RequirementStatementHighWaterMark(statements)); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(t.Context(), `INSERT INTO requirement_versions (workspace_id,requirement_id,version,content,statements_json,origin) VALUES ($1,$2,1,$3,$4,$5)`,
		workspace, id, content, encoded, string(core.RequirementOriginOperator)); err != nil {
		t.Fatal(err)
	}
}
