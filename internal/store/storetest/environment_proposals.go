package storetest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

func runEnvironmentPreviewURL(t *testing.T, x Fixture) {
	const link = "https://staging.example.test:8443/app"
	record := createEnvironment(t, x, store.EnvironmentInput{Name: "Staging", PreviewURL: link})
	plain := createEnvironment(t, x, store.EnvironmentInput{Name: "Plain"})
	if record.PreviewURL != link || plain.PreviewURL != "" {
		t.Fatalf("created links %q and %q", record.PreviewURL, plain.PreviewURL)
	}
	if kept := updateEnvironment(t, x, record.ID, store.EnvironmentPatch{Name: ptr("Stage")}); kept.PreviewURL != link {
		t.Fatalf("an edit of the name changed the link to %q", kept.PreviewURL)
	}
	before := environmentState(t, x)
	const secret = "hunter2hunter2"
	for _, refused := range []string{"https://user:" + secret + "@example.test", "https://example.test/?token=" + secret, "javascript:alert(1)", "https://example.test/%2574oken"} {
		_, err := x.Backend.UpdateEnvironment(x.Context, record.ID, store.EnvironmentPatch{Name: ptr("Renamed"), PreviewURL: &refused})
		requireEnvironmentField(t, err, "preview_url")
		if strings.Contains(err.Error(), secret) {
			t.Fatal("a refusal repeats the link")
		}
		_, err = x.Backend.CreateEnvironment(x.Context, store.EnvironmentInput{Name: "Other", PreviewURL: refused})
		requireEnvironmentField(t, err, "preview_url")
	}
	requireEnvironmentUnchanged(t, x, before, "a refused link")
	archiveEnvironment(t, x, record.ID, true)
	if restored := archiveEnvironment(t, x, record.ID, false); restored.PreviewURL != link {
		t.Fatalf("restored link %q", restored.PreviewURL)
	}
	if cleared := updateEnvironment(t, x, record.ID, store.EnvironmentPatch{PreviewURL: ptr("")}); cleared.PreviewURL != "" {
		t.Fatalf("cleared link %q", cleared.PreviewURL)
	}
	events := environmentEvents(t, x)
	if change := environmentChanges(t, events[len(events)-1])["preview_url"]; change.Old != link || change.New != "" {
		t.Fatalf("link change = %+v", change)
	}
	for _, environment := range mustEnvironments(t, x) {
		if environment.PreviewURL != "" {
			t.Fatalf("listed link %q", environment.PreviewURL)
		}
	}
}

func runEnvironmentAutoFix(t *testing.T, x Fixture) {
	record := createEnvironment(t, x, store.EnvironmentInput{Name: "Production"})
	if record.AutoFixEnabled {
		t.Fatal("a new environment has its policy on")
	}
	set := func(enabled bool) store.EnvironmentRecord {
		t.Helper()
		updated, err := x.Backend.SetEnvironmentAutoFix(x.Context, record.ID, enabled)
		requireOK(t, err)
		if updated.AutoFixEnabled != enabled {
			t.Fatalf("policy = %t, want %t", updated.AutoFixEnabled, enabled)
		}
		return updated
	}
	before := environmentState(t, x)
	set(false)
	requireEnvironmentUnchanged(t, x, before, "a policy that was already set")
	_, err := x.Backend.IssueEnvironmentKey(x.Context, record.ID, "deploy")
	requireOK(t, err)
	if updated := set(true); len(updated.Keys) != 1 {
		t.Fatalf("policy answer keys = %+v", updated.Keys)
	}
	events := environmentEvents(t, x)
	last := events[len(events)-1]
	if changes := environmentChanges(t, last); last.Kind != store.EnvironmentUpdatedEvent || last.ActorID == "" || len(changes) != 1 || changes["auto_fix_enabled"].Old != false || changes["auto_fix_enabled"].New != true {
		t.Fatalf("policy event %s %+v", last.Kind, changes)
	}
	// Edits, an archive, and a restore keep the policy.
	updateEnvironment(t, x, record.ID, store.EnvironmentPatch{Name: ptr("Prod")})
	archiveEnvironment(t, x, record.ID, true)
	before = environmentState(t, x)
	for _, enabled := range []bool{true, false} {
		_, err := x.Backend.SetEnvironmentAutoFix(x.Context, record.ID, enabled)
		requireEnvironmentArchived(t, err)
	}
	_, err = x.Backend.SetEnvironmentAutoFix(x.Context, "env-000000-000000", true)
	requireEnvironmentNotFound(t, err)
	foreign := foreignEnvironmentWorkspace(t, x)
	_, err = x.Backend.SetEnvironmentAutoFix(foreign.Context, record.ID, false)
	requireEnvironmentNotFound(t, err)
	requireEnvironmentUnchanged(t, x, before, "a refused policy change")
	if restored := archiveEnvironment(t, x, record.ID, false); !restored.AutoFixEnabled {
		t.Fatal("a restore changed the policy")
	}
	set(false)
}

func foreignEnvironmentWorkspace(t *testing.T, x Fixture) Fixture {
	t.Helper()
	y := x
	y.Workspace = x.Workspace + "-other"
	y.Context = store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), y.Workspace)
	_, err := x.Backend.BootstrapWorkspaceConfig(y.Context, &config.Config{Workspace: y.Workspace, Repos: []config.Repo{{Name: "app", URL: "https://example.test/app", Base: "main"}}})
	requireOK(t, err)
	return y
}

type environmentProposalCase struct {
	Fixture
	proposer, approver context.Context
}

func runEnvironmentProposals(t *testing.T, factory Factory) {
	for _, c := range []struct {
		name string
		run  func(*testing.T, environmentProposalCase)
	}{
		{"PendingChangesNothing", runEnvironmentProposalPending},
		{"Approvals", runEnvironmentProposalApprovals},
		{"Rejection", runEnvironmentProposalRejection},
		{"Repeats", runEnvironmentProposalRepeats},
		{"Refusals", runEnvironmentProposalRefusals},
		{"CredentialText", runEnvironmentProposalCredentials},
		{"Stale", runEnvironmentProposalStale},
		{"FailedEffects", runEnvironmentProposalFailedEffects},
		{"ListAndIsolation", runEnvironmentProposalList},
		{"Races", runEnvironmentProposalRaces},
	} {
		t.Run(c.name, func(t *testing.T) {
			x := factory.fresh(t, nil)
			person := func(id string) context.Context {
				return store.WithActor(x.Context, store.Actor{ID: "user:" + id, Role: core.ActorHuman})
			}
			c.run(t, environmentProposalCase{x, person("usr-proposer"), person("usr-approver")})
		})
	}
}

func (w environmentProposalCase) propose(t *testing.T, in store.EnvironmentProposalInput) store.EnvironmentProposal {
	t.Helper()
	p, created, err := w.Backend.CreateEnvironmentProposal(w.proposer, in)
	if err != nil || !created || p.State != store.EnvironmentProposalPending {
		t.Fatalf("propose %s: created %t state %s, %v", in.Kind, created, p.State, err)
	}
	return p
}

func (w environmentProposalCase) decide(p store.EnvironmentProposal, state store.EnvironmentProposalState, reason string) (store.EnvironmentProposalOutcome, error) {
	return w.Backend.DecideEnvironmentProposal(w.approver, store.EnvironmentProposalDecision{ProposalID: p.ID, Digest: p.Digest, State: state, Reason: reason})
}

func (w environmentProposalCase) approve(t *testing.T, p store.EnvironmentProposal) store.EnvironmentProposalOutcome {
	t.Helper()
	outcome, err := w.decide(p, store.EnvironmentProposalApproved, "")
	requireOK(t, err)
	if outcome.State != store.EnvironmentProposalApproved || outcome.DecidedBy != "user:usr-approver" || outcome.DecidedAt == nil {
		t.Fatalf("approved %+v", outcome.EnvironmentProposal)
	}
	return outcome
}

func (w environmentProposalCase) stored(t *testing.T, want store.EnvironmentProposal) {
	t.Helper()
	got, err := w.Backend.GetEnvironmentProposal(w.Context, want.ID)
	requireOK(t, err)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("stored %+v\nwant   %+v", got, want)
	}
}

// proposals is one valid request of every kind for the environment and its key.
func environmentProposalInputs(environmentID, keyID string) []store.EnvironmentProposalInput {
	rule := json.RawMessage(`{"kind":"commit_pattern","text":"<v>*-{commit}"}`)
	return []store.EnvironmentProposalInput{
		{RequestID: "create", Kind: store.EnvironmentProposalCreate, Payload: store.EnvironmentProposalPayload{Name: ptr("Café \"new\""), TrackedBranches: &map[string]string{"conveyor": "main", "app": "release/1"}, GitHubEnvironments: &[]string{"preview"}, VersionRule: rule, PreviewURL: ptr("https://new.example.test/")}},
		{RequestID: "update", Kind: store.EnvironmentProposalUpdate, EnvironmentID: environmentID, Payload: store.EnvironmentProposalPayload{VersionRule: json.RawMessage("null"), TimingWindowMinutes: ptr(5), PreviewURL: ptr("https://prod.example.test")}},
		{RequestID: "issue", Kind: store.EnvironmentProposalIssueKey, EnvironmentID: environmentID, Payload: store.EnvironmentProposalPayload{Label: "watcher"}},
		{RequestID: "revoke", Kind: store.EnvironmentProposalRevokeKey, EnvironmentID: environmentID, Payload: store.EnvironmentProposalPayload{KeyID: keyID}},
		{RequestID: "pipeline", Kind: store.EnvironmentProposalPipeline, EnvironmentID: environmentID, Payload: store.EnvironmentProposalPayload{Repository: "app", Pipeline: "Deploy production", ConfigReferences: []string{".github/workflows/deploy.yml", "DEPLOY_REGION"}}},
		{RequestID: "watcher", Kind: store.EnvironmentProposalWatcher, EnvironmentID: environmentID, Payload: store.EnvironmentProposalPayload{Repository: "app", Service: "api"}},
	}
}

func (w environmentProposalCase) seed(t *testing.T) (store.EnvironmentRecord, store.IssuedEnvironmentKey) {
	t.Helper()
	environment := createEnvironment(t, w.Fixture, store.EnvironmentInput{Name: "Production", TrackedBranches: map[string]string{"app": "main", "conveyor": "main"}, VersionRule: &store.EnvironmentVersionRule{Kind: store.EnvironmentCommitPattern, Text: "{commit}"}})
	key, err := w.Backend.IssueEnvironmentKey(w.Context, environment.ID, "deploy")
	requireOK(t, err)
	return environment, key
}

// liveEnvironments renders the records that a pending proposal must not change.
func liveEnvironments(t *testing.T, x Fixture) string {
	t.Helper()
	records, err := x.Backend.ListEnvironmentRecords(x.Context, store.EnvironmentListQuery{})
	requireOK(t, err)
	return string(core.JSONPayload(records))
}

func runEnvironmentProposalPending(t *testing.T, w environmentProposalCase) {
	environment, key := w.seed(t)
	live, events := liveEnvironments(t, w.Fixture), len(environmentEvents(t, w.Fixture))
	for i, in := range environmentProposalInputs(environment.ID, key.ID) {
		p := w.propose(t, in)
		if p.ProposedBy != "user:usr-proposer" || p.WorkspaceID != w.Workspace || p.Kind != in.Kind || p.EnvironmentID != in.EnvironmentID || len(p.Digest) != 64 || p.CreatedAt.IsZero() || p.DecidedAt != nil {
			t.Fatalf("proposed %+v", p)
		}
		w.stored(t, p)
		recorded := environmentEvents(t, w.Fixture)
		if last := recorded[len(recorded)-1]; len(recorded) != events+i+1 || last.Kind != store.EnvironmentProposedEvent || last.ActorID != "user:usr-proposer" || !strings.Contains(string(last.Payload), p.ID) {
			t.Fatalf("%s events: %d, last %s", in.Kind, len(recorded), last.Kind)
		}
	}
	if after := liveEnvironments(t, w.Fixture); after != live {
		t.Fatalf("pending proposals changed the environments:\n%s\n%s", live, after)
	}
}

func runEnvironmentProposalApprovals(t *testing.T, w environmentProposalCase) {
	environment, key := w.seed(t)
	_, err := w.Backend.SetEnvironmentAutoFix(w.Context, environment.ID, true)
	requireOK(t, err)
	var secrets []string
	kinds := map[store.EnvironmentProposalKind][]string{
		store.EnvironmentProposalCreate: {store.EnvironmentCreatedEvent}, store.EnvironmentProposalUpdate: {store.EnvironmentUpdatedEvent},
		store.EnvironmentProposalIssueKey: {store.EnvironmentKeyIssuedEvent}, store.EnvironmentProposalRevokeKey: {store.EnvironmentKeyRevokedEvent},
	}
	for _, in := range environmentProposalInputs(environment.ID, key.ID) {
		p := w.propose(t, in)
		live, events := liveEnvironments(t, w.Fixture), len(environmentEvents(t, w.Fixture))
		outcome := w.approve(t, p)
		w.stored(t, outcome.EnvironmentProposal)
		got := []string{}
		for _, event := range environmentEvents(t, w.Fixture)[events:] {
			if event.ActorID != "user:usr-approver" {
				t.Fatalf("%s event %s by %s", in.Kind, event.Kind, event.ActorID)
			}
			got = append(got, event.Kind)
		}
		want := append(slices.Clone(kinds[in.Kind]), store.EnvironmentProposalApprovedEvent)
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Fatalf("%s events = %v, want %v", in.Kind, got, want)
		}
		if changed := liveEnvironments(t, w.Fixture) != live; changed != (len(kinds[in.Kind]) > 0) {
			t.Fatalf("%s changed the environments: %t", in.Kind, changed)
		}
		if (outcome.Key != nil) != (in.Kind == store.EnvironmentProposalIssueKey) {
			t.Fatalf("%s key = %v", in.Kind, outcome.Key)
		}
		if outcome.Key != nil {
			secrets = append(secrets, outcome.Key.Value, strings.TrimPrefix(outcome.Key.Value, store.EnvironmentKeyPrefix+outcome.Key.ID+"_"))
			verified, err := w.Backend.CheckEnvironmentKey(w.Context, outcome.Key.Value)
			requireOK(t, err)
			if verified.EnvironmentID != environment.ID || verified.KeyID != outcome.ResultKeyID || verified.Label != "watcher" {
				t.Fatalf("approved key %+v", verified)
			}
		}
		// The repeat of an approval returns the decision without the effect.
		after := environmentState(t, w.Fixture)
		repeat := w.approve(t, p)
		if repeat.Key != nil || !reflect.DeepEqual(repeat.EnvironmentProposal, outcome.EnvironmentProposal) {
			t.Fatalf("repeat %+v", repeat)
		}
		requireEnvironmentUnchanged(t, w.Fixture, after, "a repeated approval")
	}
	requireInvalidEnvironmentKey(t, w.Fixture, key.Value, "a key that an approval revoked")
	for _, record := range mustEnvironments(t, w.Fixture) {
		switch record.ID {
		case environment.ID:
			if record.VersionRule != nil || record.TimingWindowMinutes != 5 || record.PreviewURL != "https://prod.example.test" || record.Name != "Production" || !record.AutoFixEnabled {
				t.Fatalf("updated %+v", record)
			}
		default:
			if record.Name != "Café \"new\"" || record.TimingWindowMinutes != 60 || record.CreatedBy != "user:usr-approver" || record.AutoFixEnabled || record.VersionRule == nil || record.VersionRule.Text != "<v>*-{commit}" {
				t.Fatalf("created %+v", record)
			}
		}
	}
	page, err := w.Backend.ListEnvironmentProposals(w.Context, store.EnvironmentProposalQuery{})
	requireOK(t, err)
	recorded := string(core.JSONPayload(page)) + fmt.Sprint(environmentState(t, w.Fixture))
	for _, event := range environmentEvents(t, w.Fixture) {
		recorded += string(event.Payload)
	}
	for _, secret := range append(secrets, key.Value) {
		if strings.Contains(recorded, secret) {
			t.Fatal("a proposal, a record, or an event holds a key value")
		}
	}
}

func runEnvironmentProposalRejection(t *testing.T, w environmentProposalCase) {
	environment, key := w.seed(t)
	for _, in := range environmentProposalInputs(environment.ID, key.ID) {
		p := w.propose(t, in)
		live, events := liveEnvironments(t, w.Fixture), len(environmentEvents(t, w.Fixture))
		rejected, err := w.decide(p, store.EnvironmentProposalRejected, " Not now. ")
		requireOK(t, err)
		if rejected.State != store.EnvironmentProposalRejected || rejected.DecisionReason != "Not now." || rejected.ResultEnvironmentID != "" || rejected.Key != nil {
			t.Fatalf("rejected %+v", rejected)
		}
		w.stored(t, rejected.EnvironmentProposal)
		recorded := environmentEvents(t, w.Fixture)
		if liveEnvironments(t, w.Fixture) != live || len(recorded) != events+1 || recorded[events].Kind != store.EnvironmentProposalRejectedEvent {
			t.Fatalf("the rejection of %s changed more than the proposal", in.Kind)
		}
		before := environmentState(t, w.Fixture)
		if _, err := w.decide(p, store.EnvironmentProposalApproved, ""); !errors.Is(err, store.ErrEnvironmentProposalDecided) {
			t.Fatalf("approval after a rejection: %v", err)
		}
		requireEnvironmentUnchanged(t, w.Fixture, before, "a second decision")
	}
}

func runEnvironmentProposalRepeats(t *testing.T, w environmentProposalCase) {
	environment, key := w.seed(t)
	for _, in := range environmentProposalInputs(environment.ID, key.ID) {
		p := w.propose(t, in)
		before := environmentState(t, w.Fixture)
		again, created, err := w.Backend.CreateEnvironmentProposal(w.proposer, in)
		if err != nil || created || !reflect.DeepEqual(again, p) {
			t.Fatalf("%s repeat: created %t %+v, %v", in.Kind, created, again, err)
		}
		other := store.EnvironmentProposalInput{RequestID: in.RequestID, Kind: store.EnvironmentProposalIssueKey, EnvironmentID: environment.ID, Payload: store.EnvironmentProposalPayload{Label: "other content"}}
		if _, _, err := w.Backend.CreateEnvironmentProposal(w.proposer, other); !errors.Is(err, store.ErrEnvironmentProposalConflict) {
			t.Fatalf("%s with other content: %v", in.Kind, err)
		}
		requireEnvironmentUnchanged(t, w.Fixture, before, "a repeat or a conflict")
		// Another person's request ID is another request.
		theirs, created, err := w.Backend.CreateEnvironmentProposal(w.approver, in)
		if err != nil || !created || theirs.ID == p.ID {
			t.Fatalf("another person's request: created %t %s, %v", created, theirs.ID, err)
		}
	}
	// A repeat after the decision and after the target changed still answers.
	in := environmentProposalInputs(environment.ID, key.ID)[1]
	p, _, err := w.Backend.CreateEnvironmentProposal(w.proposer, in)
	requireOK(t, err)
	approved := w.approve(t, p)
	if again, created, err := w.Backend.CreateEnvironmentProposal(w.proposer, in); err != nil || created || !reflect.DeepEqual(again, approved.EnvironmentProposal) {
		t.Fatalf("repeat after the approval: created %t %+v, %v", created, again, err)
	}
}

func runEnvironmentProposalRefusals(t *testing.T, w environmentProposalCase) {
	environment, key := w.seed(t)
	archived := createEnvironment(t, w.Fixture, store.EnvironmentInput{Name: "Old", Archived: true})
	inputs := environmentProposalInputs(environment.ID, key.ID)
	p := w.propose(t, inputs[1])
	before := environmentState(t, w.Fixture)
	refuse := func(name string, index int, change func(*store.EnvironmentProposalInput), check func(error) bool) {
		t.Helper()
		in := environmentProposalInputs(environment.ID, key.ID)[index]
		in.RequestID = "refused"
		change(&in)
		if _, _, err := w.Backend.CreateEnvironmentProposal(w.proposer, in); err == nil || !check(err) || strings.Contains(err.Error(), key.Value) {
			t.Errorf("%s: %v", name, err)
		}
	}
	field := func(want string) func(error) bool {
		return func(err error) bool {
			var refused *store.EnvironmentFieldError
			return errors.As(err, &refused) && refused.Field == want
		}
	}
	missing := func(err error) bool { var e *store.EnvironmentNotFoundError; return errors.As(err, &e) }
	closed := func(err error) bool { var e *store.EnvironmentArchivedError; return errors.As(err, &e) }
	type input = store.EnvironmentProposalInput
	refuse("no request ID", 0, func(in *input) { in.RequestID = "" }, field("request_id"))
	refuse("secret request ID", 0, func(in *input) { in.RequestID = key.Value }, field("request_id"))
	refuse("unknown kind", 0, func(in *input) { in.Kind = "delete_environment" }, field("kind"))
	refuse("create with a target", 0, func(in *input) { in.EnvironmentID = environment.ID }, field("environment_id"))
	refuse("create without a name", 0, func(in *input) { in.Payload.Name = nil }, field("name"))
	refuse("taken name", 0, func(in *input) { in.Payload.Name = ptr("PRODUCTION") }, field("name"))
	refuse("foreign repository", 0, func(in *input) { in.Payload.TrackedBranches = &map[string]string{"elsewhere": "main"} }, field("tracked_branches"))
	refuse("unsafe link", 0, func(in *input) { in.Payload.PreviewURL = ptr("https://u:p@example.test") }, field("preview_url"))
	refuse("key value as a name", 0, func(in *input) { in.Payload.Name = &key.Value }, field("name"))
	refuse("mixed payload", 0, func(in *input) { in.Payload.Label = "deploy" }, field("payload"))
	refuse("too large", 0, func(in *input) {
		branches := map[string]string{}
		for i := range 2000 {
			branches[fmt.Sprintf("repository-%d", i)] = strings.Repeat("b", 100)
		}
		in.Payload.TrackedBranches = &branches
	}, field("payload"))
	refuse("no target", 1, func(in *input) { in.EnvironmentID = "" }, field("environment_id"))
	refuse("missing target", 1, func(in *input) { in.EnvironmentID = "env-000000-000000" }, missing)
	refuse("archived target", 1, func(in *input) { in.EnvironmentID = archived.ID }, closed)
	refuse("no change", 1, func(in *input) { in.Payload = store.EnvironmentProposalPayload{Name: ptr("Production")} }, field("payload"))
	refuse("empty change", 1, func(in *input) { in.Payload = store.EnvironmentProposalPayload{} }, field("payload"))
	refuse("key value as a label", 2, func(in *input) { in.Payload.Label = key.Value }, field("label"))
	refuse("archived key target", 2, func(in *input) { in.EnvironmentID = archived.ID }, closed)
	refuse("key value as a key ID", 3, func(in *input) { in.Payload.KeyID = key.Value }, field("key_id"))
	refuse("missing key", 3, func(in *input) { in.Payload.KeyID = "envkey_missing" }, missing)
	refuse("pipeline repository", 4, func(in *input) { in.Payload.Repository = "elsewhere" }, field("repository"))
	refuse("pipeline command", 4, func(in *input) { in.Payload.Pipeline = "deploy; rm -rf /" }, field("pipeline"))
	refuse("pipeline value", 4, func(in *input) { in.Payload.ConfigReferences = []string{"REGION=eu"} }, field("config_references"))
	refuse("pipeline secret", 4, func(in *input) { in.Payload.ConfigReferences = []string{key.Value} }, field("config_references"))
	refuse("pipeline target", 4, func(in *input) { in.EnvironmentID = archived.ID }, closed)
	refuse("watcher without a service", 5, func(in *input) { in.Payload.Service = "" }, field("service"))
	refuse("watcher with a pipeline", 5, func(in *input) { in.Payload.Pipeline = "deploy" }, field("payload"))

	system := store.WithActor(w.Context, store.SystemActor())
	inputs[0].RequestID = "refused"
	if _, _, err := w.Backend.CreateEnvironmentProposal(system, inputs[0]); !errors.Is(err, store.ErrEnvironmentProposalActor) {
		t.Errorf("proposal by the system: %v", err)
	}
	if _, _, err := w.Backend.CreateEnvironmentProposal(store.WithWorkspace(t.Context(), w.Workspace), inputs[0]); !errors.Is(err, store.ErrMissingActor) {
		t.Errorf("proposal without an actor: %v", err)
	}
	decision := store.EnvironmentProposalDecision{ProposalID: p.ID, Digest: p.Digest, State: store.EnvironmentProposalApproved}
	for name, c := range map[string]struct {
		ctx    context.Context
		change func(*store.EnvironmentProposalDecision)
		check  func(error) bool
	}{
		"system":        {system, nil, func(err error) bool { return errors.Is(err, store.ErrEnvironmentProposalActor) }},
		"other digest":  {w.approver, func(d *store.EnvironmentProposalDecision) { d.Digest = strings.Repeat("a", 64) }, func(err error) bool { return errors.Is(err, store.ErrEnvironmentProposalChanged) }},
		"no digest":     {w.approver, func(d *store.EnvironmentProposalDecision) { d.Digest = "" }, field("digest")},
		"pending":       {w.approver, func(d *store.EnvironmentProposalDecision) { d.State = store.EnvironmentProposalPending }, field("decision")},
		"missing":       {w.approver, func(d *store.EnvironmentProposalDecision) { d.ProposalID = "envp_missing" }, func(err error) bool { return errors.Is(err, store.ErrEnvironmentProposalNotFound) }},
		"secret reason": {w.approver, func(d *store.EnvironmentProposalDecision) { d.Reason = key.Value }, field("reason")},
		"long reason":   {w.approver, func(d *store.EnvironmentProposalDecision) { d.Reason = strings.Repeat("é", 1001) }, field("reason")},
	} {
		d := decision
		if c.change != nil {
			c.change(&d)
		}
		if _, err := w.Backend.DecideEnvironmentProposal(c.ctx, d); err == nil || !c.check(err) || strings.Contains(err.Error(), key.Value) {
			t.Errorf("decision %s: %v", name, err)
		}
	}
	requireEnvironmentUnchanged(t, w.Fixture, before, "a refused proposal or decision")
	w.stored(t, p)
}

// runEnvironmentProposalCredentials sends synthetic credentials in every text
// that a person or an agent writes into a proposal. No refusal, record, or event
// holds one.
func runEnvironmentProposalCredentials(t *testing.T, w environmentProposalCase) {
	environment, key := w.seed(t)
	pending := w.propose(t, environmentProposalInputs(environment.ID, key.ID)[2])
	before := environmentState(t, w.Fixture)
	letters := strings.Repeat("abcde", 4)
	for _, secret := range []string{
		"glpat-" + letters, "ghp_" + letters + letters, "AKIA" + strings.Repeat("Q", 16), "npm_" + letters, "sk_live_" + letters, "xoxb-" + letters, key.Value,
		"Zk3v9QpL7xRt2WbN8mYc4HfD", "Zk3v9QpL7xRt%32WbN8mYc4HfD",
	} {
		refused := func(what, field string, err error) {
			t.Helper()
			var refusal *store.EnvironmentFieldError
			if !errors.As(err, &refusal) || refusal.Field != field || strings.Contains(err.Error(), secret) {
				t.Errorf("%s with %s...: %v", what, secret[:4], err)
			}
		}
		for i, c := range []struct {
			index  int
			field  string
			change func(*store.EnvironmentProposalPayload)
		}{
			{2, "label", func(p *store.EnvironmentProposalPayload) { p.Label = secret }},
			{4, "pipeline", func(p *store.EnvironmentProposalPayload) { p.Pipeline = secret }},
			{4, "pipeline", func(p *store.EnvironmentProposalPayload) { p.Pipeline = "Deploy " + secret + " now" }},
			{4, "config_references", func(p *store.EnvironmentProposalPayload) { p.ConfigReferences = []string{"ok", secret} }},
			{5, "service", func(p *store.EnvironmentProposalPayload) { p.Service = secret }},
		} {
			in := environmentProposalInputs(environment.ID, key.ID)[c.index]
			in.RequestID = fmt.Sprintf("credential-%d", i)
			c.change(&in.Payload)
			_, _, err := w.Backend.CreateEnvironmentProposal(w.proposer, in)
			refused(c.field, c.field, err)
		}
		if !strings.HasPrefix(secret, "Zk3") {
			// Names from Git and GitHub can look random, so only known shapes are
			// refused there.
			for field, change := range map[string]func(*store.EnvironmentProposalPayload){
				"name":                func(p *store.EnvironmentProposalPayload) { p.Name = &secret },
				"tracked_branches":    func(p *store.EnvironmentProposalPayload) { p.TrackedBranches = &map[string]string{"app": secret} },
				"github_environments": func(p *store.EnvironmentProposalPayload) { p.GitHubEnvironments = &[]string{secret} },
				"version_rule": func(p *store.EnvironmentProposalPayload) {
					p.VersionRule = core.JSONPayload(store.EnvironmentVersionRule{Kind: store.EnvironmentCommitPattern, Text: secret + "-{commit}"})
				},
			} {
				in := environmentProposalInputs(environment.ID, key.ID)[1]
				in.RequestID = "credential-" + field
				change(&in.Payload)
				_, _, err := w.Backend.CreateEnvironmentProposal(w.proposer, in)
				refused(field, field, err)
			}
		}
		for _, state := range []store.EnvironmentProposalState{store.EnvironmentProposalApproved, store.EnvironmentProposalRejected} {
			_, err := w.decide(pending, state, "Use "+secret+" for this.")
			refused("reason", "reason", err)
		}
	}
	_, err := w.decide(pending, store.EnvironmentProposalRejected, "See https://user:pass@example.test")
	requireEnvironmentField(t, err, "reason")
	requireEnvironmentUnchanged(t, w.Fixture, before, "a proposal with a credential")
	w.stored(t, pending)
	page, err := w.Backend.ListEnvironmentProposals(w.Context, store.EnvironmentProposalQuery{})
	requireOK(t, err)
	if page.Total != 1 {
		t.Fatalf("%d proposals are stored, want the one without a credential", page.Total)
	}
	// Ordinary text with IDs and a commit passes.
	if _, err := w.decide(pending, store.EnvironmentProposalRejected, "Note: ask ops@example.test. Replaced by "+key.ID+" in "+strings.Repeat("0a1b", 10)+", see task 261230-5f32c0."); err != nil {
		t.Fatalf("ordinary reason: %v", err)
	}
}

func runEnvironmentProposalStale(t *testing.T, w environmentProposalCase) {
	environment, key := w.seed(t)
	proposals := []store.EnvironmentProposal{}
	for _, in := range environmentProposalInputs(environment.ID, key.ID)[1:] {
		proposals = append(proposals, w.propose(t, in))
	}
	updateEnvironment(t, w.Fixture, environment.ID, store.EnvironmentPatch{TimingWindowMinutes: ptr(61)})
	before := environmentState(t, w.Fixture)
	for _, p := range proposals {
		if _, err := w.decide(p, store.EnvironmentProposalApproved, ""); !errors.Is(err, store.ErrEnvironmentProposalStale) {
			t.Fatalf("approval of a stale %s: %v", p.Kind, err)
		}
		w.stored(t, p)
	}
	requireEnvironmentUnchanged(t, w.Fixture, before, "a stale approval")
	for _, p := range proposals {
		if _, err := w.decide(p, store.EnvironmentProposalRejected, ""); err != nil {
			t.Fatalf("rejection of a stale %s: %v", p.Kind, err)
		}
	}
}

// runEnvironmentProposalFailedEffects approves proposals whose rule stopped
// holding while their target stayed the same. Nothing is stored in part.
func runEnvironmentProposalFailedEffects(t *testing.T, w environmentProposalCase) {
	environment, key := w.seed(t)
	inputs := environmentProposalInputs(environment.ID, key.ID)
	create, issue, revoke := w.propose(t, inputs[0]), w.propose(t, inputs[2]), w.propose(t, inputs[3])
	createEnvironment(t, w.Fixture, store.EnvironmentInput{Name: "CAFÉ \"NEW\""})
	requireOK(t, w.Backend.RevokeEnvironmentKey(w.Context, environment.ID, key.ID))
	for i := range store.MaxEnvironmentKeys {
		_, err := w.Backend.IssueEnvironmentKey(w.Context, environment.ID, fmt.Sprintf("key %d", i))
		requireOK(t, err)
	}
	before := environmentState(t, w.Fixture)
	_, err := w.decide(create, store.EnvironmentProposalApproved, "")
	requireEnvironmentField(t, err, "name")
	_, err = w.decide(revoke, store.EnvironmentProposalApproved, "")
	requireEnvironmentNotFound(t, err)
	var limit *store.EnvironmentKeyLimitError
	if outcome, err := w.decide(issue, store.EnvironmentProposalApproved, ""); !errors.As(err, &limit) || outcome.Key != nil {
		t.Fatalf("approval over the key limit: %v", err)
	}
	requireEnvironmentUnchanged(t, w.Fixture, before, "a failed approval")
	for _, p := range []store.EnvironmentProposal{create, issue, revoke} {
		w.stored(t, p)
	}
}

func runEnvironmentProposalList(t *testing.T, w environmentProposalCase) {
	environment, key := w.seed(t)
	ids := []string{}
	for _, in := range environmentProposalInputs(environment.ID, key.ID) {
		ids = append(ids, w.propose(t, in).ID)
	}
	first, err := w.Backend.GetEnvironmentProposal(w.Context, ids[4])
	requireOK(t, err)
	w.approve(t, first)
	read := func(ctx context.Context, query store.EnvironmentProposalQuery) ([]string, int) {
		t.Helper()
		page, err := w.Backend.ListEnvironmentProposals(ctx, query)
		requireOK(t, err)
		got := []string{}
		for i, p := range page.Items {
			got = append(got, p.ID)
			if i > 0 && page.Items[i-1].CreatedAt.Before(p.CreatedAt) {
				t.Fatal("proposals are not newest first")
			}
		}
		return got, page.Total
	}
	all, total := read(w.Context, store.EnvironmentProposalQuery{})
	if total != 6 || len(all) != 6 {
		t.Fatalf("listed %v of %d", all, total)
	}
	if page, total := read(w.Context, store.EnvironmentProposalQuery{Limit: 2, Offset: 3}); total != 6 || !slices.Equal(page, all[3:5]) {
		t.Fatalf("page %v of %d, all %v", page, total, all)
	}
	if page, total := read(w.Context, store.EnvironmentProposalQuery{State: store.EnvironmentProposalApproved}); total != 1 || page[0] != first.ID {
		t.Fatalf("approved %v of %d", page, total)
	}
	if _, total := read(w.Context, store.EnvironmentProposalQuery{State: store.EnvironmentProposalPending}); total != 5 {
		t.Fatalf("%d pending", total)
	}
	foreign := foreignEnvironmentWorkspace(t, w.Fixture)
	if page, total := read(foreign.Context, store.EnvironmentProposalQuery{}); total != 0 || len(page) != 0 {
		t.Fatalf("another workspace lists %v", page)
	}
	if _, err := w.Backend.GetEnvironmentProposal(foreign.Context, ids[0]); !errors.Is(err, store.ErrEnvironmentProposalNotFound) {
		t.Fatalf("foreign read: %v", err)
	}
	person := store.WithActor(foreign.Context, store.Actor{ID: "user:usr-foreign", Role: core.ActorHuman})
	pending, err := w.Backend.GetEnvironmentProposal(w.Context, ids[0])
	requireOK(t, err)
	if _, err := w.Backend.DecideEnvironmentProposal(person, store.EnvironmentProposalDecision{ProposalID: pending.ID, Digest: pending.Digest, State: store.EnvironmentProposalApproved}); !errors.Is(err, store.ErrEnvironmentProposalNotFound) {
		t.Fatalf("foreign decision: %v", err)
	}
	_, _, err = w.Backend.CreateEnvironmentProposal(person, environmentProposalInputs(environment.ID, key.ID)[1])
	requireEnvironmentNotFound(t, err)
	w.stored(t, pending)
}

func runEnvironmentProposalRaces(t *testing.T, w environmentProposalCase) {
	environment, key := w.seed(t)
	inputs := environmentProposalInputs(environment.ID, key.ID)
	// Identical requests store one proposal.
	var ids [4]string
	acts := []func() error{}
	for i := range ids {
		acts = append(acts, func() error {
			p, _, err := w.Backend.CreateEnvironmentProposal(w.proposer, inputs[2])
			ids[i] = p.ID
			return err
		})
	}
	if results := environmentRace(acts...); environmentWinners(results) != 4 || ids[0] != ids[1] || ids[0] != ids[2] || ids[0] != ids[3] {
		t.Fatalf("racing requests %v: %v", ids, results)
	}
	p, err := w.Backend.GetEnvironmentProposal(w.Context, ids[0])
	requireOK(t, err)
	// The same person's racing approvals mint one key and return it once.
	var keys [4]*store.IssuedEnvironmentKey
	acts = acts[:0]
	for i := range keys {
		acts = append(acts, func() error {
			outcome, err := w.decide(p, store.EnvironmentProposalApproved, "")
			keys[i] = outcome.Key
			return err
		})
	}
	results := environmentRace(acts...)
	minted := 0
	for _, issued := range keys {
		if issued != nil {
			minted++
		}
	}
	records, err := w.Backend.ListEnvironmentRecords(w.Context, store.EnvironmentListQuery{})
	requireOK(t, err)
	if environmentWinners(results) != 4 || minted != 1 || len(records[0].Keys) != 2 {
		t.Fatalf("racing approvals returned %d keys and stored %d: %v", minted, len(records[0].Keys), results)
	}
	// An approval, a rejection, and an ordinary edit of the target: the approval
	// and the edit never both apply to the reviewed record.
	p = w.propose(t, inputs[1])
	var edited store.EnvironmentRecord
	results = environmentRace(
		func() error { _, err := w.decide(p, store.EnvironmentProposalApproved, ""); return err },
		func() error { _, err := w.decide(p, store.EnvironmentProposalRejected, ""); return err },
		func() error {
			var err error
			edited, err = w.Backend.UpdateEnvironment(w.Context, environment.ID, store.EnvironmentPatch{Name: ptr("Edited")})
			return err
		},
	)
	final, err := w.Backend.GetEnvironmentProposal(w.Context, p.ID)
	requireOK(t, err)
	approved := final.State == store.EnvironmentProposalApproved
	if results[2] != nil || (results[0] == nil) != approved || (results[1] == nil) != (final.State == store.EnvironmentProposalRejected) || final.State == store.EnvironmentProposalPending {
		t.Fatalf("race left %s: %v", final.State, results)
	}
	if stored := mustEnvironments(t, w.Fixture)[0]; stored.Name != "Edited" || (stored.TimingWindowMinutes == 5) != approved || approved && edited.TimingWindowMinutes != 5 {
		t.Fatalf("race left %s and %+v", final.State, stored)
	}
}
