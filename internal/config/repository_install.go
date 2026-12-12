package config

// InstallSwitch supplies an explicit repository installation choice.
func InstallSwitch(enabled bool) *bool { return &enabled }

// InstallEnabled reports the write-time opt-in. An omitted or null value
// requests no install task (req-repository-onboarding AC-3.1; DEC-168(1)).
func (r Repo) InstallEnabled() bool { return r.InstallConveyor != nil && *r.InstallConveyor }

// StoredRepositoryDefaults clears every repository's install opt-in in
// place. The opt-in is never persisted or read back, so a legacy stored true
// or false is dropped on every stored decode (component-http-api invariant
// 31).
func StoredRepositoryDefaults(repos []Repo) {
	for i := range repos {
		repos[i].InstallConveyor = nil
	}
}
