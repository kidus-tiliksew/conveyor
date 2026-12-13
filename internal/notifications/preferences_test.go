package notifications

// Closed schema and role-aware defaults (req-operator-notifications AC-1.1,
// AC-1.2, AC-1.3; component-operator-notifications invariants 2 and 4).
// Every failure message holds a fixed label, a count, or a boolean.

import (
	"encoding/json"
	"errors"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// validReplacement returns a whole, valid body as a mutable value.
func validReplacement() map[string]any {
	return map[string]any{
		"categories":            map[string]any{"approvals": "immediate", "failures": "immediate", "proposals": "off", "feedback": "digest", "completions": "off", "forum": "digest"},
		"default_task_scope":    "all",
		"digest":                map[string]any{"cadence": "daily", "utc_hour": 9},
		"workspace_task_scopes": map[string]any{},
	}
}

func encodeReplacement(t *testing.T, body map[string]any) []byte {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal("encode the test body failed")
	}
	return raw
}

func TestNotificationParseReplacementTable(t *testing.T) {
	type edit func(map[string]any)
	setCategory := func(category string, value any) edit {
		return func(body map[string]any) { body["categories"].(map[string]any)[category] = value }
	}
	setDigest := func(field string, value any) edit {
		return func(body map[string]any) { body["digest"].(map[string]any)[field] = value }
	}
	set := func(field string, value any) edit { return func(body map[string]any) { body[field] = value } }
	drop := func(field string) edit { return func(body map[string]any) { delete(body, field) } }

	accepted := []struct {
		label string
		edits []edit
		check func(store.NotificationPreferences) bool
	}{
		{"the base body", nil, func(p store.NotificationPreferences) bool {
			return p.DefaultTaskScope == "all" && p.DigestCadence == "daily" && p.DigestUTCHour == 9 && len(p.WorkspaceTaskScopes) == 0 && p.WorkspaceTaskScopes != nil
		}},
		{"subscribed default scope", []edit{set("default_task_scope", "subscribed")}, func(p store.NotificationPreferences) bool { return p.DefaultTaskScope == "subscribed" }},
		{"hourly cadence keeps its hour", []edit{setDigest("cadence", "hourly"), setDigest("utc_hour", 4)}, func(p store.NotificationPreferences) bool {
			return p.DigestCadence == "hourly" && p.DigestUTCHour == 4
		}},
		{"hour 0", []edit{setDigest("utc_hour", 0)}, func(p store.NotificationPreferences) bool { return p.DigestUTCHour == 0 }},
		{"hour 23", []edit{setDigest("utc_hour", 23)}, func(p store.NotificationPreferences) bool { return p.DigestUTCHour == 23 }},
		{"both override scopes", []edit{set("workspace_task_scopes", map[string]any{"alpha": "subscribed", "beta": "all"})}, func(p store.NotificationPreferences) bool {
			return maps.Equal(p.WorkspaceTaskScopes, map[string]string{"alpha": "subscribed", "beta": "all"})
		}},
		{"a workspace named like the retired scope", []edit{set("workspace_task_scopes", map[string]any{"assigned_to_me": "all"})}, func(p store.NotificationPreferences) bool {
			return maps.Equal(p.WorkspaceTaskScopes, map[string]string{"assigned_to_me": "all"})
		}},
	}
	for _, category := range Categories {
		for _, mode := range []string{"off", "immediate", "digest"} {
			accepted = append(accepted, struct {
				label string
				edits []edit
				check func(store.NotificationPreferences) bool
			}{"mode " + mode + " for " + category, []edit{setCategory(category, mode)}, func(p store.NotificationPreferences) bool { return p.Categories[category] == mode }})
		}
	}
	for _, c := range accepted {
		body := validReplacement()
		for _, e := range c.edits {
			e(body)
		}
		prefs, err := ParseReplacement(encodeReplacement(t, body))
		if err != nil {
			t.Errorf("%s: refused", c.label)
			continue
		}
		if len(prefs.Categories) != 6 || !c.check(prefs) {
			t.Errorf("%s: parsed set differs (categories=%d)", c.label, len(prefs.Categories))
		}
	}

	refused := []struct {
		label string
		edits []edit
		field string
	}{
		{"hour -1", []edit{setDigest("utc_hour", -1)}, "digest.utc_hour"},
		{"hour 24", []edit{setDigest("utc_hour", 24)}, "digest.utc_hour"},
		{"fractional hour", []edit{setDigest("utc_hour", 9.5)}, "digest.utc_hour"},
		{"hour as text", []edit{setDigest("utc_hour", "9")}, "digest.utc_hour"},
		{"null hour", []edit{setDigest("utc_hour", nil)}, "digest.utc_hour"},
		{"missing hour for hourly", []edit{setDigest("cadence", "hourly"), func(b map[string]any) { delete(b["digest"].(map[string]any), "utc_hour") }}, "digest.utc_hour"},
		{"weekly cadence", []edit{setDigest("cadence", "weekly")}, "digest.cadence"},
		{"upper-case cadence", []edit{setDigest("cadence", "Daily")}, "digest.cadence"},
		{"blank cadence", []edit{setDigest("cadence", "")}, "digest.cadence"},
		{"numeric cadence", []edit{setDigest("cadence", 1)}, "digest.cadence"},
		{"unknown digest field", []edit{setDigest("timezone", "UTC")}, "digest.timezone"},
		{"null digest", []edit{set("digest", nil)}, "digest"},
		{"digest as text", []edit{set("digest", "daily")}, "digest"},
		{"unknown mode", []edit{setCategory("approvals", "never")}, "categories.approvals"},
		{"upper-case mode", []edit{setCategory("failures", "OFF")}, "categories.failures"},
		{"blank mode", []edit{setCategory("proposals", "")}, "categories.proposals"},
		{"null mode", []edit{setCategory("feedback", nil)}, "categories.feedback"},
		{"numeric mode", []edit{setCategory("completions", 1)}, "categories.completions"},
		{"unknown category", []edit{setCategory("mentions", "off")}, "categories.mentions"},
		{"missing category", []edit{func(b map[string]any) { delete(b["categories"].(map[string]any), "completions") }}, "categories.completions"},
		// A replacement names all six keys: a missing forum key is refused
		// on a write, unlike a legacy stored row on a read (invariant 4;
		// component-operator-notifications v5, Public surfaces).
		{"missing forum category", []edit{func(b map[string]any) { delete(b["categories"].(map[string]any), "forum") }}, "categories.forum"},
		{"null forum mode", []edit{setCategory("forum", nil)}, "categories.forum"},
		{"unknown forum mode", []edit{setCategory("forum", "weekly")}, "categories.forum"},
		{"plural forum category", []edit{setCategory("forums", "off")}, "categories.forums"},
		{"categories as a list", []edit{set("categories", []any{"off"})}, "categories"},
		{"unknown default scope", []edit{set("default_task_scope", "mine")}, "default_task_scope"},
		// The retired scope is refused on every write (AC-1.1, AC-1.3;
		// DEC-163(2)).
		{"retired default scope", []edit{set("default_task_scope", "assigned_to_me")}, "default_task_scope"},
		{"retired override scope", []edit{set("workspace_task_scopes", map[string]any{"alpha": "assigned_to_me"})}, "workspace_task_scopes.alpha"},
		{"upper-case default scope", []edit{set("default_task_scope", "Subscribed")}, "default_task_scope"},
		{"null default scope", []edit{set("default_task_scope", nil)}, "default_task_scope"},
		{"missing default scope", []edit{drop("default_task_scope")}, "default_task_scope"},
		{"missing categories", []edit{drop("categories")}, "categories"},
		{"missing digest", []edit{drop("digest")}, "digest"},
		{"missing overrides", []edit{drop("workspace_task_scopes")}, "workspace_task_scopes"},
		{"null overrides", []edit{set("workspace_task_scopes", nil)}, "workspace_task_scopes"},
		{"overrides as a list", []edit{set("workspace_task_scopes", []any{})}, "workspace_task_scopes"},
		{"unknown override scope", []edit{set("workspace_task_scopes", map[string]any{"alpha": "none"})}, "workspace_task_scopes.alpha"},
		{"null override scope", []edit{set("workspace_task_scopes", map[string]any{"alpha": nil})}, "workspace_task_scopes.alpha"},
		{"blank override workspace", []edit{set("workspace_task_scopes", map[string]any{"": "all"})}, "workspace_task_scopes."},
		{"padded override workspace", []edit{set("workspace_task_scopes", map[string]any{" alpha": "all"})}, "workspace_task_scopes. alpha"},
		{"override workspace with a NUL character", []edit{set("workspace_task_scopes", map[string]any{"alpha\x00": "all"})}, "workspace_task_scopes.alpha\x00"},
		{"a user selector", []edit{set("user_id", "usr_other")}, "user_id"},
		{"a workspace selector", []edit{set("workspace_id", "alpha")}, "workspace_id"},
	}
	for _, c := range refused {
		body := validReplacement()
		for _, e := range c.edits {
			e(body)
		}
		_, err := ParseReplacement(encodeReplacement(t, body))
		var invalid *ValidationError
		if !errors.As(err, &invalid) || invalid.Field != c.field || invalid.Message == "" {
			t.Errorf("%s: refused=%t named the expected field=%t", c.label, errors.As(err, &invalid), invalid != nil && invalid.Field == c.field)
		}
	}

	base := string(encodeReplacement(t, validReplacement()))
	raw := []struct {
		label, body, field string
	}{
		{"repeated top-level key", `{"categories":{"approvals":"off","failures":"off","proposals":"off","feedback":"off","completions":"off"},` + base[1:], "categories"},
		{"repeated category", strings.Replace(base, `"approvals":"immediate"`, `"approvals":"immediate","approvals":"off"`, 1), "categories.approvals"},
		{"repeated override", strings.Replace(base, `"workspace_task_scopes":{}`, `"workspace_task_scopes":{"alpha":"all","alpha":"subscribed"}`, 1), "workspace_task_scopes.alpha"},
		{"a list body", `[]`, "body"},
		{"a text body", `"notifications"`, "body"},
		{"a null body", `null`, "body"},
		{"an empty body", ``, "body"},
		{"a cut body", base[:len(base)-1], "body"},
		{"a second value", base + ` {}`, "body"},
		{"exponent hour", strings.Replace(base, `"utc_hour":9`, `"utc_hour":9e0`, 1), "digest.utc_hour"},
		{"decimal hour", strings.Replace(base, `"utc_hour":9`, `"utc_hour":9.0`, 1), "digest.utc_hour"},
	}
	for _, c := range raw {
		_, err := ParseReplacement([]byte(c.body))
		var invalid *ValidationError
		if !errors.As(err, &invalid) || invalid.Field != c.field {
			t.Errorf("%s: refused=%t named the expected field=%t", c.label, errors.As(err, &invalid), invalid != nil && invalid.Field == c.field)
		}
	}
}

func TestNotificationDefaults(t *testing.T) {
	cases := []struct {
		label                string
		operate, confirm     bool
		view                 bool
		approvals, proposals string
		failures, feedback   string
		forum                string
	}{
		{"no capability", false, false, false, "off", "off", "off", "off", "off"},
		{"view_workspace only", false, false, true, "off", "off", "off", "off", "digest"},
		{"operate_gates only", true, false, false, "immediate", "off", "immediate", "digest", "off"},
		{"confirm_documents only", false, true, false, "off", "digest", "off", "off", "off"},
		{"every capability", true, true, true, "immediate", "digest", "immediate", "digest", "digest"},
	}
	for _, c := range cases {
		want := map[string]string{"approvals": c.approvals, "failures": c.failures, "proposals": c.proposals, "feedback": c.feedback, "completions": "off", "forum": c.forum}
		if got := DefaultCategories(c.operate, c.confirm, c.view); !maps.Equal(got, want) {
			t.Errorf("%s: defaults differ", c.label)
		}
		unsaved := EffectiveCategories(store.NotificationPreferences{}, c.operate, c.confirm, c.view)
		if !maps.Equal(unsaved, want) {
			t.Errorf("%s: unsaved effective categories differ from the defaults", c.label)
		}
		unsaved["completions"] = "immediate"
		if again := EffectiveCategories(store.NotificationPreferences{}, c.operate, c.confirm, c.view); again["completions"] != "off" {
			t.Errorf("%s: a caller's edit reached the next result", c.label)
		}
	}

	// A saved set applies in every workspace whatever the capabilities.
	saved := store.NotificationPreferences{Version: 3, Categories: map[string]string{"approvals": "digest", "failures": "off", "proposals": "immediate", "feedback": "off", "completions": "immediate", "forum": "off"}}
	for _, caps := range [][3]bool{{false, false, false}, {true, false, true}, {false, true, true}, {true, true, true}} {
		got := EffectiveCategories(saved, caps[0], caps[1], caps[2])
		if !maps.Equal(got, saved.Categories) {
			t.Errorf("saved set with operate=%t confirm=%t view=%t: effective categories differ", caps[0], caps[1], caps[2])
		}
		got["approvals"] = "off"
		if saved.Categories["approvals"] != "digest" {
			t.Fatal("saved set: the result shares its map with the stored set")
		}
	}

	// A set saved before the forum category holds five keys. Its forum
	// reads digest under every capability, its other modes stay, and the
	// read changes no stored map (invariant 4; DEC-171(2)). Another missing
	// key still reads off.
	legacy := store.NotificationPreferences{Version: 4, Categories: map[string]string{"approvals": "immediate", "failures": "off", "proposals": "off", "feedback": "digest", "completions": "off"}}
	wantLegacy := map[string]string{"approvals": "immediate", "failures": "off", "proposals": "off", "feedback": "digest", "completions": "off", "forum": "digest"}
	for _, caps := range [][3]bool{{false, false, false}, {true, true, true}} {
		if got := EffectiveCategories(legacy, caps[0], caps[1], caps[2]); !maps.Equal(got, wantLegacy) {
			t.Errorf("legacy set with view=%t: forum digest=%t", caps[2], got["forum"] == "digest")
		}
	}
	if _, held := legacy.Categories["forum"]; held || len(legacy.Categories) != 5 || legacy.Version != 4 {
		t.Fatal("legacy set: the read changed the stored set")
	}
	partial := store.NotificationPreferences{Version: 1, Categories: map[string]string{"forum": "immediate"}}
	if got := EffectiveCategories(partial, true, true, true); got["forum"] != "immediate" || got["approvals"] != "off" || got["proposals"] != "off" {
		t.Error("partial set: a saved forum mode or a missing other key differs")
	}

	if cadence, hour := DefaultDigestSchedule(); cadence != "daily" || hour != 9 {
		t.Errorf("default digest schedule: daily=%t hour 9=%t", cadence == "daily", hour == 9)
	}
}

// TestNotificationEffectiveTaskScope proves the unsaved default subscribed
// (AC-1.2; DEC-163(2)) and the in-memory read of a stored assigned_to_me as
// subscribed, as the default and as a workspace override, with the stored
// set unchanged (AC-1.1; component-operator-notifications invariant 2).
func TestNotificationEffectiveTaskScope(t *testing.T) {
	saved := store.NotificationPreferences{Version: 1, DefaultTaskScope: "all", WorkspaceTaskScopes: map[string]string{"alpha": "subscribed"}}
	legacy := store.NotificationPreferences{Version: 3, DefaultTaskScope: "assigned_to_me", WorkspaceTaskScopes: map[string]string{"alpha": "assigned_to_me", "beta": "all"}}
	cases := []struct {
		label     string
		prefs     store.NotificationPreferences
		workspace string
		want      string
	}{
		{"unsaved set", store.NotificationPreferences{DefaultTaskScope: "all", WorkspaceTaskScopes: map[string]string{"alpha": "all"}}, "alpha", "subscribed"},
		{"saved set with no default", store.NotificationPreferences{Version: 1}, "alpha", "subscribed"},
		{"workspace override", saved, "alpha", "subscribed"},
		{"saved default", saved, "beta", "all"},
		{"legacy workspace override", legacy, "alpha", "subscribed"},
		{"legacy default", legacy, "gamma", "subscribed"},
		{"all override over a legacy default", legacy, "beta", "all"},
	}
	for _, c := range cases {
		if got := EffectiveTaskScope(c.prefs, c.workspace); got != c.want {
			t.Errorf("%s: scope matches=%t", c.label, got == c.want)
		}
	}
	if legacy.DefaultTaskScope != "assigned_to_me" || !maps.Equal(legacy.WorkspaceTaskScopes, map[string]string{"alpha": "assigned_to_me", "beta": "all"}) {
		t.Error("the effective scope read changed the stored set")
	}
}

func TestNotificationBuildView(t *testing.T) {
	// No active membership: every global category is off and the list is
	// empty, not null.
	empty := BuildView(store.NotificationPreferences{}, nil)
	if !maps.Equal(empty.Categories, DefaultCategories(false, false, false)) || empty.Workspaces == nil || len(empty.Workspaces) != 0 || empty.TaskScopes == nil ||
		empty.DefaultTaskScope != "subscribed" || empty.DigestCadence != "daily" || empty.DigestUTCHour != 9 || empty.UpdatedAt() != nil {
		t.Fatal("no membership: the unsaved view differs")
	}

	// Different roles: each global category takes its default when any
	// workspace grants its capability, and each workspace keeps its own.
	access := []WorkspaceAccess{
		{ID: "alpha", Name: "Alpha", Role: core.WorkspaceRoleMaintainer, OperateGates: true},
		{ID: "beta", Name: "Beta", Role: core.WorkspaceRoleViewer},
		{ID: "gamma", Name: "Gamma", Role: core.WorkspaceRoleOperator, OperateGates: true, ConfirmDocuments: true},
	}
	unsaved := BuildView(store.NotificationPreferences{}, access[:2])
	if !maps.Equal(unsaved.Categories, DefaultCategories(true, false, true)) {
		t.Error("unsaved view: global categories differ from the maintainer defaults")
	}
	if len(unsaved.Workspaces) != 2 || !maps.Equal(unsaved.Workspaces[0].EffectiveCategories, DefaultCategories(true, false, true)) || !maps.Equal(unsaved.Workspaces[1].EffectiveCategories, DefaultCategories(false, false, true)) {
		t.Error("unsaved view: per-workspace categories differ")
	}
	all := BuildView(store.NotificationPreferences{}, access)
	if !maps.Equal(all.Categories, DefaultCategories(true, true, true)) {
		t.Error("unsaved view with an operator workspace: global categories differ")
	}

	// A saved set applies everywhere and carries its own schedule and
	// overrides.
	at := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	saved := store.NotificationPreferences{Version: 2, Categories: map[string]string{"approvals": "off", "failures": "digest", "proposals": "off", "feedback": "off", "completions": "immediate", "forum": "immediate"},
		DefaultTaskScope: "subscribed", DigestCadence: "hourly", DigestUTCHour: 5, WorkspaceTaskScopes: map[string]string{"beta": "all", "removed": "subscribed"}, UpdatedAt: &at}
	view := BuildView(saved, access)
	// The override of a workspace that is not in access stays out of the
	// view.
	if !maps.Equal(view.Categories, saved.Categories) || view.DefaultTaskScope != "subscribed" || view.DigestCadence != "hourly" || view.DigestUTCHour != 5 ||
		!maps.Equal(view.TaskScopes, map[string]string{"beta": "all"}) || len(saved.WorkspaceTaskScopes) != 2 || view.UpdatedAt() == nil || !view.UpdatedAt().Equal(at) {
		t.Fatal("saved view differs from the saved set")
	}
	for _, workspace := range view.Workspaces {
		if !maps.Equal(workspace.EffectiveCategories, saved.Categories) {
			t.Errorf("saved view: workspace with operate=%t has other categories", workspace.OperateGates)
		}
	}
}

// TestNotificationBuildViewReadsLegacyForum proves that a set saved before
// the forum category, with five keys, serves forum as digest in the global
// categories and in every workspace, keeps its other saved modes, version,
// and update time, and leaves the stored set without a forum key
// (component-operator-notifications v5 invariant 4, State and failure;
// DEC-171(2)).
func TestNotificationBuildViewReadsLegacyForum(t *testing.T) {
	at := time.Date(2026, 12, 13, 8, 0, 0, 0, time.UTC)
	legacy := store.NotificationPreferences{Version: 7, Categories: map[string]string{"approvals": "off", "failures": "digest", "proposals": "off", "feedback": "off", "completions": "immediate"},
		DefaultTaskScope: "all", DigestCadence: "daily", DigestUTCHour: 9, WorkspaceTaskScopes: map[string]string{}, UpdatedAt: &at}
	want := map[string]string{"approvals": "off", "failures": "digest", "proposals": "off", "feedback": "off", "completions": "immediate", "forum": "digest"}
	view := BuildView(legacy, []WorkspaceAccess{{ID: "alpha", Name: "Alpha", Role: core.WorkspaceRoleViewer}})
	if !maps.Equal(view.Categories, want) || len(view.Workspaces) != 1 || !maps.Equal(view.Workspaces[0].EffectiveCategories, want) {
		t.Fatalf("legacy view: forum digest=%t", view.Categories["forum"] == "digest")
	}
	if view.Preferences.Version != 7 || view.UpdatedAt() == nil || !view.UpdatedAt().Equal(at) {
		t.Fatal("legacy view: the version or update time differs")
	}
	if _, held := legacy.Categories["forum"]; held || len(legacy.Categories) != 5 {
		t.Fatal("legacy view: building the view changed the stored set")
	}
}

// TestNotificationBuildViewReadsLegacyScope proves that a set stored before
// migrations 192 and 0062 serves subscribed for its assigned_to_me default
// and workspace overrides, in the view's scope fields and its copy of the
// set, while the stored set, its maps, version, and update time stay
// unchanged (req-operator-notifications AC-1.1; component-operator-notifications
// invariant 2).
func TestNotificationBuildViewReadsLegacyScope(t *testing.T) {
	at := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	legacy := store.NotificationPreferences{Version: 5, Categories: map[string]string{"approvals": "immediate", "failures": "off", "proposals": "off", "feedback": "off", "completions": "off"},
		DefaultTaskScope: "assigned_to_me", DigestCadence: "daily", DigestUTCHour: 9, WorkspaceTaskScopes: map[string]string{"alpha": "assigned_to_me", "beta": "all"}, UpdatedAt: &at}
	access := []WorkspaceAccess{{ID: "alpha", Name: "Alpha", Role: core.WorkspaceRoleOperator, OperateGates: true}, {ID: "beta", Name: "Beta", Role: core.WorkspaceRoleViewer}}
	view := BuildView(legacy, access)
	if view.DefaultTaskScope != "subscribed" || !maps.Equal(view.TaskScopes, map[string]string{"alpha": "subscribed", "beta": "all"}) {
		t.Fatalf("legacy view: default subscribed=%t overrides read=%t", view.DefaultTaskScope == "subscribed", maps.Equal(view.TaskScopes, map[string]string{"alpha": "subscribed", "beta": "all"}))
	}
	if view.Preferences.DefaultTaskScope != "subscribed" || !maps.Equal(view.Preferences.WorkspaceTaskScopes, map[string]string{"alpha": "subscribed", "beta": "all"}) {
		t.Fatal("legacy view: the copy of the set still holds the retired scope")
	}
	if view.Preferences.Version != 5 || view.UpdatedAt() == nil || !view.UpdatedAt().Equal(at) {
		t.Fatal("legacy view: the version or update time differs")
	}
	if legacy.DefaultTaskScope != "assigned_to_me" || !maps.Equal(legacy.WorkspaceTaskScopes, map[string]string{"alpha": "assigned_to_me", "beta": "all"}) || legacy.Version != 5 || !legacy.UpdatedAt.Equal(at) {
		t.Fatal("legacy view: building the view changed the stored set")
	}
}
