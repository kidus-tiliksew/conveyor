package store

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// A grant row stored before grants carried a source was an operator grant.
func TestVerificationDecodeGrantReadsLegacyRowAsOperator(t *testing.T) {
	legacy := VerificationRow{Table: "verification_permission_grants", ID: "ctx:legacy", Body: json.RawMessage(`{"ID":"ctx:legacy","Actor":"user:operator","Actions":[]}`)}
	got := verificationDecodeGrant(legacy)
	if got.Source != VerificationGrantSourceOperator || got.CoversContract {
		t.Fatalf("legacy grant = %+v", got)
	}
	automatic := verificationRow("verification_permission_grants", "ctx:auto", "task", "ctx", "", "ctx:auto", "granted", VerificationPermissionGrant{ID: "ctx:auto", Source: VerificationGrantSourceAutomatic, CoversContract: true})
	if got = verificationDecodeGrant(automatic); got.Source != VerificationGrantSourceAutomatic || !got.CoversContract {
		t.Fatalf("automatic grant = %+v", got)
	}
}

func TestVerificationSubjectsAwaitingGrantTracksRevocation(t *testing.T) {
	granted := core.VerificationSubject{Kind: "kit", KitID: "a", ContentDigest: "d", ExerciseID: "x"}
	waiting := core.VerificationSubject{Kind: "kit", KitID: "b", ContentDigest: "d", ExerciseID: "x"}
	snapshot := VerificationSnapshot{
		Selections:  []VerificationSelection{{ContextID: "ctx", Subjects: []VerificationSubjectContract{{Subject: granted}, {Subject: waiting}}}},
		Obligations: []VerificationObligation{{ID: "ordinary", ContextID: "ctx", Digest: "od"}},
		PermissionGrants: []VerificationPermissionGrant{
			{ID: "ctx:g", ContextID: "ctx", Subject: granted},
			{ID: "other:g", ContextID: "other", Subject: waiting},
		},
	}
	ordinary := core.VerificationSubject{Kind: "ordinary", ObligationID: "ordinary", ContractDigest: "od"}
	if got := verificationSubjectsAwaitingGrant(snapshot, "ctx"); !reflect.DeepEqual(got, []core.VerificationSubject{waiting, ordinary}) {
		t.Fatalf("awaiting = %+v", got)
	}
	snapshot.PermissionRevocations = []VerificationPermissionRevocation{{ID: "ctx:r", GrantID: "ctx:g", ContextID: "ctx"}}
	if got := verificationSubjectsAwaitingGrant(snapshot, "ctx"); !reflect.DeepEqual(got, []core.VerificationSubject{granted, waiting, ordinary}) {
		t.Fatalf("awaiting after revocation = %+v", got)
	}
}
