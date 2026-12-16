package store

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/docsection"
	"github.com/kidus-tiliksew/conveyor/internal/redact"
	"github.com/kidus-tiliksew/conveyor/internal/verification"
)

func TestDesignCitationResolvesOutlineIDOrExactHeading(t *testing.T) {
	const documentID = "component-citation"
	raw := "## Cutover\nThe body phrase unique-body-phrase is not a heading.\n## Same\none\n## Same\ntwo\n"
	raw += strings.Repeat("## Later\npage\n", 12)
	long := strings.Repeat("H", 4<<10+1)
	raw += "## " + long + "\nbeyond the outline heading limit\n"
	raw += "## Caf\xff\ninvalid byte in the heading\n"
	raw += "```\n## Fenced only\n```\n"
	cleaned, sections := docsection.Parse(raw)
	id := func(heading string, nth int) string {
		t.Helper()
		seen := 0
		for _, section := range sections {
			if section.Heading == heading {
				if seen == nth {
					return section.ID
				}
				seen++
			}
		}
		t.Fatalf("heading %q occurrence %d missing", heading, nth)
		return ""
	}
	cutover := id("Cutover", 0)
	firstSame := id("Same", 0)
	secondSame := id("Same", 1)
	later := id("Later", 11)
	full := id(long, 0)
	if full == "" || later == "" {
		t.Fatal("expected later and long headings")
	}
	invalidHeading := ""
	for _, section := range sections {
		if strings.HasPrefix(section.Heading, "Caf") {
			invalidHeading = section.Heading
		}
	}
	if !strings.Contains(invalidHeading, "\uFFFD") {
		t.Fatalf("invalid heading was not cleaned: %q", invalidHeading)
	}
	order := core.WorkOrder{GovernanceSnapshot: &core.GovernanceSnapshot{Designs: []core.GovernanceDesignContext{{
		ID: documentID, Version: 8, Content: raw,
	}}}}
	authority := VerificationAuthoritySnapshot{}
	cite := func(version int, sectionID string) VerificationCitation {
		return VerificationCitation{DocumentID: documentID, Version: version, SectionID: sectionID}
	}
	if !verificationCitationResolves(cite(8, cutover), authority, order, true) {
		t.Fatal("copied outline id did not resolve")
	}
	if !verificationCitationResolves(cite(8, later), authority, order, true) {
		t.Fatal("id past the first outline page did not resolve")
	}
	if !verificationCitationResolves(cite(8, "Cutover"), authority, order, true) {
		t.Fatal("exact heading did not resolve")
	}
	if !verificationCitationResolves(cite(8, "Same"), authority, order, true) || firstSame == secondSame {
		t.Fatal("duplicate heading did not resolve through either id")
	}
	if !verificationCitationResolves(cite(8, firstSame), authority, order, true) || !verificationCitationResolves(cite(8, secondSame), authority, order, true) {
		t.Fatal("duplicate heading ids did not both resolve")
	}
	if !verificationCitationResolves(cite(8, long), authority, order, true) {
		t.Fatal("full heading past the outline limit did not resolve")
	}
	if !verificationCitationResolves(cite(8, invalidHeading), authority, order, true) {
		t.Fatal("cleaned heading did not resolve")
	}
	if cleaned == raw {
		t.Fatal("invalid UTF-8 was not replaced")
	}
	refused := []VerificationCitation{
		cite(8, ""),
		cite(8, "unique-body-phrase"),
		cite(8, "Fenced only"),
		cite(8, long[:4<<10]),
		cite(8, "Cutove"),
		cite(8, "s99"),
		cite(8, "s01"),
		cite(9, cutover),
		{DocumentID: "missing-design", Version: 8, SectionID: cutover},
	}
	for _, citation := range refused {
		if verificationCitationResolves(citation, authority, order, true) {
			t.Fatalf("citation %+v resolved", citation)
		}
	}
	if verificationCitationResolves(cite(8, cutover), authority, order, false) {
		t.Fatal("a finding accepted a design citation")
	}
	preamble := "# Title\nintro only\n## One\nbody\n"
	order.GovernanceSnapshot.Designs[0].Content = preamble
	_, preambleSections := docsection.Parse(preamble)
	if preambleSections[0].Heading != "" || !verificationCitationResolves(cite(8, preambleSections[0].ID), authority, order, true) {
		t.Fatal("preamble id did not resolve")
	}
	if verificationCitationResolves(cite(8, ""), authority, order, true) {
		t.Fatal("empty citation matched the empty preamble heading")
	}
	plain := "no heading here\n"
	order.GovernanceSnapshot.Designs[0].Content = plain
	_, plainSections := docsection.Parse(plain)
	if len(plainSections) != 1 || !verificationCitationResolves(cite(8, plainSections[0].ID), authority, order, true) {
		t.Fatal("heading-free document id did not resolve")
	}
	order.GovernanceSnapshot.Designs[0].Content = ""
	if verificationCitationResolves(cite(8, "s0"), authority, order, true) {
		t.Fatal("empty document resolved")
	}
	headed := "## s9\nbody mentions s0\n"
	order.GovernanceSnapshot.Designs[0].Content = headed
	if !verificationCitationResolves(cite(8, "s9"), authority, order, true) {
		t.Fatal("heading equal to another id did not resolve")
	}
	if !verificationCitationResolves(cite(8, "s0"), authority, order, true) {
		t.Fatal("the only outline id did not resolve")
	}
	if verificationCitationResolves(cite(8, "s1"), authority, order, true) {
		t.Fatal("s1 matched the s9 heading or the s0 id")
	}
	order.GovernanceSnapshot.Designs[0].Content = "## s10\nbody has s1 inside s10 and s100\n"
	if !verificationCitationResolves(cite(8, "s10"), authority, order, true) || !verificationCitationResolves(cite(8, "s0"), authority, order, true) {
		t.Fatal("s10 heading or its outline id did not resolve")
	}
	if verificationCitationResolves(cite(8, "s1"), authority, order, true) || verificationCitationResolves(cite(8, "s100"), authority, order, true) {
		t.Fatal("s1 prefix-matched s10 or s100")
	}
	plan := &core.SpecVersion{Version: 3, Content: "done when DC-2 holds"}
	planOrder := core.WorkOrder{}
	planAuthority := VerificationAuthoritySnapshot{Plan: plan}
	if !verificationCitationResolves(VerificationCitation{DocumentID: "approved_plan", Version: 3, SectionID: "DC-2"}, planAuthority, planOrder, false) {
		t.Fatal("plan section id did not resolve")
	}
	if verificationCitationResolves(VerificationCitation{DocumentID: "approved_plan", Version: 3, SectionID: "DC-9"}, planAuthority, planOrder, false) {
		t.Fatal("missing plan section resolved")
	}
	requirementOrder := core.WorkOrder{ServedRequirementSnapshot: []core.ServedRequirementContext{{
		ID: "req-citation", Version: 4,
		Statements: []core.RequirementStatement{{ID: "REQ-1", AcceptanceCriteria: []core.AcceptanceCriterion{{ID: "AC-1.1"}}}},
	}}}
	if !verificationCitationResolves(VerificationCitation{DocumentID: "req-citation", Version: 4, SectionID: "REQ-1"}, authority, requirementOrder, false) {
		t.Fatal("requirement statement did not resolve")
	}
	if !verificationCitationResolves(VerificationCitation{DocumentID: "req-citation", Version: 4, SectionID: "AC-1.1"}, authority, requirementOrder, false) {
		t.Fatal("acceptance criterion did not resolve")
	}
	if verificationCitationResolves(VerificationCitation{DocumentID: "req-citation", Version: 5, SectionID: "REQ-1"}, authority, requirementOrder, false) {
		t.Fatal("wrong requirement version resolved")
	}
	if !utf8.ValidString(cleaned) {
		t.Fatal("cleaned content is not valid UTF-8")
	}
}

type preUpgradeDesignCitationFixture struct {
	backend         *volatileMemory
	ctx             context.Context
	access          VerificationAccess
	contextID       string
	obligation      VerificationObligation
	subject         core.VerificationSubject
	coverage        VerificationCoverage
	persistedRunID  string
	invalidRef      VerificationCoverageReference
	invalidCitation VerificationCitation
}

func newPreUpgradeDesignCitationFixture(t *testing.T, taskID string, withPersistedAttempt bool) preUpgradeDesignCitationFixture {
	t.Helper()
	return designCitationFixture(t, taskID, withPersistedAttempt, "unique-body-phrase")
}

func designCitationFixture(t *testing.T, taskID string, withPersistedAttempt bool, section string) preUpgradeDesignCitationFixture {
	t.Helper()
	backend := NewVolatileBackend().(*volatileMemory)
	now := time.Now().UTC()
	head := strings.Repeat("a", 40)
	workerActor := Actor{ID: UserActorID("worker"), Role: core.ActorUser}
	const workspace = "demo"
	ctx := WithWorkspace(WithActor(context.Background(), workerActor), workspace)

	task := core.Task{
		ID:              taskID,
		Workspace:       workspace,
		Repo:            "conveyor",
		Title:           taskID,
		BaseBranch:      "main",
		Branch:          "conveyor/task-" + taskID,
		State:           core.TaskRunning,
		NextStage:       core.StageVerify,
		ReviewedHeadSHA: head,
		CreatedAt:       now,
	}
	task.SetupContract.VerifyStage = true
	if err := backend.CreateTask(ctx, task); err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	job := core.Job{ID: taskID + "-verify-1", TaskID: taskID, Stage: core.StageVerify, State: core.JobPending}
	if err := backend.CreateJob(ctx, job); err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	order := core.WorkOrder{
		ID:             job.ID,
		JobID:          job.ID,
		TaskID:         taskID,
		Stage:          core.StageVerify,
		State:          core.WorkOrderQueued,
		HeadSHA:        head,
		QueueEnteredAt: now,
		QueueDeadline:  now.Add(time.Hour),
		CreatedAt:      now,
	}
	if err := storetestFor(backend).CreateWorkOrder(ctx, order); err != nil {
		t.Fatalf("CreateWorkOrder: %v", err)
	}
	claim := core.WorkOrderClaim{
		ClaimantID:       core.TaskRunClaimantID("worker"),
		SessionID:        "verification",
		ClientToken:      "verification-fixture-token",
		Lease:            time.Hour,
		ExecutionTimeout: time.Hour,
		Requirements: []core.ServedRequirementContext{{
			ID:      "req-fixture",
			Version: 1,
			Statements: []core.RequirementStatement{{
				ID:                 "REQ-1",
				Statement:          "Observe the state",
				AcceptanceCriteria: []core.AcceptanceCriterion{{ID: "AC-1.1", Statement: "Retain the observation"}},
			}},
		}},
		Governance: &core.GovernanceSnapshot{
			Designs: []core.GovernanceDesignContext{{
				ID:      "component-citation",
				Version: 8,
				Content: "## " + syntheticHeadingToken + "\nThe body phrase unique-body-phrase is not a heading.\n",
			}},
		},
	}
	claimed, err := storetestFor(backend).ClaimWorkOrder(ctx, order.ID, claim)
	if err != nil {
		t.Fatalf("ClaimWorkOrder: %v", err)
	}
	access := VerificationAccess{
		TaskID:             claimed.TaskID,
		WorkOrderID:        claimed.ID,
		WorkOrderAttemptID: claimed.AttemptID,
		ClientToken:        claim.ClientToken,
		Claim:              core.WorkOrderClaimIdentity{ClaimantID: claim.ClaimantID, SessionID: claim.SessionID},
	}
	pins := []core.VerificationPin{
		{Kind: "requirement", DocumentID: "req-fixture", Version: 1},
		{Kind: "system_design", DocumentID: "component-citation", Version: 8},
	}
	revisions := []core.VerificationRevision{{Repository: "conveyor", RemoteIdentity: "https://example.test/conveyor", SHA: head}}
	created, err := backend.ApplyVerification(ctx, VerificationCommand{
		Kind:   VerificationCreateContext,
		Key:    "prepare",
		Access: access,
		Context: &VerificationContext{
			Revisions:     revisions,
			GoverningPins: pins,
			Discovery:     []json.RawMessage{core.JSONPayload(map[string]any{"repository": "conveyor", "revision": head, "state": "no_manifest"})},
		},
	})
	if err != nil {
		t.Fatalf("VerificationCreateContext: %v", err)
	}
	selection := VerificationSelection{
		Receipt: verification.SelectionReceipt{
			SchemaVersion:    1,
			ManifestRevision: head,
			SourceRevision:   head,
			ContextPins: []verification.Pin{
				{Kind: "requirement", DocumentID: "req-fixture", Version: 1},
				{Kind: "system_design", DocumentID: "component-citation", Version: 8},
			},
			Stage:       "verify",
			Kits:        []verification.KitReceipt{},
			Diagnostics: []verification.Diagnostic{},
		},
		Subjects: []VerificationSubjectContract{},
	}
	if _, err := backend.ApplyVerification(ctx, VerificationCommand{
		Kind:      VerificationRecordSelection,
		Access:    access,
		ContextID: created.ID,
		Selection: &selection,
	}); err != nil {
		t.Fatalf("VerificationRecordSelection: %v", err)
	}

	invalidRef := VerificationCoverageReference{DocumentID: "component-citation", Version: 8, SectionID: section}
	invalidCitation := VerificationCitation(invalidRef)
	obligation := VerificationObligation{
		ID:          "ordinary",
		ContextID:   created.ID,
		Description: "Observe the test state",
		Sources:     []VerificationCitation{invalidCitation},
		Contract: verification.Exercise{
			ID:                 "ordinary",
			Kind:               "script",
			Argv:               []string{"true"},
			TimeoutSeconds:     30,
			RequiredAssertions: []verification.Assertion{},
			RetryPolicy:        "safe_to_replay",
			SafetyBasis:        "read-only observation",
			Operations:         []verification.Operation{},
		},
		CreatedBy: workerActor.ID,
	}
	obligation.Digest = verificationHash(verificationJSON(obligation))
	obligation.CreatedAt = now
	subject := core.VerificationSubject{Kind: "ordinary", ObligationID: obligation.ID, ContractDigest: obligation.Digest}
	reqRef := VerificationCoverageReference{DocumentID: "req-fixture", Version: 1, SectionID: "AC-1.1"}
	coverage := VerificationCoverage{
		Sources: []VerificationCoverageSource{
			{Source: reqRef, Disposition: "covered", Explanation: "Observed by ordinary exercise.", Subjects: []core.VerificationSubject{subject}},
			{Source: invalidRef, Disposition: "covered", Explanation: "Observed by ordinary exercise.", Subjects: []core.VerificationSubject{subject}},
		},
		ObligationIDs: []string{obligation.ID},
		Justification: "Pre-upgrade design coverage.",
	}
	const persistedRunID = "pre-upgrade-run-1"
	if withPersistedAttempt {
		backend.mu.Lock()
		putRow := func(row VerificationRow) {
			backend.verificationRows[workspace+"\x00"+row.Table+"\x00"+row.ID] = row
		}
		ctxRowKey := workspace + "\x00verification_contexts\x00" + created.ID
		ctxRow, ok := backend.verificationRows[ctxRowKey]
		if !ok {
			backend.mu.Unlock()
			t.Fatalf("missing context row %q", ctxRowKey)
		}
		vc := verificationDecode[VerificationContext](ctxRow)
		vc.Coverage = &coverage
		ctxRow.Body = verificationJSON(vc)
		backend.verificationRows[ctxRowKey] = ctxRow

		obID := created.ID + ":" + obligation.ID
		putRow(verificationRow("verification_obligations", obID, taskID, created.ID, "", obID, "", obligation))

		exit := 0
		ended := now.Add(time.Second)
		attempt := VerificationAttempt{
			ID:                 persistedRunID,
			ContextID:          created.ID,
			StartKey:           "start-1",
			WorkOrderAttemptID: access.WorkOrderAttemptID,
			CreatedBy:          workerActor.ID,
			Subject:            subject,
			Ordinal:            1,
			State:              "succeeded",
			SafeInputs:         map[string]json.RawMessage{},
			CoverageDigest:     verificationHash(verificationJSON(coverage)),
			StartedAt:          now,
			EndedAt:            &ended,
			ExitCode:           &exit,
		}
		putRow(verificationRow("verification_attempts", persistedRunID, taskID, created.ID, persistedRunID, created.ID+":start-1", "succeeded", attempt))
		backend.mu.Unlock()
	}

	return preUpgradeDesignCitationFixture{
		backend:         backend,
		ctx:             ctx,
		access:          access,
		contextID:       created.ID,
		obligation:      obligation,
		subject:         subject,
		coverage:        coverage,
		persistedRunID:  persistedRunID,
		invalidRef:      invalidRef,
		invalidCitation: invalidCitation,
	}
}

func assertCitationUnresolvedRefusal(t *testing.T, err error) {
	t.Helper()
	if !errors.Is(err, ErrVerificationInvalid) {
		t.Fatalf("got err=%v, want ErrVerificationInvalid", err)
	}
	var refusal *VerificationRefusal
	if !errors.As(err, &refusal) || refusal.Code != VerificationCodeCitationUnresolved {
		t.Fatalf("got refusal=%v, want code %s", err, VerificationCodeCitationUnresolved)
	}
}

func TestPreUpgradeInvalidDesignReferenceCompatibility(t *testing.T) {
	for _, section := range []string{"unique-body-phrase", syntheticHeadingToken, "s0"} {
		t.Run("retry later start and seal with "+section, func(t *testing.T) {
			checkCitationLifecycle(t, section)
		})
	}

	t.Run("reject new invalid tuple in open context and seal without attempts", func(t *testing.T) {
		f := newPreUpgradeDesignCitationFixture(t, "task-preupgrade-new-invalid", true)
		newInvalidCoverage := VerificationCoverage{
			Sources: append(append([]VerificationCoverageSource{}, f.coverage.Sources...), VerificationCoverageSource{
				Source:      VerificationCoverageReference{DocumentID: "component-citation", Version: 8, SectionID: "not a heading"},
				Disposition: "covered",
				Explanation: "New invalid design reference.",
				Subjects:    []core.VerificationSubject{f.subject},
			}),
			ObligationIDs: []string{f.obligation.ID},
			Justification: "Attempt with a new invalid design reference.",
		}
		_, err := f.backend.ApplyVerification(f.ctx, VerificationCommand{
			Kind:      VerificationStartAttempt,
			Access:    f.access,
			ContextID: f.contextID,
			Key:       "start-new-invalid",
			Coverage:  &newInvalidCoverage,
			Attempt:   &VerificationAttempt{Subject: f.subject, SafeInputs: map[string]json.RawMessage{}, EffectiveActions: []core.VerificationPermission{}},
		})
		assertCitationUnresolvedRefusal(t, err)

		noAttempts := newPreUpgradeDesignCitationFixture(t, "task-no-attempts-seal", false)
		_, err = noAttempts.backend.ApplyVerification(noAttempts.ctx, VerificationCommand{
			Kind:      VerificationSeal,
			Access:    noAttempts.access,
			ContextID: noAttempts.contextID,
			Submission: &VerificationSubmission{
				Outcome: "succeeded",
				Coverage: VerificationCoverage{
					Sources:       []VerificationCoverageSource{{Source: noAttempts.invalidRef, Disposition: "covered", Explanation: "Invalid design reference without attempts.", Subjects: []core.VerificationSubject{}}},
					ObligationIDs: []string{},
					Justification: "Seal without attempts using an invalid design reference.",
				},
			},
		})
		assertCitationUnresolvedRefusal(t, err)
	})

	t.Run("identical obligation retry succeeds and new obligation rejects", func(t *testing.T) {
		f := newPreUpgradeDesignCitationFixture(t, "task-preupgrade-obligation", true)

		retryObligation := f.obligation
		retryObligation.CreatedAt = time.Time{}
		retryObligation.CreatedBy = ""
		retryObligation.Digest = ""
		retryReceipt, err := f.backend.ApplyVerification(f.ctx, VerificationCommand{
			Kind:       VerificationRegisterObligation,
			Access:     f.access,
			ContextID:  f.contextID,
			Obligation: &retryObligation,
		})
		if err != nil {
			t.Fatalf("identical obligation retry failed: %v", err)
		}
		if retryReceipt.ID != f.obligation.ID || retryReceipt.Digest != f.obligation.Digest {
			t.Fatalf("identical obligation retry receipt=%+v, want ID=%q Digest=%q", retryReceipt, f.obligation.ID, f.obligation.Digest)
		}

		newObligation := retryObligation
		newObligation.ID = "ordinary-new"
		newObligation.Contract.ID = "ordinary-new"
		_, err = f.backend.ApplyVerification(f.ctx, VerificationCommand{
			Kind:       VerificationRegisterObligation,
			Access:     f.access,
			ContextID:  f.contextID,
			Obligation: &newObligation,
		})
		assertCitationUnresolvedRefusal(t, err)
	})
}

const syntheticHeadingToken = "ghp_" + "Conformance0123456789abcdefABCDEF"

func checkCitationLifecycle(t *testing.T, section string) {
	t.Helper()
	stored, _ := redact.New(nil).Redact(section)
	f := designCitationFixture(t, "task-preupgrade-ok", section != "s0", stored)
	f.coverage.Sources[1].Source.SectionID = section
	if section == "s0" {
		registered, err := f.backend.ApplyVerification(f.ctx, VerificationCommand{
			Kind: VerificationRegisterObligation, Access: f.access, ContextID: f.contextID, Obligation: &f.obligation,
		})
		if err != nil || registered.Digest != f.subject.ContractDigest {
			t.Fatalf("register outline citation: %+v, %v", registered, err)
		}
		first, err := f.backend.ApplyVerification(f.ctx, VerificationCommand{
			Kind: VerificationStartAttempt, Access: f.access, ContextID: f.contextID, Key: "start-1", Coverage: &f.coverage,
			Attempt: &VerificationAttempt{Subject: f.subject, SafeInputs: map[string]json.RawMessage{}, EffectiveActions: []core.VerificationPermission{}},
		})
		if err != nil {
			t.Fatalf("start with outline citation: %v", err)
		}
		f.persistedRunID = first.ID
		f.finishRun(t, first.ID, "report-start-1")
	}

	retryReceipt, err := f.backend.ApplyVerification(f.ctx, VerificationCommand{
		Kind:      VerificationStartAttempt,
		Access:    f.access,
		ContextID: f.contextID,
		Key:       "start-1",
		Coverage:  &f.coverage,
		Attempt:   &VerificationAttempt{Subject: f.subject, SafeInputs: map[string]json.RawMessage{}, EffectiveActions: []core.VerificationPermission{}},
	})
	if err != nil {
		t.Fatalf("identical start retry failed: %v", err)
	}
	if retryReceipt.ID != f.persistedRunID {
		t.Fatalf("retry receipt ID=%q, want %q", retryReceipt.ID, f.persistedRunID)
	}

	laterReceipt, err := f.backend.ApplyVerification(f.ctx, VerificationCommand{
		Kind:      VerificationStartAttempt,
		Access:    f.access,
		ContextID: f.contextID,
		Key:       "start-2",
		Coverage:  &f.coverage,
		Attempt:   &VerificationAttempt{Subject: f.subject, SafeInputs: map[string]json.RawMessage{}, EffectiveActions: []core.VerificationPermission{}},
	})
	if err != nil {
		t.Fatalf("later start failed: %v", err)
	}
	if laterReceipt.ID == "" || laterReceipt.ID == f.persistedRunID {
		t.Fatalf("later start receipt ID=%q, want new ID distinct from %q", laterReceipt.ID, f.persistedRunID)
	}

	f.finishRun(t, laterReceipt.ID, "report-start-2")

	sealReceipt, err := f.backend.ApplyVerification(f.ctx, VerificationCommand{
		Kind:      VerificationSeal,
		Access:    f.access,
		ContextID: f.contextID,
		Submission: &VerificationSubmission{
			Outcome:  "succeeded",
			Coverage: f.coverage,
		},
	})
	if err != nil {
		t.Fatalf("seal failed: %v", err)
	}
	if sealReceipt.State != "succeeded" {
		t.Fatalf("seal receipt state=%q, want succeeded", sealReceipt.State)
	}
}

func (f preUpgradeDesignCitationFixture) finishRun(t *testing.T, runID, reportID string) {
	t.Helper()
	exit := 0
	no := false
	at := time.Now().UTC().Format(time.RFC3339Nano)
	head := strings.Repeat("a", 40)
	report := core.VerificationEvidence{
		SchemaVersion:      1,
		ID:                 reportID,
		SubmissionKey:      reportID,
		Type:               "execution_report",
		CapturedAt:         at,
		ReceivedAt:         at,
		SubmittedBy:        UserActorID("worker"),
		CapturedBy:         core.VerificationCaptureActor{Identity: "fixture-tool", Kind: "tool", Version: "1", Attribution: "self_reported"},
		WorkspaceID:        "demo",
		TaskID:             f.access.TaskID,
		WorkOrderID:        f.access.WorkOrderID,
		WorkOrderAttemptID: f.access.WorkOrderAttemptID,
		ContextID:          f.contextID,
		RunID:              runID,
		Subject:            f.subject,
		Revisions:          []core.VerificationRevision{{Repository: "conveyor", RemoteIdentity: "https://example.test/conveyor", SHA: head}},
		GoverningPins:      []core.VerificationPin{{Kind: "requirement", DocumentID: "req-fixture", Version: 1}, {Kind: "system_design", DocumentID: "component-citation", Version: 8}},
		SafeInputs:         map[string]json.RawMessage{},
		Environment:        core.VerificationEnvironment{Target: "fixture", OS: "unknown", Architecture: "unknown", Runtime: "unknown", Deployment: "unknown"},
		Payload:            core.JSONPayload(core.ExecutionReportPayload{Argv: []string{"true"}, Tool: "true", ToolVersion: "1", Runtime: "fixture", StartedAt: at, EndedAt: at, ExitCode: &exit, TimedOut: &no, Cancelled: &no, StdoutSHA256: strings.Repeat("a", 64), StderrSHA256: strings.Repeat("b", 64), StdoutTruncated: &no, StderrTruncated: &no}),
	}
	reportBytes, err := json.Marshal(report)
	if err != nil {
		t.Fatalf("marshal report: %v", err)
	}
	if _, err := f.backend.ApplyVerification(f.ctx, VerificationCommand{
		Kind:      VerificationWriteEvidence,
		Access:    f.access,
		ContextID: f.contextID,
		RunID:     runID,
		Key:       report.SubmissionKey,
		Evidence:  []json.RawMessage{reportBytes},
	}); err != nil {
		t.Fatalf("write execution report for later start failed: %v", err)
	}

	if _, err := f.backend.ApplyVerification(f.ctx, VerificationCommand{
		Kind:      VerificationTerminateAttempt,
		Access:    f.access,
		ContextID: f.contextID,
		RunID:     runID,
		Attempt:   &VerificationAttempt{State: "succeeded", ExitCode: &exit},
	}); err != nil {
		t.Fatalf("terminate later start failed: %v", err)
	}
}

func TestRedactedHeadingRefusedBeforeRegistration(t *testing.T) {
	f := designCitationFixture(t, "task-raw-heading", false, syntheticHeadingToken)
	before := len(f.backend.verificationRows)
	for _, cmd := range []VerificationCommand{
		{Kind: VerificationRegisterObligation, Obligation: &f.obligation},
		{Kind: VerificationStartAttempt, Key: "start-1", Coverage: &f.coverage, Attempt: &VerificationAttempt{Subject: f.subject}},
		{Kind: VerificationSeal, Submission: &VerificationSubmission{Outcome: "succeeded", Coverage: f.coverage}},
	} {
		cmd.Access, cmd.ContextID = f.access, f.contextID
		_, err := f.backend.ApplyVerification(f.ctx, cmd)
		assertCitationUnresolvedRefusal(t, err)
		if len(f.backend.verificationRows) != before {
			t.Fatalf("%s wrote rows after refusing the heading", cmd.Kind)
		}
	}
}
