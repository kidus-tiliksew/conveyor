package core

import (
	_ "embed"
	"slices"
)

// lifecycleSource is the text of the transition tables and of the errors they
// return. The history audit stores those error texts in its records, so a
// change of wording alone must be seen as a change of the audit's rules.
//
//go:embed lifecycle.go
var lifecycleSource []byte

// LifecycleSource returns a copy of the transition source this binary was
// built from. The daemon has no checkout to read it from.
func LifecycleSource() []byte { return slices.Clone(lifecycleSource) }
