package core

import (
	"errors"
	"fmt"
)

// AppRepositoryAccessStep is the one step that repairs a workspace GitHub App
// which cannot reach a repository.
const AppRepositoryAccessStep = "Connect the GitHub App in workspace settings."

// AppRepositoryAccessError states that a workspace's GitHub App gave no access
// to one repository. It holds only configured names and never a cause, so a
// surface that hides forge errors can still show its text.
type AppRepositoryAccessError struct {
	Workspace  string
	Repository string
}

func (e *AppRepositoryAccessError) Error() string {
	return fmt.Sprintf("workspace %s GitHub App is missing, revoked, suspended, or lacks access to repository %s; connect the GitHub App in workspace settings", e.Workspace, e.Repository)
}

// AppRepositoryAccessText returns the fixed text of a missing App access in
// err's chain. It reports false for every other error, a refusal by a GitHub
// endpoint included, so no caller shows provider text by mistake.
func AppRepositoryAccessText(err error) (string, bool) {
	var access *AppRepositoryAccessError
	if !errors.As(err, &access) {
		return "", false
	}
	return access.Error(), true
}

// AppRepositoryAccessSentence is AppRepositoryAccessText with a full stop, for
// a refusal, where the sentence about what did not change follows it.
func AppRepositoryAccessSentence(err error) (string, bool) {
	text, ok := AppRepositoryAccessText(err)
	if !ok {
		return "", false
	}
	return text + ".", true
}
