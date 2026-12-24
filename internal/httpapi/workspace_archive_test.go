package httpapi

import (
	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// The route reach table names every mounted route. The two archive routes sit
// behind the workspace capability guard, and the two routes for archived
// workspaces have their own class, because no workspace resolves for them.
func init() {
	fa2ddeReached = append(fa2ddeReached, struct {
		guards []core.Capability
		routes string
	}{[]core.Capability{core.CapabilityManageWorkspace}, `
		GET /v1/workspaces/{workspace_id}/archive-preview
		POST /v1/workspaces/{workspace_id}/archive`})
	fa2ddeLeftOut = append(fa2ddeLeftOut, struct{ reason, routes string }{"it acts only on archived workspaces that the caller operates", `
		GET /v1/archived-workspaces
		POST /v1/archived-workspaces/{workspace_id}/restore`})
}
