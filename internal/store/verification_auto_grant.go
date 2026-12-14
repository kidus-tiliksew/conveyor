package store

import (
	"fmt"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// verificationAutomaticGrants builds the grants that prepare_verification
// writes for the kit subjects the workspace's verification_auto_grant setting
// covers. Every subject must be a kit subject the same command selected, so a
// caller cannot mint authority over an ordinary obligation or an unselected
// kit. The grant's ID derives from the subject, so a subject is granted once.
func verificationAutomaticGrants(vc VerificationContext, subjects []core.VerificationSubject, rows []VerificationRow, now time.Time) ([]VerificationPermissionGrant, error) {
	var out []VerificationPermissionGrant
	seen := map[string]bool{}
	for _, subject := range subjects {
		if subject.Kind != "kit" {
			return nil, fmt.Errorf("%w: an automatic grant covers kit subjects only", ErrVerificationInvalid)
		}
		key := verificationSubjectKey(subject)
		if seen[key] {
			continue
		}
		seen[key] = true
		contract, err := verificationContract(rows, vc.ID, subject)
		if err != nil {
			return nil, fmt.Errorf("%w: an automatic grant names a subject the command did not select", ErrVerificationInvalid)
		}
		hash := verificationHash(verificationJSON(subject))
		out = append(out, VerificationPermissionGrant{
			ID:                 vc.ID + ":auto-" + hash,
			Key:                "auto-" + hash,
			ContextID:          vc.ID,
			WorkspaceID:        vc.WorkspaceID,
			TaskID:             vc.TaskID,
			WorkOrderID:        vc.WorkOrderID,
			WorkOrderAttemptID: vc.WorkOrderAttemptID,
			Actor:              VerificationAutoGrantActor,
			ContractDigest:     verificationHash(verificationJSON(contract)),
			Subject:            subject,
			Revisions:          vc.Revisions,
			CreatedAt:          now,
			Source:             VerificationGrantSourceAutomatic,
			CoversContract:     true,
		})
	}
	return out, nil
}

// verificationAutomaticGrantEvent is the task event of one automatic grant,
// recorded under the workspace-config system actor.
func verificationAutomaticGrantEvent(taskID string, g VerificationPermissionGrant) core.Event {
	return core.Event{
		TaskID:    taskID,
		Kind:      "verification." + VerificationGrantPermissions,
		ActorID:   VerificationAutoGrantActor,
		ActorRole: core.ActorSystem,
		At:        g.CreatedAt,
		Payload:   verificationJSON(map[string]any{"id": g.ID, "context_id": g.ContextID, "subject": g.Subject, "source": g.Source}),
	}
}

// verificationSubjectsAwaitingGrant lists the context's selected kit subjects
// and registered ordinary obligations that hold no unrevoked grant, in
// selection then obligation order.
func verificationSubjectsAwaitingGrant(s VerificationSnapshot, contextID string) []core.VerificationSubject {
	revoked := map[string]bool{}
	for _, r := range s.PermissionRevocations {
		revoked[r.GrantID] = true
	}
	granted := map[string]bool{}
	for _, g := range s.PermissionGrants {
		if g.ContextID == contextID && !revoked[g.ID] {
			granted[verificationSubjectKey(g.Subject)] = true
		}
	}
	waiting := []core.VerificationSubject{}
	add := func(subject core.VerificationSubject) {
		if !granted[verificationSubjectKey(subject)] {
			waiting = append(waiting, subject)
		}
	}
	for _, sel := range s.Selections {
		if sel.ContextID != contextID {
			continue
		}
		for _, subject := range sel.Subjects {
			add(subject.Subject)
		}
	}
	for _, o := range s.Obligations {
		if o.ContextID == contextID {
			add(core.VerificationSubject{Kind: "ordinary", ObligationID: o.ID, ContractDigest: o.Digest})
		}
	}
	return waiting
}
