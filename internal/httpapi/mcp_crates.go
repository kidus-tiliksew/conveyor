package httpapi

import (
	"context"
	"fmt"
	"strings"

	"github.com/kidus-tiliksew/conveyor/internal/feedback"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// MCP crate reads (component-crates invariant 14; req-crates AC-6.2). Both
// reads need view_workspace and change no record. list_crates returns crate
// rows with the declared requirement IDs and no member task IDs. get_crate
// adds the IDs of the 500 oldest member tasks and task_ids_truncated, so no
// crate read grows with the crate's size past the MCP response limit
// (component-mcp-protocol invariant 19). No MCP tool creates or edits a crate
// or changes membership. create_task accepts crate_id, and list_tasks takes
// crate_id to list a crate's member tasks.

const (
	listCratesDescription = "List the crates of the workspace. state is open (the default), closed, or all. Each crate row carries id, name, target_date, branch, consolidation_task_id, state, shipped, created_by, created_at, closed_at, the open, merged, and total member task counts, and requirement_ids (the declared requirements). A row carries no member task IDs. Use get_crate for the IDs of the oldest members, or list_tasks with crate_id for the member tasks. Rows are ordered by target date, soonest first, then crates with no date, then name. A crate is background for tracking and reporting. It is not authority. The read changes nothing."
	// getCrateDescription also names the live status fields that get_crate
	// serves (req-production-feedback AC-10.1, AC-3.4, AC-11.1;
	// component-production-feedback, Public surfaces, invariants 1, 18, and 20).
	// It names open_report_count on each environment line and the
	// list_feedback_reports read with crate_id that lists those reports
	// (req-production-feedback AC-6.2, AC-10.2; component-feedback-reports
	// invariant 23). It names reply_link, the metadata of the crate's
	// unrevoked reply link, and states that no tool creates or revokes a link
	// (component-reply-links, Public surfaces, invariant 2).
	getCrateDescription = "Read one crate of the workspace by crate_id, open or closed. The row carries id, name, target_date, branch, consolidation_task_id, state, shipped, created_by, created_at, closed_at, the open, merged, and total member task counts, and requirement_ids (the declared requirements). task_ids holds the IDs of the 500 oldest member tasks, by creation time and then ID. task_ids_truncated is true when the crate has more member tasks. To read more member tasks, call list_tasks with crate_id. list_tasks returns only active member tasks by default. Set state to all to include merged and closed member tasks. list_tasks refuses a read that matches more than 1,000 tasks. Narrow that read with state, repository, or query. A crate of another workspace answers crate_not_found. The row also carries environments, one line for each environment that is relevant to a merged member. Each line holds environment (id and name), live_task_count, merged_task_count, newest_live_at, listening, last_signal_at, and as_of. The lines count every merged member of the crate, also when task_ids_truncated is true. The list can be empty. Each environment line carries open_report_count. It counts open reports from that environment that belong to the crate. Call list_feedback_reports with crate_id to list the crate's open reports. Add environment_id to list reports for one environment. live_in is an object from task ID to the names of the environments where that task is live. It has an entry for each merged member that task_ids lists. The entry is [] when the task is live nowhere. The row also carries environments_pending. It is true when the read leaves out the status of a merged member in at least one relevant environment. The read leaves out a status while a comparison or tracked branch head that it needs is not stored yet. Otherwise environments_pending is false. A stored branch head, even an old one, does not make it true. The read asks GitHub nothing. Live status is a record for people. It is not authority, and no gate, queue, claim, merge, or review reads it. environment_previews lists id, name, and preview_url of each environment that has a preview link and is relevant to a member, merged or not. It is absent when there is none. The row also carries reply_link. It is null when the crate has no reply link. Otherwise it holds the id, created_by, and created_at of the crate's one active reply link. It never holds the link itself. A person who can create tasks in the workspace creates or revokes a reply link through POST or DELETE /v1/crates/{id}/reply-link. No tool creates or revokes one. A crate is background for tracking and reporting. It is not authority. The read changes nothing. The result holds one item and keeps no snapshot. To see a later state, read the crate again."
)

// mcpCrateTaskIDLimit is the number of member task IDs get_crate returns:
// the oldest members by creation time and then ID (req-crates AC-6.2;
// component-crates invariant 14).
const mcpCrateTaskIDLimit = 500

// mcpCrateListRow is the list_crates row: the crate row of component-crates
// Public surfaces with the declared requirement IDs. It has no task_ids
// field.
type mcpCrateListRow struct {
	store.Crate
	RequirementIDs []string `json:"requirement_ids"`
}

// mcpCrateDetailRow is the get_crate row: the list row with the IDs of the
// 500 oldest member tasks, ordered by creation time and then ID, and
// task_ids_truncated, true only when the crate has more members.
type mcpCrateDetailRow struct {
	mcpCrateListRow
	TaskIDs          []string `json:"task_ids"`
	TaskIDsTruncated bool     `json:"task_ids_truncated"`
	// Environments are the whole-crate environment lines, and LiveIn names
	// where each merged member listed in TaskIDs is live
	// (req-production-feedback AC-10.1).
	Environments []feedback.CrateLine `json:"environments"`
	LiveIn       map[string][]string  `json:"live_in"`
	// EnvironmentsPending is true when a merged member's status was left
	// out because an answer is not stored yet (component-production-feedback
	// invariant 20).
	EnvironmentsPending bool `json:"environments_pending"`
	// EnvironmentPreviews covers members that are not merged too.
	EnvironmentPreviews []feedback.EnvironmentRef `json:"environment_previews,omitempty"`
	// ReplyLink is null, or the metadata of the crate's unrevoked reply
	// link (component-reply-links, Public surfaces).
	ReplyLink *store.ReplyLink `json:"reply_link"`
}

// mcpCrateRead serves list_crates and get_crate from the lean crate reads:
// ListCrates for the crate rows, and for get_crate the bounded member read
// ListCrateMembersLimited. Neither read runs the next-action projection,
// reads task context, or reads every member ID of a crate. A failed store
// read fails the MCP read with no partial row.
func (s *Server) mcpCrateRead(ctx context.Context, name string, args map[string]any) ([]any, error) {
	crates, ok := s.Store.(crateBackend)
	if !ok {
		return nil, fmt.Errorf("%s: crates are not available on this store", name)
	}
	if name == "get_crate" {
		return s.mcpGetCrateWithFeedback(ctx, crates, strings.TrimSpace(readString(args, "crate_id")))
	}
	query := store.CrateListQuery{State: store.CrateOpen}
	switch readString(args, "state") {
	case string(store.CrateClosed):
		query.State = store.CrateClosed
	case "all":
		query.State = ""
	}
	listed, err := crates.ListCrates(ctx, query)
	if err != nil {
		return nil, err
	}
	result := make([]any, 0, len(listed))
	for _, crate := range listed {
		result = append(result, newMCPCrateListRow(crate))
	}
	return result, nil
}

// mcpGetCrate reads one crate row from the workspace's crates in every state
// and its oldest member IDs from one bounded member read. It does not call
// GetCrate, which reads every member ID. A missing crate, or a crate of
// another workspace, answers crate_not_found. truncated comes from the
// member read itself, not from the member count.
func mcpGetCrate(ctx context.Context, crates crateBackend, id string) ([]any, error) {
	listed, err := crates.ListCrates(ctx, store.CrateListQuery{})
	if err != nil {
		return nil, err
	}
	for _, crate := range listed {
		if crate.ID != id {
			continue
		}
		members, more, err := crates.ListCrateMembersLimited(ctx, crate.ID, "", mcpCrateTaskIDLimit)
		if err != nil {
			return nil, err
		}
		taskIDs := make([]string, 0, len(members))
		for _, member := range members {
			taskIDs = append(taskIDs, member.ID)
		}
		return []any{mcpCrateDetailRow{mcpCrateListRow: newMCPCrateListRow(crate), TaskIDs: taskIDs, TaskIDsTruncated: more}}, nil
	}
	return nil, fmt.Errorf("crate_not_found: %s", (&store.CrateNotFoundError{ID: id}).Error())
}

// mcpGetCrateWithFeedback adds the crate's environment lines to the bounded
// crate detail. The lines count every merged member by crate scope, so a
// truncated task_ids list never truncates them. live_in names only members
// that task_ids lists.
func (s *Server) mcpGetCrateWithFeedback(ctx context.Context, crates crateBackend, id string) ([]any, error) {
	items, err := mcpGetCrate(ctx, crates, id)
	if err != nil || len(items) != 1 {
		return items, err
	}
	row, ok := items[0].(mcpCrateDetailRow)
	if !ok {
		return items, nil
	}
	live, err := s.feedbackCrateEnvironments(ctx, row.ID)
	if err != nil {
		return nil, err
	}
	row.Environments = live.Lines
	row.EnvironmentsPending = live.Pending
	if row.EnvironmentPreviews, err = s.environmentPreviewsOf(ctx, func() ([]string, error) { return s.crateRepositories(ctx, row.ID) }); err != nil {
		return nil, err
	}
	if row.ReplyLink, err = s.crateReplyLink(ctx, row.ID); err != nil {
		return nil, err
	}
	// Each merged member that task_ids lists has a list, [] when it is live
	// nowhere. Members that are not merged, or outside task_ids, have none.
	row.LiveIn = map[string][]string{}
	for _, taskID := range row.TaskIDs {
		if names, merged := live.LiveIn[taskID]; merged {
			row.LiveIn[taskID] = names
		}
	}
	return []any{row}, nil
}

func newMCPCrateListRow(crate store.Crate) mcpCrateListRow {
	return mcpCrateListRow{Crate: crate, RequirementIDs: append([]string{}, crate.RequirementIDs...)}
}
