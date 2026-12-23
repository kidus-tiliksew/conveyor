package httpapi

import (
	"fmt"
	"log"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/nextaction"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// taskMapResponse is the workspace task map envelope (req-board-map AC-3.1;
// component-http-api). It carries no task body, policy contract, child
// rollup, plan, governance document, or event list. Every array is present
// in every answer, and the status and legend labels keep the store's display
// order, so the page prints no label of its own (DEC-276). Both finished
// fields are present only when the request includes finished tasks, a zero
// count and a false flag too (component-web-task-surfaces, How it works 3).
type taskMapResponse struct {
	Tasks              []taskMapItem             `json:"tasks"`
	Requirements       []taskMapRequirement      `json:"requirements"`
	HiddenDependencies []taskMapHiddenDependency `json:"hidden_dependencies"`
	StatusLabels       []taskMapStatusLabel      `json:"status_labels"`
	LegendGroups       []taskMapLegendGroup      `json:"legend_groups"`

	// FinishedTaskCount counts every finished task of the repository
	// selection, and FinishedTasksOmitted reports that Tasks leaves some out.
	FinishedTaskCount    *int  `json:"finished_task_count,omitempty"`
	FinishedTasksOmitted *bool `json:"finished_tasks_omitted,omitempty"`
}

// taskMapHiddenDependency is one dependency of a returned task that the read
// does not return as a task, with the label the map prints for it. It names
// no repository and carries no body, event, or next action.
type taskMapHiddenDependency struct {
	ID    string         `json:"id"`
	Title string         `json:"title"`
	State core.TaskState `json:"state"`
	Label string         `json:"label"`
}

// taskMapStatusLabel is the label of one status in a requirement's summary.
type taskMapStatusLabel struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

// taskMapLegendGroup is one group of the status legend; Status names the
// status whose icon and colour it shows.
type taskMapLegendGroup struct {
	ID     string `json:"id"`
	Label  string `json:"label"`
	Status string `json:"status"`
}

// taskMapItem is one map node: identity, the stated compact next action,
// dependency relations, and served requirements only.
type taskMapItem struct {
	ID                   string                  `json:"id"`
	Title                string                  `json:"title"`
	Repo                 string                  `json:"repo"`
	State                core.TaskState          `json:"state"`
	LastEventAt          time.Time               `json:"last_event_at"`
	NextAction           nextaction.Compact      `json:"next_action"`
	DependsOn            []string                `json:"depends_on"`
	BlockingTaskIDs      []string                `json:"blocking_task_ids"`
	UnsatisfiableTaskIDs []string                `json:"unsatisfiable_task_ids"`
	Requirements         []taskMapRequirementRef `json:"requirements"`
	Crate                *core.TaskCrate         `json:"crate,omitempty"`
}

type taskMapRequirementRef struct {
	ID    string `json:"id"`
	Title string `json:"title"`
}

// taskMapRequirement is one workspace-wide served-requirement aggregate. The
// map's progress ring is merged_task_count / total_task_count; closed tasks
// count in neither (req-board-map AC-1.3).
type taskMapRequirement struct {
	ID              string `json:"id"`
	Title           string `json:"title"`
	OpenTaskCount   int    `json:"open_task_count"`
	MergedTaskCount int    `json:"merged_task_count"`
	TotalTaskCount  int    `json:"total_task_count"`
}

// parseTaskMapQuery reads the shared repository filter, with its repeated
// values and repo alias, and the include_finished Boolean. A malformed
// filter or Boolean is rejected rather than dropped.
func parseTaskMapQuery(values url.Values) (store.TaskMapQuery, error) {
	filter, err := parseTaskFilter(values)
	if err != nil {
		return store.TaskMapQuery{}, err
	}
	query := store.TaskMapQuery{Repositories: filter.Repositories}
	if values.Has("include_finished") {
		query.IncludeFinished, err = strconv.ParseBool(values.Get("include_finished"))
		if err != nil {
			return store.TaskMapQuery{}, fmt.Errorf("include_finished must be a Boolean")
		}
	}
	return query, nil
}

// getTaskMap serves the Board map's one workspace-wide read
// (req-board-map AC-1.2, AC-1.3, AC-1.7, AC-2.1-AC-2.4, AC-3.1, AC-3.4;
// component-http-api). The store answers the nodes, edges, served
// requirements, open set, and aggregates in a fixed number of set-based
// queries, one more when finished tasks are included; markers, blockers, and
// the shared next-action projection add a fixed number more, independent of
// task count. The next action is nextaction.CompactFrom over
// store.ReadNextActions, the projection every other surface states (DEC-270).
// The response is never paginated: it returns every open task, and the store
// bounds the finished ones it adds.
func (s *Server) getTaskMap(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	query, err := parseTaskMapQuery(r.URL.Query())
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	taskMap, err := s.Store.ListTaskMap(ctx, query)
	if err != nil {
		log.Printf("read task map: %v", err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	response := taskMapResponse{
		Tasks:              make([]taskMapItem, 0, len(taskMap.Tasks)),
		Requirements:       make([]taskMapRequirement, 0, len(taskMap.Requirements)),
		HiddenDependencies: make([]taskMapHiddenDependency, 0, len(taskMap.HiddenDependencies)),
		StatusLabels:       []taskMapStatusLabel{},
		LegendGroups:       []taskMapLegendGroup{},
	}
	if query.IncludeFinished {
		response.FinishedTaskCount, response.FinishedTasksOmitted = &taskMap.FinishedTaskCount, &taskMap.FinishedTasksOmitted
	}
	for _, hidden := range taskMap.HiddenDependencies {
		response.HiddenDependencies = append(response.HiddenDependencies, taskMapHiddenDependency(hidden))
	}
	for _, status := range store.TaskMapStatusLabels() {
		response.StatusLabels = append(response.StatusLabels, taskMapStatusLabel(status))
	}
	for _, group := range store.TaskMapLegendGroups() {
		response.LegendGroups = append(response.LegendGroups, taskMapLegendGroup(group))
	}
	for _, requirement := range taskMap.Requirements {
		response.Requirements = append(response.Requirements, taskMapRequirement{
			ID: requirement.ID, Title: requirement.Title, OpenTaskCount: requirement.OpenTaskCount,
			MergedTaskCount: requirement.MergedTaskCount, TotalTaskCount: requirement.TotalTaskCount,
		})
	}
	if len(taskMap.Tasks) == 0 {
		s.writeTaskJSON(w, r, http.StatusOK, response)
		return
	}
	tasks := make([]core.Task, len(taskMap.Tasks))
	ids := make([]string, len(taskMap.Tasks))
	for i, node := range taskMap.Tasks {
		tasks[i], ids[i] = node.Task, node.Task.ID
	}
	opts, err := s.nextActionOptions(r)
	if err != nil {
		log.Printf("read task map next-action options: %v", err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	inputs, err := s.Store.ReadActivityInputs(ctx, ids, opts.Now)
	if err != nil {
		log.Printf("read task map activity inputs: %v", err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	markers := inputs.Markers
	opts.MarkersLoaded, opts.Markers = true, markers
	opts.OrdersLoaded, opts.Orders = true, inputs.Orders
	opts.OpenTasksLoaded, opts.OpenTasks = true, taskMap.OpenTasks
	opts.CompactOnly = true
	projected, err := store.ReadNextActions(ctx, s.Store, tasks, opts)
	if err != nil {
		log.Printf("read task map next actions: %v", err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	blockers, err := s.Store.ListDependencyBlockers(ctx, ids)
	if err != nil {
		log.Printf("read task map blockers: %v", err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	lastEvent := make(map[string]time.Time, len(markers))
	for _, marker := range markers {
		lastEvent[marker.TaskID] = marker.LastEventAt
	}
	for _, node := range taskMap.Tasks {
		task := node.Task
		// Activity markers fall back to creation time for a task without
		// events; the same fallback applies if a marker is absent.
		at, ok := lastEvent[task.ID]
		if !ok || at.IsZero() {
			at = task.CreatedAt
		}
		refs := make([]taskMapRequirementRef, 0, len(node.Requirements))
		for _, requirement := range node.Requirements {
			refs = append(refs, taskMapRequirementRef{ID: requirement.ID, Title: requirement.Title})
		}
		response.Tasks = append(response.Tasks, taskMapItem{
			ID: task.ID, Title: task.Title, Repo: task.Repo, State: task.State, LastEventAt: at,
			NextAction:           nextaction.CompactFrom(projected[task.ID]),
			DependsOn:            append([]string{}, node.DependsOn...),
			BlockingTaskIDs:      append([]string{}, blockers[task.ID].BlockingTaskIDs...),
			UnsatisfiableTaskIDs: append([]string{}, blockers[task.ID].UnsatisfiableTaskIDs...),
			Requirements:         refs,
			Crate:                task.Crate,
		})
	}
	// Newest activity first, the Board's last-event order; IDs break ties.
	sort.SliceStable(response.Tasks, func(i, j int) bool {
		if !response.Tasks[i].LastEventAt.Equal(response.Tasks[j].LastEventAt) {
			return response.Tasks[i].LastEventAt.After(response.Tasks[j].LastEventAt)
		}
		return response.Tasks[i].ID < response.Tasks[j].ID
	})
	s.writeTaskJSON(w, r, http.StatusOK, response)
}
