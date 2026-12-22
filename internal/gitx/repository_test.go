package gitx

import (
	"path/filepath"
	"strings"
	"testing"
)

// Checkout, done, and submit compare identities, so two spellings of one
// repository must agree and two repositories must not (component-git-delivery).
func TestB96Identity(t *testing.T) {
	const want = "github.com/owner/repo"
	identity := func(t *testing.T, raw string) string {
		t.Helper()
		got, err := NormalizeRepositoryIdentity(raw)
		if err != nil {
			t.Errorf("normalize %q: %v", raw, err)
		}
		return got
	}

	t.Run("http", func(t *testing.T) {
		plain, secure := identity(t, "http://github.com/owner/repo"), identity(t, "https://github.com/owner/repo.git")
		if plain != want || secure != want {
			t.Errorf("HTTP identity differs: http = %q, https = %q, want %q", plain, secure, want)
		}
	})
	t.Run("https", func(t *testing.T) {
		if port, plain := identity(t, "https://github.com:443/owner/repo"), identity(t, "https://github.com/owner/repo"); port != plain || port != want {
			t.Errorf("HTTPS 443 changed identity: %q, without a port %q, want %q", port, plain, want)
		}
	})
	t.Run("ssh", func(t *testing.T) {
		if port, plain := identity(t, "ssh://git@github.com:22/owner/repo"), identity(t, "ssh://git@github.com/owner/repo"); port != plain || port != want {
			t.Errorf("SSH 22 changed identity: %q, without a port %q, want %q", port, plain, want)
		}
	})
	t.Run("custom", func(t *testing.T) {
		for raw, custom := range map[string]string{
			"https://github.com:8443/owner/repo":   "github.com:8443/owner/repo",
			"ssh://git@github.com:2222/owner/repo": "github.com:2222/owner/repo",
		} {
			if got := identity(t, raw); got != custom || got == want {
				t.Errorf("nondefault port lost: normalize %q = %q, want %q", raw, got, custom)
			}
		}
	})
	t.Run("local", func(t *testing.T) {
		directory, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		t.Chdir(directory)
		if got, want := identity(t, "./repo"), "file:"+filepath.Join(directory, "repo"); got != want {
			t.Errorf("wrong absolute file identity: %q, want %q", got, want)
		}
	})
	t.Run("ftp", func(t *testing.T) {
		got, err := NormalizeRepositoryIdentity("ftp://github.com/owner/repo")
		if err == nil {
			t.Fatalf("unsupported FTP accepted as %q", got)
		}
		if got != "" || !strings.Contains(err.Error(), `unsupported scheme "ftp"`) {
			t.Errorf("FTP refusal = %q, %v", got, err)
		}
	})
}
