package core

import (
	"bytes"
	"strings"
	"testing"
)

// Each planning file type has its byte check and size limit, and the stored
// type is the bare media type.
func TestValidatePlanningArtifact(t *testing.T) {
	for _, tc := range []struct {
		name, declared string
		content        []byte
		want, refusal  string
	}{
		{"json with charset", "application/json; charset=utf-8", []byte(`{"cases":[]}`), "application/json", ""},
		{"html", "TEXT/HTML", []byte("<p>mockup</p>"), "text/html", ""},
		{"markdown", "text/markdown", []byte("# Note"), "text/markdown", ""},
		{"plain", "text/plain; charset=utf-8", []byte("note"), "text/plain", ""},
		{"png", "image/png", []byte("png bytes were decoded before"), "image/png", ""},
		{"invalid json", "application/json", []byte("{nope"), "", "valid JSON"},
		{"non utf-8 html", "text/html", []byte{0xff, 0xfe, 0x00}, "", "UTF-8"},
		{"empty", "text/markdown", nil, "", "empty"},
		{"gif", "image/gif", []byte("GIF89a"), "", "not accepted"},
		{"pdf", "application/pdf", []byte("%PDF"), "", "not accepted"},
		{"bad type", "text/", []byte("x"), "", "invalid"},
		{"json over limit", "application/json", append(append([]byte(`"`), bytes.Repeat([]byte("a"), int(MaxPlanningJSONBytes))...), '"'), "", "byte limit"},
		{"html over limit", "text/html", bytes.Repeat([]byte("a"), int(MaxPlanningHTMLBytes)+1), "", "byte limit"},
	} {
		got, err := ValidatePlanningArtifact(tc.declared, tc.content)
		if tc.refusal != "" {
			if err == nil || !strings.Contains(err.Error(), tc.refusal) {
				t.Fatalf("%s: err = %v, want %q", tc.name, err, tc.refusal)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Fatalf("%s: got %q, %v; want %q", tc.name, got, err, tc.want)
		}
	}
}

// A planning file has exactly one owner, a task or a crate, and only a
// planning file attaches to a crate.
func TestPlanningArtifactAttachmentTarget(t *testing.T) {
	for _, tc := range []struct {
		name     string
		artifact Artifact
		refusal  string
	}{
		{"task", Artifact{Role: ArtifactRolePlanningContext, TaskID: "t"}, ""},
		{"crate", Artifact{Role: ArtifactRolePlanningContext, CrateID: "c"}, ""},
		{"no owner", Artifact{Role: ArtifactRolePlanningContext}, "one task or one crate"},
		{"requirement", Artifact{Role: ArtifactRolePlanningContext, RequirementID: "r"}, "one task or one crate"},
		{"two owners", Artifact{Role: ArtifactRolePlanningContext, TaskID: "t", CrateID: "c"}, "not 2 of them"},
		{"crate context", Artifact{Role: ArtifactRoleTaskContext, CrateID: "c"}, "only a planning file"},
	} {
		err := tc.artifact.ValidateAttachmentTarget()
		if tc.refusal == "" && err != nil || tc.refusal != "" && (err == nil || !strings.Contains(err.Error(), tc.refusal)) {
			t.Fatalf("%s: err = %v, want %q", tc.name, err, tc.refusal)
		}
	}
	if !ArtifactRolePlanningContext.Valid() || ArtifactRolePlanningContext.ModelInputEligible() {
		t.Fatal("a planning file role must be valid and never model input")
	}
}
