// Package notifications holds operator notification preferences: the closed
// schema of a person's one global preference set, the role-aware defaults
// that apply before a person saves one, and the self-service read and
// replacement that the REST routes serve (req-operator-notifications REQ-1;
// component-operator-notifications; DEC-159(1), (2)).
package notifications

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// The six categories in display order, Forum last
// (req-operator-notifications AC-1.1; component-operator-notifications v5,
// Public surfaces; DEC-171(1)).
const (
	CategoryApprovals   = "approvals"
	CategoryFailures    = "failures"
	CategoryProposals   = "proposals"
	CategoryFeedback    = "feedback"
	CategoryCompletions = "completions"
	CategoryForum       = "forum"
)

// Delivery modes, task scopes, and digest cadences
// (req-operator-notifications AC-1.1; component-operator-notifications
// invariant 2).
const (
	ModeOff       = "off"
	ModeImmediate = "immediate"
	ModeDigest    = "digest"

	ScopeAll        = "all"
	ScopeSubscribed = "subscribed"

	CadenceHourly = "hourly"
	CadenceDaily  = "daily"

	// MaxUTCHour is the last valid digest hour. The first is 0.
	MaxUTCHour = 23
)

// Categories lists the category keys in display order.
var Categories = []string{CategoryApprovals, CategoryFailures, CategoryProposals, CategoryFeedback, CategoryCompletions, CategoryForum}

var (
	modes    = []string{ModeOff, ModeImmediate, ModeDigest}
	scopes   = []string{ScopeAll, ScopeSubscribed}
	cadences = []string{CadenceHourly, CadenceDaily}
	// topLevelFields is the whole replacement body. Every field is required
	// (component-operator-notifications, Public surfaces).
	topLevelFields = []string{"categories", "default_task_scope", "digest", "workspace_task_scopes"}
	digestFields   = []string{"cadence", "utc_hour"}
	// wholeNumber is a JSON integer literal with no fraction or exponent.
	wholeNumber = regexp.MustCompile(`^-?(0|[1-9][0-9]*)$`)
)

// DefaultDigestSchedule returns the digest schedule of a person who never
// saved a set: daily at 09:00 UTC (req-operator-notifications AC-1.2).
func DefaultDigestSchedule() (cadence string, utcHour int) {
	return CadenceDaily, 9
}

// DefaultCategories returns the role-aware category modes for one set of
// capabilities: approvals and failures immediate and feedback digest with
// operate_gates, proposals digest with confirm_documents, forum digest with
// view_workspace, and everything else off (req-operator-notifications
// AC-1.2; component-operator-notifications v5 invariant 4; DEC-171(2)). It
// returns a fresh map.
func DefaultCategories(operateGates, confirmDocuments, viewWorkspace bool) map[string]string {
	categories := map[string]string{}
	for _, category := range Categories {
		categories[category] = ModeOff
	}
	if operateGates {
		categories[CategoryApprovals] = ModeImmediate
		categories[CategoryFailures] = ModeImmediate
		categories[CategoryFeedback] = ModeDigest
	}
	if confirmDocuments {
		categories[CategoryProposals] = ModeDigest
	}
	if viewWorkspace {
		categories[CategoryForum] = ModeDigest
	}
	return categories
}

// EffectiveCategories returns the category modes that apply to a person in
// one workspace where the person holds the named capabilities. Before the
// first save, version 0, they are the role-aware defaults. After it, the
// saved modes apply in every workspace (invariant 4). A saved set that
// holds no forum key, because it was saved before the forum category
// existed, reads forum as digest; any other missing key reads off. The read
// changes no stored set (invariant 4; DEC-171(2)). It returns a fresh map.
func EffectiveCategories(prefs store.NotificationPreferences, operateGates, confirmDocuments, viewWorkspace bool) map[string]string {
	if prefs.Version == 0 {
		return DefaultCategories(operateGates, confirmDocuments, viewWorkspace)
	}
	categories := make(map[string]string, len(Categories))
	for _, category := range Categories {
		mode, ok := prefs.Categories[category]
		if !ok {
			mode = ModeOff
			if category == CategoryForum {
				mode = ModeDigest
			}
		}
		categories[category] = mode
	}
	return categories
}

// legacyScopeAssignedToMe is the retired task scope that subscribed
// replaces. Migrations 192 and 0062 rewrite stored values. A read of a value
// stored before them sees subscribed, and a write refuses it
// (req-operator-notifications AC-1.1, AC-1.3; component-operator-notifications
// invariant 2; DEC-163(2)).
const legacyScopeAssignedToMe = "assigned_to_me"

// readScope returns the task scope a read serves for a stored value. It maps
// the retired assigned_to_me to subscribed in memory and writes nothing, so
// every served view and effective scope holds only all or subscribed
// (req-operator-notifications AC-1.1; component-operator-notifications
// invariant 2).
func readScope(scope string) string {
	if scope == legacyScopeAssignedToMe {
		return ScopeSubscribed
	}
	return scope
}

// EffectiveTaskScope returns the task scope that applies to a person in one
// workspace: subscribed before the first save or when no default is stored,
// and otherwise the workspace's override or the saved default, with a stored
// assigned_to_me read as subscribed (req-operator-notifications AC-1.2;
// component-operator-notifications invariants 4 and 6; DEC-163(2)).
func EffectiveTaskScope(prefs store.NotificationPreferences, workspaceID string) string {
	if prefs.Version == 0 {
		return ScopeSubscribed
	}
	if scope, ok := prefs.WorkspaceTaskScopes[workspaceID]; ok {
		return readScope(scope)
	}
	if prefs.DefaultTaskScope == "" {
		return ScopeSubscribed
	}
	return readScope(prefs.DefaultTaskScope)
}

// ValidationError names the refused field of a replacement body
// (invariant 2).
type ValidationError struct {
	Field   string
	Message string
}

func (e *ValidationError) Error() string { return e.Field + ": " + e.Message }

func invalid(field, format string, args ...any) error {
	return &ValidationError{Field: field, Message: fmt.Sprintf(format, args...)}
}

// ParseReplacement decodes a whole replacement body under the closed schema.
// The body is one JSON object with exactly the four fields, categories with
// exactly the six categories, and digest with both cadence and utc_hour.
// It refuses an unknown or repeated key, a missing field, a null, a value of
// the wrong type, and a value outside its set (req-operator-notifications
// AC-1.1, AC-1.3; component-operator-notifications invariant 2). An empty
// workspace_task_scopes object clears every override. Workspace access is
// checked by the caller.
func ParseReplacement(body []byte) (store.NotificationPreferences, error) {
	top, err := closedObject("body", body, topLevelFields, true)
	if err != nil {
		return store.NotificationPreferences{}, err
	}
	var prefs store.NotificationPreferences
	if prefs.Categories, err = parseCategories(top["categories"]); err != nil {
		return store.NotificationPreferences{}, err
	}
	if prefs.DefaultTaskScope, err = parseEnum("default_task_scope", top["default_task_scope"], scopes); err != nil {
		return store.NotificationPreferences{}, err
	}
	digest, err := closedObject("digest", top["digest"], digestFields, true)
	if err != nil {
		return store.NotificationPreferences{}, err
	}
	if prefs.DigestCadence, err = parseEnum("digest.cadence", digest["cadence"], cadences); err != nil {
		return store.NotificationPreferences{}, err
	}
	if prefs.DigestUTCHour, err = parseHour("digest.utc_hour", digest["utc_hour"]); err != nil {
		return store.NotificationPreferences{}, err
	}
	if prefs.WorkspaceTaskScopes, err = parseWorkspaceScopes(top["workspace_task_scopes"]); err != nil {
		return store.NotificationPreferences{}, err
	}
	return prefs, nil
}

// taskSubscriptionStates are the two states a person can record on a task
// (req-operator-notifications AC-5.1; component-operator-notifications
// invariant 16).
var taskSubscriptionStates = []string{store.TaskSubscriptionSubscribed, store.TaskSubscriptionUnsubscribed}

// ParseTaskSubscriptionState decodes a task subscription PUT body under its
// closed schema: one JSON object with exactly the field state, which is
// subscribed or unsubscribed. It refuses an unknown or repeated key, a
// missing or null state, a value of the wrong type, and any other value with
// a *ValidationError (req-operator-notifications AC-5.1;
// component-operator-notifications invariant 16).
func ParseTaskSubscriptionState(body []byte) (string, error) {
	object, err := closedObject("body", body, []string{"state"}, true)
	if err != nil {
		return "", err
	}
	return parseEnum("state", object["state"], taskSubscriptionStates)
}

// SubscriptionView is a person's subscription view of one task: the explicit
// stored state, empty when the person holds no row, the person's effective
// task scope in the task's workspace, and whether the person receives the
// task's notifications under the two (component-operator-notifications,
// Public surfaces).
type SubscriptionView struct {
	TaskID         string
	State          string
	EffectiveScope string
	Subscribed     bool
}

// BuildSubscriptionView resolves the view: subscribed is true when the
// stored state is subscribed, or when no state is stored and the effective
// scope is all. An explicit unsubscribe is false under every scope
// (component-operator-notifications, Public surfaces and invariant 6).
func BuildSubscriptionView(taskID string, subscription store.TaskSubscription, held bool, prefs store.NotificationPreferences, workspaceID string) SubscriptionView {
	view := SubscriptionView{TaskID: taskID, EffectiveScope: EffectiveTaskScope(prefs, workspaceID)}
	if held {
		view.State = subscription.State
	}
	view.Subscribed = view.State == store.TaskSubscriptionSubscribed || (view.State == "" && view.EffectiveScope == ScopeAll)
	return view
}

func parseCategories(raw json.RawMessage) (map[string]string, error) {
	object, err := closedObject("categories", raw, Categories, true)
	if err != nil {
		return nil, err
	}
	categories := make(map[string]string, len(Categories))
	for _, category := range Categories {
		mode, err := parseEnum("categories."+category, object[category], modes)
		if err != nil {
			return nil, err
		}
		categories[category] = mode
	}
	return categories, nil
}

func parseWorkspaceScopes(raw json.RawMessage) (map[string]string, error) {
	object, err := closedObject("workspace_task_scopes", raw, nil, false)
	if err != nil {
		return nil, err
	}
	overrides := make(map[string]string, len(object))
	for workspaceID, value := range object {
		field := "workspace_task_scopes." + workspaceID
		if strings.TrimSpace(workspaceID) == "" || workspaceID != strings.TrimSpace(workspaceID) {
			return nil, invalid(field, "must name a workspace ID with no surrounding space")
		}
		// No workspace ID holds a NUL character, and PostgreSQL cannot
		// bind one as text. Refuse it here, before any membership read, so
		// the answer is the field-level 422 on every backend and nothing is
		// written (AC-1.3; component-operator-notifications invariant 2).
		if strings.ContainsRune(workspaceID, 0) {
			return nil, invalid(field, "names a workspace that you cannot view")
		}
		scope, err := parseEnum(field, value, scopes)
		if err != nil {
			return nil, err
		}
		overrides[workspaceID] = scope
	}
	return overrides, nil
}

func parseEnum(field string, raw json.RawMessage, allowed []string) (string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '"' {
		return "", invalid(field, "must be one of %s", listOf(allowed))
	}
	var value string
	if err := json.Unmarshal(trimmed, &value); err != nil || !slices.Contains(allowed, value) {
		return "", invalid(field, "must be one of %s", listOf(allowed))
	}
	return value, nil
}

func parseHour(field string, raw json.RawMessage) (int, error) {
	literal := string(bytes.TrimSpace(raw))
	if !wholeNumber.MatchString(literal) {
		return 0, invalid(field, "must be a whole number from 0 to %d", MaxUTCHour)
	}
	hour, err := strconv.Atoi(literal)
	if err != nil || hour < 0 || hour > MaxUTCHour {
		return 0, invalid(field, "must be a whole number from 0 to %d", MaxUTCHour)
	}
	return hour, nil
}

// closedObject decodes one JSON object with no repeated key. With allowed
// set, it refuses a key outside allowed and, when required is true, a
// missing key. A null or other non-object value is refused. The first
// problem in the body's own order is the one reported, so a refusal always
// names the same field.
func closedObject(field string, raw json.RawMessage, allowed []string, required bool) (map[string]json.RawMessage, error) {
	shape := "must be a JSON object"
	if len(allowed) > 0 {
		shape = "must be an object with the fields " + listOf(allowed)
	}
	prefix := field + "."
	if field == "body" {
		prefix = ""
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, invalid(field, "%s", shape)
	}
	decoder := json.NewDecoder(bytes.NewReader(trimmed))
	if _, err := decoder.Token(); err != nil {
		return nil, invalid(field, "%s", shape)
	}
	object := map[string]json.RawMessage{}
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return nil, invalid(field, "%s", shape)
		}
		key, ok := token.(string)
		if !ok {
			return nil, invalid(field, "%s", shape)
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return nil, invalid(field, "%s", shape)
		}
		if _, repeated := object[key]; repeated {
			return nil, invalid(prefix+key, "must appear only once")
		}
		if len(allowed) > 0 && !slices.Contains(allowed, key) {
			return nil, invalid(prefix+key, "is not a known field here. The allowed fields are %s", listOf(allowed))
		}
		object[key] = value
	}
	if _, err := decoder.Token(); err != nil {
		return nil, invalid(field, "%s", shape)
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return nil, invalid(field, "%s", shape)
	}
	if required {
		for _, name := range allowed {
			value, present := object[name]
			if !present || bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
				return nil, invalid(prefix+name, "is required")
			}
		}
	}
	return object, nil
}

func listOf(values []string) string {
	switch len(values) {
	case 0:
		return ""
	case 1:
		return values[0]
	case 2:
		return values[0] + " or " + values[1]
	}
	return strings.Join(values[:len(values)-1], ", ") + ", or " + values[len(values)-1]
}

// Membership is the read of a person's workspaces and capabilities that the
// preference view needs. The store's MembershipStore and CallerIdentityStore
// together provide it.
type Membership interface {
	ListWorkspacesForUser(ctx context.Context, userID string) ([]core.Workspace, error)
	AuthorizeWorkspaceCapabilities(ctx context.Context, userID, workspaceID string, capabilities []core.Capability) (map[core.Capability]bool, error)
	GetCallerIdentity(ctx context.Context, userID, workspaceID string) (core.CallerIdentity, error)
	// GetWorkspace reads one workspace record. It resolves the name of a
	// workspace that the direct check of an override grants while the list
	// read leaves it out.
	GetWorkspace(ctx context.Context, workspaceID string) (core.Workspace, error)
}

// WorkspaceAccess is one workspace the person can view, with the person's
// role and the two capabilities the defaults read.
type WorkspaceAccess struct {
	ID, Name         string
	Role             core.WorkspaceRole
	OperateGates     bool
	ConfirmDocuments bool
}

// WorkspaceView is one workspace of the preference view with its effective
// category modes.
type WorkspaceView struct {
	WorkspaceAccess
	EffectiveCategories map[string]string
}

// View is the whole preference view a read or a replacement returns:
// the stored set, the global category modes, and each workspace the person
// can view (component-operator-notifications, Public surfaces).
type View struct {
	Preferences      store.NotificationPreferences
	Categories       map[string]string
	DefaultTaskScope string
	DigestCadence    string
	DigestUTCHour    int
	TaskScopes       map[string]string
	Workspaces       []WorkspaceView
}

// Service reads and replaces a person's set. The person is always the
// caller's own account, which the route takes from the credential, never
// from the request (invariant 1).
type Service struct {
	Store   store.NotificationStore
	Members Membership
}

// Read returns the caller's view. It writes nothing.
func (s *Service) Read(ctx context.Context, userID string) (View, error) {
	prefs, err := s.Store.GetNotificationPreferences(ctx, userID)
	if err != nil {
		return View{}, err
	}
	access, err := s.workspaces(ctx, userID)
	if err != nil {
		return View{}, err
	}
	return BuildView(prefs, access), nil
}

// Replace validates body, checks that the caller can view every workspace
// that an override names, and replaces the set at expectedVersion. A
// refusal returns a *ValidationError, a stale version returns
// store.ErrVersionConflict, and neither writes anything (AC-1.3, AC-1.4).
// The workspace projection is read before the write, so a failed membership
// read never follows a committed write.
//
// The reply is the saved set (component-operator-notifications, Public
// surfaces: PUT returns the updated payload). Every override in it passed
// the workspace check of invariant 2 before the write, so the reply keeps
// all of them. When an override passes only through the direct check,
// because the list read left its workspace out, that workspace is resolved
// on its own (record, capabilities, and role), still before the write, and
// added to the projection, so the reply also lists it. A failed read there
// is an error with no write, as for the list read.
func (s *Service) Replace(ctx context.Context, userID string, expectedVersion int64, body []byte) (View, error) {
	prefs, err := ParseReplacement(body)
	if err != nil {
		return View{}, err
	}
	access, err := s.workspaces(ctx, userID)
	if err != nil {
		return View{}, err
	}
	viewable := map[string]bool{}
	for _, workspace := range access {
		viewable[workspace.ID] = true
	}
	overrides := make([]string, 0, len(prefs.WorkspaceTaskScopes))
	for workspaceID := range prefs.WorkspaceTaskScopes {
		overrides = append(overrides, workspaceID)
	}
	slices.Sort(overrides)
	for _, workspaceID := range overrides {
		if viewable[workspaceID] {
			continue
		}
		allowed, err := s.Members.AuthorizeWorkspaceCapabilities(ctx, userID, workspaceID, []core.Capability{core.CapabilityViewWorkspace})
		if err != nil {
			return View{}, err
		}
		if !allowed[core.CapabilityViewWorkspace] {
			return View{}, invalid("workspace_task_scopes."+workspaceID, "names a workspace that you cannot view")
		}
		record, err := s.Members.GetWorkspace(ctx, workspaceID)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return View{}, err
		}
		workspace, listed, err := s.workspaceAccess(ctx, userID, record)
		if err != nil {
			return View{}, err
		}
		if listed {
			access = append(access, workspace)
		}
	}
	saved, err := s.Store.PutNotificationPreferences(ctx, userID, expectedVersion, prefs)
	if err != nil {
		return View{}, err
	}
	return buildView(saved, access, false), nil
}

// workspaces lists the workspaces the person can view now, with role and
// capabilities. A workspace whose membership disappears during the read is
// left out. A failed read is an error, never a denial.
func (s *Service) workspaces(ctx context.Context, userID string) ([]WorkspaceAccess, error) {
	listed, err := s.Members.ListWorkspacesForUser(ctx, userID)
	if err != nil {
		return nil, err
	}
	access := make([]WorkspaceAccess, 0, len(listed))
	for _, workspace := range listed {
		entry, ok, err := s.workspaceAccess(ctx, userID, workspace)
		if err != nil {
			return nil, err
		}
		if ok {
			access = append(access, entry)
		}
	}
	return access, nil
}

// workspaceAccess resolves one workspace of the projection: the person's
// capabilities and role there. It answers false, with no error, when the
// person cannot view the workspace or the membership disappears during the
// read.
func (s *Service) workspaceAccess(ctx context.Context, userID string, workspace core.Workspace) (WorkspaceAccess, bool, error) {
	capabilities, err := s.Members.AuthorizeWorkspaceCapabilities(ctx, userID, workspace.ID, []core.Capability{core.CapabilityViewWorkspace, core.CapabilityOperateGates, core.CapabilityConfirmDocuments})
	if err != nil {
		return WorkspaceAccess{}, false, err
	}
	if !capabilities[core.CapabilityViewWorkspace] {
		return WorkspaceAccess{}, false, nil
	}
	identity, err := s.Members.GetCallerIdentity(ctx, userID, workspace.ID)
	if errors.Is(err, store.ErrNotFound) {
		return WorkspaceAccess{}, false, nil
	}
	if err != nil {
		return WorkspaceAccess{}, false, err
	}
	return WorkspaceAccess{
		ID: workspace.ID, Name: workspace.Name, Role: identity.Role,
		OperateGates: capabilities[core.CapabilityOperateGates], ConfirmDocuments: capabilities[core.CapabilityConfirmDocuments],
	}, true, nil
}

// BuildView resolves the view of prefs over the person's workspaces. Before
// the first save, a global category takes its role default when the person
// holds the needed capability in at least one workspace and is off
// otherwise, and each workspace uses only its own capabilities. After it,
// the saved modes apply everywhere (component-operator-notifications,
// Public surfaces and invariant 4). Overrides appear only for workspaces in
// access.
func BuildView(prefs store.NotificationPreferences, access []WorkspaceAccess) View {
	return buildView(prefs, access, true)
}

// buildView is BuildView with a choice for overrides. A read filters them
// to the workspaces in access. A replacement passes filterOverrides false,
// because every override it saved passed the workspace check before the
// write.
func buildView(prefs store.NotificationPreferences, access []WorkspaceAccess, filterOverrides bool) View {
	view := View{Preferences: readPreferences(prefs), Workspaces: make([]WorkspaceView, 0, len(access))}
	anyOperate, anyConfirm := false, false
	// Every workspace in access is one the person can view now, so each
	// holds view_workspace, and the global forum default applies when the
	// person can view at least one (invariant 4).
	anyView := len(access) > 0
	for _, workspace := range access {
		anyOperate = anyOperate || workspace.OperateGates
		anyConfirm = anyConfirm || workspace.ConfirmDocuments
		view.Workspaces = append(view.Workspaces, WorkspaceView{
			WorkspaceAccess:     workspace,
			EffectiveCategories: EffectiveCategories(prefs, workspace.OperateGates, workspace.ConfirmDocuments, true),
		})
	}
	if prefs.Version == 0 {
		view.Categories = DefaultCategories(anyOperate, anyConfirm, anyView)
		view.DefaultTaskScope = ScopeSubscribed
		view.DigestCadence, view.DigestUTCHour = DefaultDigestSchedule()
		view.TaskScopes = map[string]string{}
		return view
	}
	view.Categories = EffectiveCategories(prefs, false, false, false)
	view.DefaultTaskScope = view.Preferences.DefaultTaskScope
	view.DigestCadence = prefs.DigestCadence
	view.DigestUTCHour = prefs.DigestUTCHour
	// The view returns overrides only for workspaces the person can view
	// now. A stored override for a workspace the person lost stays out of
	// the view, so a client that sends the view back as the whole set
	// passes the workspace check of invariant 2 and so drops that override.
	viewable := make(map[string]bool, len(access))
	for _, workspace := range access {
		viewable[workspace.ID] = true
	}
	view.TaskScopes = map[string]string{}
	for workspaceID, scope := range view.Preferences.WorkspaceTaskScopes {
		if !filterOverrides || viewable[workspaceID] {
			view.TaskScopes[workspaceID] = scope
		}
	}
	return view
}

// readPreferences returns a copy of a stored set with every task scope read
// through readScope. The stored set and its maps stay unchanged.
func readPreferences(prefs store.NotificationPreferences) store.NotificationPreferences {
	read := store.CloneNotificationPreferences(prefs)
	if read.Version == 0 {
		return read
	}
	read.DefaultTaskScope = readScope(read.DefaultTaskScope)
	for workspaceID, scope := range read.WorkspaceTaskScopes {
		read.WorkspaceTaskScopes[workspaceID] = readScope(scope)
	}
	return read
}

// UpdatedAt returns the saved set's update time in UTC, or nil before the
// first save.
func (v View) UpdatedAt() *time.Time {
	if v.Preferences.UpdatedAt == nil {
		return nil
	}
	at := v.Preferences.UpdatedAt.UTC()
	return &at
}
