package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/spf13/cobra"
)

// isolateConveyorEnv clears the client CONVEYOR_* variables an operator's
// shell may export, so tests resolve server, credential, workspace and
// execution config only from what they set themselves (task 261013-d7a93f).
// t.Setenv restores the inherited values on cleanup; helper subprocesses that
// need a value still receive it from the explicit env the test builds.
func isolateConveyorEnv(t *testing.T) {
	t.Helper()
	for _, name := range []string{"CONVEYOR_CONFIG", "CONVEYOR_WORKSPACE", "CONVEYOR_ADDR", "CONVEYOR_API_TOKEN"} {
		t.Setenv(name, "")
	}
}

func isolateLocalAuthTest(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	previousConfigDir := userConfigDir
	previousReader := readLoginToken
	previousServer, previousWorkspace := serverFlag, workspaceFlag
	previousServerExplicit, previousWorkspaceExplicit := serverFlagExplicit, workspaceFlagExplicit
	userConfigDir = func() (string, error) { return root, nil }
	serverFlag, workspaceFlag = "", ""
	serverFlagExplicit, workspaceFlagExplicit = false, false
	isolateConveyorEnv(t)
	t.Cleanup(func() {
		userConfigDir = previousConfigDir
		readLoginToken = previousReader
		serverFlag, workspaceFlag = previousServer, previousWorkspace
		serverFlagExplicit, workspaceFlagExplicit = previousServerExplicit, previousWorkspaceExplicit
	})
	return root
}

func TestAuthLoginVerifiesStoresSecurelyAndSupportsMultipleServers(t *testing.T) {
	root := isolateLocalAuthTest(t)
	newIdentityServer := func(token, email string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/me" || r.Header.Get("Authorization") != "Bearer "+token {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(core.CallerIdentity{ID: "usr-1", Email: email, DisplayName: "Owner"})
		}))
	}
	first := newIdentityServer("cv_pat_pat_abcdefghijklmnop_first", "one@example.test")
	defer first.Close()
	second := newIdentityServer("cv_pat_pat_qrstuvwxyzABCDEF_second", "two@example.test")
	defer second.Close()

	login := func(server, token string) string {
		t.Helper()
		t.Setenv("CONVEYOR_ADDR", server+"/")
		readLoginToken = func(*cobra.Command) (string, error) { return token, nil }
		var output bytes.Buffer
		command := authCmd()
		command.SetArgs([]string{"login"})
		command.SetOut(&output)
		if err := command.Execute(); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(output.String(), token) {
			t.Fatal("login output disclosed the credential")
		}
		return output.String()
	}
	if output := login(first.URL, "cv_pat_pat_abcdefghijklmnop_first"); !strings.Contains(output, "one@example.test") {
		t.Fatalf("login output = %q", output)
	}
	login(second.URL, "cv_pat_pat_qrstuvwxyzABCDEF_second")

	config, err := loadLocalAuthConfig()
	if err != nil {
		t.Fatal(err)
	}
	if len(config.Servers) != 2 || config.Servers[first.URL].Token == "" || config.Servers[second.URL].Token == "" {
		t.Fatalf("stored servers = %#v", config.Servers)
	}
	path := filepath.Join(root, "conveyor", "credentials.json")
	fileInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	dirInfo, err := os.Stat(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	if fileInfo.Mode().Perm() != 0o600 || dirInfo.Mode().Perm() != 0o700 {
		t.Fatalf("permissions file=%o dir=%o", fileInfo.Mode().Perm(), dirInfo.Mode().Perm())
	}
}

func TestAuthLoginFailureStoresNothingAndNonTTYIsActionable(t *testing.T) {
	isolateLocalAuthTest(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "attempted-secret", http.StatusUnauthorized)
	}))
	defer server.Close()
	t.Setenv("CONVEYOR_ADDR", server.URL)
	readLoginToken = func(*cobra.Command) (string, error) { return "attempted-secret", nil }
	command := authCmd()
	command.SetArgs([]string{"login"})
	err := command.Execute()
	if err == nil || strings.Contains(err.Error(), "attempted-secret") {
		t.Fatalf("login error = %v", err)
	}
	config, loadErr := loadLocalAuthConfig()
	if loadErr != nil || len(config.Servers) != 0 {
		t.Fatalf("failed login stored state: %#v err=%v", config.Servers, loadErr)
	}

	readLoginToken = readTerminalLoginToken
	command = authCmd()
	command.SetArgs([]string{"login"})
	command.SetIn(strings.NewReader("not-a-terminal"))
	err = command.Execute()
	if err == nil || !strings.Contains(err.Error(), "interactive terminal") {
		t.Fatalf("non-TTY error = %v", err)
	}
}

func TestAuthStatusTokenAndLogoutRevoke(t *testing.T) {
	isolateLocalAuthTest(t)
	const value = "cv_pat_pat_abcdefghijklmnop_secret"
	var revoked bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+value {
			t.Fatalf("authorization = %q", r.Header.Get("Authorization"))
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/me":
			_ = json.NewEncoder(w).Encode(core.CallerIdentity{Email: "owner@example.test", DisplayName: "Owner"})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/tokens":
			_ = json.NewEncoder(w).Encode([]core.PersonalAccessToken{{ID: "pat_abcdefghijklmnop", Label: "laptop"}})
		case r.Method == http.MethodDelete && r.URL.Path == "/v1/tokens/pat_abcdefghijklmnop":
			revoked = true
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Fatalf("request = %s %s", r.Method, r.URL.Path)
		}
	}))
	defer server.Close()
	t.Setenv("CONVEYOR_ADDR", server.URL)
	if err := updateLocalServerConfig(server.URL, func(entry *localServerConfig) { entry.Token = value; entry.Workspace = "demo" }); err != nil {
		t.Fatal(err)
	}

	var status bytes.Buffer
	command := authCmd()
	command.SetArgs([]string{"status"})
	command.SetOut(&status)
	if err := command.Execute(); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(status.String(), value) || !strings.Contains(status.String(), "laptop") || !strings.Contains(status.String(), "owner@example.test") {
		t.Fatalf("status output = %q", status.String())
	}

	var tokenOutput bytes.Buffer
	command = authCmd()
	command.SetArgs([]string{"token"})
	command.SetOut(&tokenOutput)
	if err := command.Execute(); err != nil || tokenOutput.String() != value+"\n" {
		t.Fatalf("token output=%q err=%v", tokenOutput.String(), err)
	}

	command = authCmd()
	command.SetArgs([]string{"logout", "--revoke"})
	if err := command.Execute(); err != nil {
		t.Fatal(err)
	}
	if !revoked {
		t.Fatal("logout did not revoke the matching server token")
	}
	config, err := loadLocalAuthConfig()
	if err != nil || config.Servers[server.URL].Token != "" || config.Servers[server.URL].Workspace != "demo" {
		t.Fatalf("logout state = %#v err=%v", config.Servers, err)
	}
}

func TestAuthLogoutRemovesLocallyWhenServerIsUnavailable(t *testing.T) {
	isolateLocalAuthTest(t)
	server := "http://127.0.0.1:1"
	t.Setenv("CONVEYOR_ADDR", server)
	if err := updateLocalServerConfig(server, func(entry *localServerConfig) { entry.Token = "cv_pat_pat_abcdefghijklmnop_secret" }); err != nil {
		t.Fatal(err)
	}
	var warnings bytes.Buffer
	command := authCmd()
	command.SetArgs([]string{"logout", "--revoke"})
	command.SetErr(&warnings)
	if err := command.Execute(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(warnings.String(), "warning") {
		t.Fatalf("warnings = %q", warnings.String())
	}
	config, err := loadLocalAuthConfig()
	if err != nil || len(config.Servers) != 0 {
		t.Fatalf("local credential survived logout: %#v err=%v", config.Servers, err)
	}
}

func TestClientResolutionPrecedenceAndSingletonFallback(t *testing.T) {
	isolateLocalAuthTest(t)
	server := "https://factory.example.test/base"
	t.Setenv("CONVEYOR_ADDR", server)
	if err := updateLocalServerConfig(server, func(entry *localServerConfig) {
		entry.Token = "stored-token"
		entry.Workspace = "stored-workspace"
	}); err != nil {
		t.Fatal(err)
	}

	c := newClient()
	if c.token != "stored-token" || c.workspace != "stored-workspace" || c.resolved.Token.Source != "stored file" {
		t.Fatalf("stored resolution = %+v", c)
	}
	t.Setenv("CONVEYOR_API_TOKEN", "environment-token")
	t.Setenv("CONVEYOR_WORKSPACE", "environment-workspace")
	c = newClient()
	if c.token != "environment-token" || c.workspace != "environment-workspace" || c.resolved.Token.Source != "environment CONVEYOR_API_TOKEN" {
		t.Fatalf("environment resolution = %+v", c)
	}
	workspaceFlag, workspaceFlagExplicit = "flag-workspace", true
	c = newClient()
	if c.workspace != "flag-workspace" || c.resolved.Workspace.Source != "flag" {
		t.Fatalf("flag resolution = %+v", c)
	}

	workspaceFlag, workspaceFlagExplicit = "", false
	t.Setenv("CONVEYOR_ADDR", "https://empty.example.test")
	t.Setenv("CONVEYOR_API_TOKEN", "")
	t.Setenv("CONVEYOR_WORKSPACE", "")
	c = newClient()
	if c.workspace != "" || c.resolved.Workspace.Source != "singleton fallback" {
		t.Fatalf("singleton resolution = %+v", c)
	}
}

func TestClientTokenResolutionBindsEnvironmentTokenToEnvironmentServer(t *testing.T) {
	isolateLocalAuthTest(t)
	envServer := "https://env.example.test"
	other := "https://other.example.test"
	t.Setenv("CONVEYOR_ADDR", envServer)
	for server, token := range map[string]string{envServer: "stored-env-token", other: "tok-b"} {
		if err := updateLocalServerConfig(server, func(entry *localServerConfig) { entry.Token = token }); err != nil {
			t.Fatal(err)
		}
	}

	// The environment token is eligible for its own environment server and
	// wins over the stored credential (req-cli-authentication AC-1.4).
	t.Setenv("CONVEYOR_API_TOKEN", "environment-token")
	c := newClient()
	if c.token != "environment-token" || c.base != envServer || c.resolved.Token.Source != "environment CONVEYOR_API_TOKEN" || !c.resolved.StoredCredential {
		t.Fatalf("matching environment server = %+v", c)
	}

	// An explicit server equal to the environment server still uses the
	// environment token.
	serverFlag, serverFlagExplicit = envServer+"/", true
	c = newClient()
	if c.token != "environment-token" || c.base != envServer || c.resolved.Token.Source != "environment CONVEYOR_API_TOKEN" {
		t.Fatalf("explicit matching server = %+v", c)
	}

	// A different explicit server ignores the environment token and falls back
	// to that server's stored credential, with a redacted explanatory source.
	serverFlag, serverFlagExplicit = other, true
	c = newClient()
	if c.token != "tok-b" || c.base != other || !c.resolved.StoredCredential {
		t.Fatalf("mismatched explicit server with stored credential = %+v", c)
	}
	if c.resolved.Token.Source != "stored file (environment CONVEYOR_API_TOKEN ignored for https://env.example.test)" {
		t.Fatalf("mismatched source = %q", c.resolved.Token.Source)
	}

	// Without a stored credential the environment token is still ignored and
	// the source explains the skipped token without exposing any value.
	if err := updateLocalServerConfig(other, func(entry *localServerConfig) { entry.Token = "" }); err != nil {
		t.Fatal(err)
	}
	c = newClient()
	if c.token != "" || c.resolved.StoredCredential || c.resolved.Token.Source != "environment CONVEYOR_API_TOKEN ignored for https://env.example.test" {
		t.Fatalf("mismatched explicit server without stored credential = %+v", c)
	}

	// Localhost automation: with CONVEYOR_ADDR unset the environment token
	// still applies to the default localhost server.
	serverFlag, serverFlagExplicit = "", false
	t.Setenv("CONVEYOR_ADDR", "")
	c = newClient()
	if c.token != "environment-token" || c.base != "http://localhost:8080" || c.resolved.Token.Source != "environment CONVEYOR_API_TOKEN" {
		t.Fatalf("localhost automation = %+v", c)
	}
}

func TestClientResolutionToleratesMalformedEnvironmentServerWithExplicitServer(t *testing.T) {
	isolateLocalAuthTest(t)
	malformed := "not-a-url"
	explicit := "https://review.invalid"
	t.Setenv("CONVEYOR_ADDR", malformed)
	t.Setenv("CONVEYOR_API_TOKEN", "environment-secret-token")
	if err := updateLocalServerConfig(explicit, func(entry *localServerConfig) { entry.Token = "stored-secret-token" }); err != nil {
		t.Fatal(err)
	}

	// A valid explicit --server overrides a malformed environment server
	// without failing resolution (req-cli-authentication AC-1.4, AC-3.2).
	serverFlag, serverFlagExplicit = explicit, true
	c := newClient()
	if c.base != explicit || c.token != "stored-secret-token" || !c.resolved.StoredCredential {
		t.Fatalf("malformed environment server resolution = %+v", c)
	}
	if c.resolved.Token.Source != "stored file (environment CONVEYOR_API_TOKEN ignored because environment CONVEYOR_ADDR is invalid)" {
		t.Fatalf("ignored source = %q", c.resolved.Token.Source)
	}

	// Without a stored credential the environment token stays ignored and the
	// source explains the skipped token without echoing the malformed value.
	if err := updateLocalServerConfig(explicit, func(entry *localServerConfig) { entry.Token = "" }); err != nil {
		t.Fatal(err)
	}
	c = newClient()
	if c.token != "" || c.resolved.StoredCredential ||
		c.resolved.Token.Source != "environment CONVEYOR_API_TOKEN ignored because environment CONVEYOR_ADDR is invalid" {
		t.Fatalf("malformed environment server without stored credential = %+v", c)
	}

	// The command path reaches the actionable credential error instead of a
	// server resolution failure.
	var stderr bytes.Buffer
	command := authCmd()
	command.SetArgs([]string{"status"})
	command.SetErr(&stderr)
	err := command.Execute()
	combined := stderr.String() + errMessage(err)
	if err == nil || !strings.Contains(combined, "no credential is configured for "+explicit) ||
		!strings.Contains(combined, "conveyor auth login") ||
		strings.Contains(combined, "resolve server") || strings.Contains(combined, malformed) {
		t.Fatalf("status error = %v stderr = %q", err, stderr.String())
	}

	// Without an explicit server the malformed environment server is the
	// resolved server and still fails closed.
	serverFlag, serverFlagExplicit = "", false
	if _, err := resolveClientConfig(); err == nil || !strings.Contains(err.Error(), "resolve server") {
		t.Fatalf("environment-only error = %v", err)
	}
}

func errMessage(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func TestAuthStatusReportsTokenSourceWithoutRevealingValues(t *testing.T) {
	isolateLocalAuthTest(t)
	mismatched := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer stored-secret-token" {
			t.Fatalf("authorization = %q", r.Header.Get("Authorization"))
		}
		_ = json.NewEncoder(w).Encode(core.CallerIdentity{Email: "other@example.test", DisplayName: "Other"})
	}))
	defer mismatched.Close()
	t.Setenv("CONVEYOR_ADDR", "https://env.example.test")
	t.Setenv("CONVEYOR_API_TOKEN", "environment-secret-token")
	if err := updateLocalServerConfig(mismatched.URL, func(entry *localServerConfig) { entry.Token = "stored-secret-token" }); err != nil {
		t.Fatal(err)
	}
	serverFlag, serverFlagExplicit = mismatched.URL, true

	var status, stderr bytes.Buffer
	command := authCmd()
	command.SetArgs([]string{"status"})
	command.SetOut(&status)
	command.SetErr(&stderr)
	if err := command.Execute(); err != nil {
		t.Fatal(err)
	}
	output := status.String() + stderr.String()
	if !strings.Contains(output, "Token source") ||
		!strings.Contains(output, "environment CONVEYOR_API_TOKEN ignored for https://env.example.test") {
		t.Fatalf("status output = %q", output)
	}
	for _, secret := range []string{"environment-secret-token", "stored-secret-token"} {
		if strings.Contains(output, secret) {
			t.Fatalf("status output disclosed a token value: %q", output)
		}
	}
}

func TestClient401DiagnosticReportsSourceWithoutTokenValues(t *testing.T) {
	isolateLocalAuthTest(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	}))
	defer server.Close()
	t.Setenv("CONVEYOR_API_TOKEN", "environment-secret-token")
	if err := updateLocalServerConfig(server.URL, func(entry *localServerConfig) { entry.Token = "stored-secret-token" }); err != nil {
		t.Fatal(err)
	}

	t.Setenv("CONVEYOR_ADDR", server.URL)
	c := newClient()
	err := c.do(http.MethodGet, "/v1/me", nil, nil)
	if err == nil || !strings.Contains(err.Error(), "token from environment CONVEYOR_API_TOKEN") ||
		!strings.Contains(err.Error(), "a stored credential exists for "+server.URL) {
		t.Fatalf("401 diagnostic = %v", err)
	}

	serverFlag, serverFlagExplicit = server.URL, true
	t.Setenv("CONVEYOR_ADDR", "https://env.example.test")
	c = newClient()
	err = c.do(http.MethodGet, "/v1/me", nil, nil)
	if err == nil || !strings.Contains(err.Error(),
		"stored file (environment CONVEYOR_API_TOKEN ignored for https://env.example.test)") ||
		!strings.Contains(err.Error(), "a stored credential exists for "+server.URL) {
		t.Fatalf("mismatched 401 diagnostic = %v", err)
	}
	message := err.Error()
	for _, secret := range []string{"environment-secret-token", "stored-secret-token"} {
		if strings.Contains(message, secret) {
			t.Fatalf("401 diagnostic disclosed a token value: %q", message)
		}
	}

	// With no stored credential the 401 diagnostic still reports the
	// stored-credential absence non-secretly.
	unbacked := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	}))
	defer unbacked.Close()
	serverFlag, serverFlagExplicit = "", false
	t.Setenv("CONVEYOR_ADDR", unbacked.URL)
	c = newClient()
	err = c.do(http.MethodGet, "/v1/me", nil, nil)
	if err == nil || !strings.Contains(err.Error(), "token from environment CONVEYOR_API_TOKEN") ||
		!strings.Contains(err.Error(), "no stored credential exists for "+unbacked.URL) ||
		strings.Contains(err.Error(), "environment-secret-token") {
		t.Fatalf("unbacked 401 diagnostic = %v", err)
	}
}

func TestClientPreconditionsNameGenericCredentialAndLoginAct(t *testing.T) {
	isolateLocalAuthTest(t)
	c := &client{base: "http://localhost:8080"}
	_, err := c.createTask("body", "repo", "main")
	if err == nil || !strings.Contains(err.Error(), "a credential is required") ||
		!strings.Contains(err.Error(), "conveyor auth login") || strings.Contains(err.Error(), "CONVEYOR_API_TOKEN") {
		t.Fatalf("precondition error = %v", err)
	}
}

func TestConfigSetWorkspaceAndListSources(t *testing.T) {
	isolateLocalAuthTest(t)
	t.Setenv("CONVEYOR_ADDR", "https://factory.example.test/")
	command := configCmd()
	command.SetArgs([]string{"set", "workspace", "engineering"})
	if err := command.Execute(); err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	command = configCmd()
	command.SetArgs([]string{"list"})
	command.SetOut(&output)
	if err := command.Execute(); err != nil {
		t.Fatal(err)
	}
	executionPath, err := localAuthConfigPath()
	if err != nil {
		t.Fatal(err)
	}
	executionPath = filepath.Join(filepath.Dir(executionPath), localConfigName)
	if !strings.Contains(output.String(), "workspace\tengineering\tstored file") ||
		!strings.Contains(output.String(), "config\t"+executionPath+"\tuser default") || strings.Contains(output.String(), "token") {
		t.Fatalf("config list = %q", output.String())
	}
}

func TestNormalizeServerURLRejectsUnsafeComponents(t *testing.T) {
	for _, input := range []string{"factory.example.test", "ftp://factory.example.test", "https://user@factory.example.test", "https://factory.example.test?q=x", "https://factory.example.test#x"} {
		if _, err := normalizeServerURL(input); err == nil {
			t.Fatalf("normalizeServerURL(%q) succeeded", input)
		}
	}
	if got, err := normalizeServerURL("HTTPS://Factory.Example.Test/base///"); err != nil || got != "https://factory.example.test/base" {
		t.Fatalf("normalized=%q err=%v", got, err)
	}
	for input, want := range map[string]string{
		"https://factory.example.test/mcp":         "https://factory.example.test",
		"https://factory.example.test/base/mcp///": "https://factory.example.test/base",
		"https://factory.example.test/mcp/mcp":     "https://factory.example.test/mcp",
		"https://factory.example.test/base/mcpx":   "https://factory.example.test/base/mcpx",
	} {
		if got, err := normalizeServerURL(input); err != nil || got != want {
			t.Fatalf("normalizeServerURL(%q)=%q, want %q err=%v", input, got, want, err)
		}
	}
}

func TestLocalAuthConfigPathErrorIsPreserved(t *testing.T) {
	isolateLocalAuthTest(t)
	userConfigDir = func() (string, error) { return "", errors.New("unavailable") }
	if _, err := resolveClientConfig(); err == nil || !strings.Contains(err.Error(), "unavailable") {
		t.Fatalf("error = %v", err)
	}
}

const (
	privateLoginToken = "cv_pat_pat_abcdefghijklmnop_private_file_marker"
	privateLoginMark  = "[token hidden]"
	refusedFileMarker = "refused-file-marker"
)

// hidePrivateLogin keeps a leaked marker out of a test's own failure text.
func hidePrivateLogin(text string) string {
	return strings.NewReplacer(privateLoginToken, "(leaked token)", refusedFileMarker, "(leaked content)",
		"old-stored-token", "(leaked stored token)", "other-stored-token", "(leaked stored token)").Replace(text)
}

// privateLoginFixture runs the real command tree against its own server, home
// and files, and counts each step of a sign-in from a file.
type privateLoginFixture struct {
	t      *testing.T
	root   string
	dir    string
	server *httptest.Server

	// respond answers a request in place of the default identity.
	respond func(http.ResponseWriter, *http.Request)
	// listsTokens answers the token list that auth status reads.
	listsTokens bool
	// beforeOpen runs inside the open, after the path checks.
	beforeOpen func(path string)
	// failRead, failSave and failRemove replace one step when set.
	failRead   func(io.Reader) ([]byte, error)
	failSave   func(string, func(*localServerConfig)) error
	failRemove func(string) error

	bearers       []string
	opens         []string
	saves         int
	removes       []string
	terminalReads int
	fileReads     privateLoginCountingReader
	stdin         privateLoginCountingReader
	stdout        bytes.Buffer
	stderr        bytes.Buffer
	logs          bytes.Buffer
}

// privateLoginCountingReader counts read calls and bytes under the limit.
type privateLoginCountingReader struct {
	source io.Reader
	calls  int
	bytes  int
}

func (r *privateLoginCountingReader) Read(buffer []byte) (int, error) {
	r.calls++
	n, err := r.source.Read(buffer)
	r.bytes += n
	return n, err
}

func newPrivateLoginFixture(t *testing.T) *privateLoginFixture {
	t.Helper()
	f := &privateLoginFixture{t: t, root: isolateLocalAuthTest(t), dir: t.TempDir()}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if f.listsTokens && r.URL.Path == "/v1/tokens" {
			_ = json.NewEncoder(w).Encode([]core.PersonalAccessToken{})
			return
		}
		if r.Method != http.MethodGet || r.URL.Path != "/v1/me" {
			t.Errorf("sign-in request = %s %s", r.Method, r.URL.Path)
		}
		f.bearers = append(f.bearers, r.Header.Get("Authorization"))
		if f.respond != nil {
			f.respond(w, r)
			return
		}
		privateLoginIdentity(w, "Owner", "owner@example.test")
	}))
	t.Cleanup(f.server.Close)

	previousOpen, previousRead := openPrivateLoginFile, readPrivateLoginBytes
	previousRemove, previousSave := removePrivateLoginFile, savePrivateLoginEntry
	previousLog := log.Writer()
	t.Cleanup(func() {
		openPrivateLoginFile, readPrivateLoginBytes = previousOpen, previousRead
		removePrivateLoginFile, savePrivateLoginEntry = previousRemove, previousSave
		log.SetOutput(previousLog)
	})
	log.SetOutput(&f.logs)
	openPrivateLoginFile = func(path string, flags int, mode fs.FileMode) (*os.File, error) {
		f.opens = append(f.opens, path)
		// A missing flag would follow a new link or wait on a new pipe, so
		// the spy stops before the real open.
		want := syscall.O_RDONLY | syscall.O_NOFOLLOW | syscall.O_NONBLOCK | syscall.O_CLOEXEC
		if flags != want || mode != 0 {
			t.Errorf("token file open flags = %#x mode = %o, want flags %#x mode 0", flags, mode, want)
			return nil, errors.New("unsafe open flags")
		}
		if f.beforeOpen != nil {
			f.beforeOpen(path)
		}
		return previousOpen(path, flags, mode)
	}
	readPrivateLoginBytes = func(source io.Reader) ([]byte, error) {
		f.fileReads.source = source
		if f.failRead != nil {
			return f.failRead(&f.fileReads)
		}
		return previousRead(&f.fileReads)
	}
	savePrivateLoginEntry = func(server string, update func(*localServerConfig)) error {
		f.saves++
		if f.failSave != nil {
			return f.failSave(server, update)
		}
		return previousSave(server, update)
	}
	removePrivateLoginFile = func(path string) error {
		f.removes = append(f.removes, path)
		if f.failRemove != nil {
			return f.failRemove(path)
		}
		return previousRemove(path)
	}
	readLoginToken = func(cmd *cobra.Command) (string, error) {
		f.terminalReads++
		return privateLoginToken, nil
	}
	f.calibrate()
	return f
}

func privateLoginIdentity(w http.ResponseWriter, name, email string) {
	_ = json.NewEncoder(w).Encode(core.CallerIdentity{ID: "usr-1", DisplayName: name, Email: email})
}

// calibrate proves that each spy sees a real sign-in, so that a later zero
// count means that the step did not run.
func (f *privateLoginFixture) calibrate() {
	f.t.Helper()
	path := f.write("calibration", privateLoginToken)
	if err := f.run("--server", f.server.URL, "--token-file", path); err != nil {
		f.t.Fatalf("calibration sign-in: %s", hidePrivateLogin(err.Error()))
	}
	if len(f.bearers) != 1 || f.bearers[0] != "Bearer "+privateLoginToken {
		f.t.Fatal("calibration sign-in did not send the file's token once")
	}
	if len(f.opens) != 1 || f.opens[0] != path || f.fileReads.bytes != len(privateLoginToken) || f.saves != 1 || len(f.removes) != 1 {
		f.t.Fatalf("calibration counts: opens=%d read bytes=%d saves=%d removes=%d", len(f.opens), f.fileReads.bytes, f.saves, len(f.removes))
	}
	if f.storedToken() != privateLoginToken {
		f.t.Fatal("calibration sign-in stored no token")
	}
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		f.t.Fatalf("calibration sign-in left its token file: %v", err)
	}
	if !strings.Contains(f.stdout.String(), f.loginLine()) {
		f.t.Fatalf("calibration stdout = %q, want %q", hidePrivateLogin(f.stdout.String()), f.loginLine())
	}

	f.reset()
	f.stdin.source = strings.NewReader(f.server.URL + "\n")
	if err := f.run(); err != nil {
		f.t.Fatalf("calibration prompt sign-in: %s", hidePrivateLogin(err.Error()))
	}
	log.Print("calibration log line")
	if f.stdin.calls == 0 || f.terminalReads != 1 || !strings.Contains(f.stderr.String(), "Server URL") ||
		!strings.Contains(f.logs.String(), "calibration log line") || len(f.opens) != 0 {
		f.t.Fatalf("calibration prompt: stdin calls=%d terminal reads=%d opens=%d stderr=%q logs=%q",
			f.stdin.calls, f.terminalReads, len(f.opens), hidePrivateLogin(f.stderr.String()), hidePrivateLogin(f.logs.String()))
	}
	if err := os.RemoveAll(filepath.Join(f.root, "conveyor")); err != nil {
		f.t.Fatal(err)
	}
	f.reset()
}

func (f *privateLoginFixture) reset() {
	f.bearers, f.opens, f.removes = nil, nil, nil
	f.saves, f.terminalReads = 0, 0
	f.fileReads = privateLoginCountingReader{}
	f.stdin = privateLoginCountingReader{source: strings.NewReader("")}
	f.stdout.Reset()
	f.stderr.Reset()
	f.logs.Reset()
}

// run executes auth login on the complete command tree and proves that the
// flag was parsed when it was passed.
func (f *privateLoginFixture) run(args ...string) error {
	f.t.Helper()
	if f.stdin.source == nil {
		f.stdin.source = strings.NewReader("")
	}
	root := newRootCmd()
	root.SetArgs(append([]string{"auth", "login"}, args...))
	root.SetIn(&f.stdin)
	root.SetOut(&f.stdout)
	root.SetErr(&f.stderr)
	err := root.Execute()
	login, _, findErr := root.Find([]string{"auth", "login"})
	if findErr != nil {
		f.t.Fatal(findErr)
	}
	flag := login.Flags().Lookup("token-file")
	if flag == nil {
		f.t.Fatal("auth login registers no --token-file flag")
	}
	for index, arg := range args {
		if arg == "--token-file" && (!flag.Changed || flag.Value.String() != args[index+1]) {
			f.t.Fatalf("--token-file parsed as %q, changed=%t", flag.Value.String(), flag.Changed)
		}
	}
	return err
}

func (f *privateLoginFixture) write(name, content string) string {
	f.t.Helper()
	path := filepath.Join(f.dir, name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		f.t.Fatal(err)
	}
	return path
}

func (f *privateLoginFixture) credentials() string {
	return filepath.Join(f.root, "conveyor", "credentials.json")
}

func (f *privateLoginFixture) loginLine() string {
	return fmt.Sprintf("Logged in to %s as Owner <owner@example.test>\n", f.server.URL)
}

func (f *privateLoginFixture) storedToken() string {
	f.t.Helper()
	config, err := loadLocalAuthConfig()
	if err != nil {
		f.t.Fatal(err)
	}
	return config.Servers[f.server.URL].Token
}

// seed stores an old token and a workspace for this server, and one other
// server, as an earlier sign-in would.
func (f *privateLoginFixture) seed() {
	f.t.Helper()
	for server, entry := range map[string]localServerConfig{
		f.server.URL:                 {Token: "old-stored-token", Workspace: "old-workspace"},
		"https://other.example.test": {Token: "other-stored-token", Workspace: "other-workspace"},
	} {
		if err := updateLocalServerConfig(server, func(current *localServerConfig) { *current = entry }); err != nil {
			f.t.Fatal(err)
		}
	}
}

type privateLoginFileState struct {
	info    fs.FileInfo
	mode    fs.FileMode
	content string
}

func readPrivateLoginState(path string) (privateLoginFileState, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return privateLoginFileState{}, err
	}
	state := privateLoginFileState{info: info, mode: info.Mode()}
	if info.Mode().IsRegular() {
		content, err := os.ReadFile(path)
		if err != nil {
			return privateLoginFileState{}, err
		}
		state.content = string(content)
	}
	return state, nil
}

func privateLoginState(t *testing.T, path string) privateLoginFileState {
	t.Helper()
	state, err := readPrivateLoginState(path)
	if err != nil {
		t.Fatal(err)
	}
	return state
}

func (before privateLoginFileState) unchanged(t *testing.T, path string) {
	t.Helper()
	after := privateLoginState(t, path)
	if !os.SameFile(before.info, after.info) || before.mode != after.mode || before.content != after.content {
		t.Errorf("%s changed: same file=%t mode %v to %v same content=%t", path,
			os.SameFile(before.info, after.info), before.mode, after.mode, before.content == after.content)
	}
}

// secret fails when a marker reached a stream, the log or the error, and never
// prints the text that held it.
func (f *privateLoginFixture) secret(err error, markers ...string) {
	f.t.Helper()
	for _, marker := range append(markers, privateLoginToken) {
		for name, text := range map[string]string{
			"stdout": f.stdout.String(), "stderr": f.stderr.String(), "log": f.logs.String(), "error": errMessage(err),
		} {
			if strings.Contains(text, marker) {
				f.t.Errorf("%s holds the file's secret", name)
			}
		}
	}
}

// refused checks a sign-in that stopped at the file: the exact error, no
// request, nothing stored, nothing removed and no output.
func (f *privateLoginFixture) refused(err error, want string) {
	f.t.Helper()
	if errMessage(err) != want {
		f.t.Errorf("error = %q, want %q", hidePrivateLogin(errMessage(err)), want)
	}
	if len(f.bearers) != 0 || f.saves != 0 || len(f.removes) != 0 || f.terminalReads != 0 || f.stdin.calls != 0 {
		f.t.Errorf("refusal: requests=%d saves=%d removes=%d terminal reads=%d stdin reads=%d, want 0",
			len(f.bearers), f.saves, len(f.removes), f.terminalReads, f.stdin.calls)
	}
	if f.stdout.Len() != 0 || f.stderr.Len() != 0 {
		f.t.Errorf("refusal printed stdout=%d stderr=%d bytes", f.stdout.Len(), f.stderr.Len())
	}
}

func (f *privateLoginFixture) reached(opens int, read bool) {
	f.t.Helper()
	if len(f.opens) != opens || (f.fileReads.calls > 0) != read {
		f.t.Errorf("token file opens=%d reads=%d, want opens=%d read=%t", len(f.opens), f.fileReads.calls, opens, read)
	}
}

func TestPrivateLoginFileServer(t *testing.T) {
	t.Run("missing", func(t *testing.T) {
		for _, name := range []string{"file", "empty"} {
			f := newPrivateLoginFixture(t)
			path := ""
			if name == "file" {
				path = f.write("token", privateLoginToken)
			}
			f.stdin.source = strings.NewReader(f.server.URL + "\n")
			err := f.run("--token-file", path)
			f.refused(err, "set --server or CONVEYOR_ADDR with --token-file")
			f.reached(0, false)
		}
	})
	t.Run("empty path", func(t *testing.T) {
		f := newPrivateLoginFixture(t)
		err := f.run("--server", f.server.URL, "--token-file", "")
		f.refused(err, `token file "": use an absolute path`)
		f.reached(0, false)
	})
	t.Run("explicit wins", func(t *testing.T) {
		f := newPrivateLoginFixture(t)
		environmentRequests := 0
		environment := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			environmentRequests++
			privateLoginIdentity(w, "Owner", "owner@example.test")
		}))
		defer environment.Close()
		t.Setenv("CONVEYOR_ADDR", environment.URL)
		if err := f.run("--server", f.server.URL+"/", "--token-file", f.write("token", privateLoginToken)); err != nil {
			t.Fatal(hidePrivateLogin(err.Error()))
		}
		if environmentRequests != 0 || len(f.bearers) != 1 || f.storedToken() != privateLoginToken {
			t.Fatalf("requests: environment=%d explicit=%d", environmentRequests, len(f.bearers))
		}
	})
	t.Run("environment", func(t *testing.T) {
		f := newPrivateLoginFixture(t)
		t.Setenv("CONVEYOR_ADDR", f.server.URL)
		if err := f.run("--token-file", f.write("token", privateLoginToken)); err != nil {
			t.Fatal(hidePrivateLogin(err.Error()))
		}
		if len(f.bearers) != 1 || f.storedToken() != privateLoginToken || f.stdin.calls != 0 || f.stderr.Len() != 0 {
			t.Fatalf("requests=%d stdin reads=%d stderr=%d bytes", len(f.bearers), f.stdin.calls, f.stderr.Len())
		}
	})
	t.Run("invalid", func(t *testing.T) {
		f := newPrivateLoginFixture(t)
		t.Setenv("CONVEYOR_ADDR", f.server.URL)
		err := f.run("--server", "not-a-url", "--token-file", f.write("token", privateLoginToken))
		f.refused(err, "server must be an absolute http or https URL")
		f.reached(0, false)
	})
	t.Run("terminal fallback", func(t *testing.T) {
		f := newPrivateLoginFixture(t)
		readLoginToken = readTerminalLoginToken
		f.stdin.source = strings.NewReader(privateLoginToken)
		err := f.run("--server", f.server.URL)
		if err == nil || !strings.Contains(err.Error(), "interactive terminal for hidden token input; pipe is not accepted") {
			t.Fatalf("piped sign-in error = %q", hidePrivateLogin(errMessage(err)))
		}
		if len(f.bearers) != 0 || f.saves != 0 || f.stdin.calls != 0 {
			t.Fatalf("piped sign-in: requests=%d saves=%d stdin reads=%d", len(f.bearers), f.saves, f.stdin.calls)
		}
	})
}

func TestPrivateLoginFileRefuse(t *testing.T) {
	type refusal struct {
		name string
		// prepare makes the unsafe file and returns the path to pass and the
		// reason to expect after the path.
		prepare func(*testing.T, *privateLoginFixture) (path, reason string)
		opens   int
		read    bool
	}
	replaceWith := func(make func(path string) error) func(*testing.T, *privateLoginFixture) string {
		return func(t *testing.T, f *privateLoginFixture) string {
			path := f.write("token", refusedFileMarker)
			f.beforeOpen = func(string) {
				if err := os.Rename(path, path+".original"); err != nil {
					t.Error(err)
				}
				if err := make(path); err != nil {
					t.Error(err)
				}
			}
			return path
		}
	}
	tests := []refusal{
		{name: "relative", prepare: func(t *testing.T, f *privateLoginFixture) (string, string) {
			f.write("token", refusedFileMarker)
			t.Chdir(f.dir)
			return "token", "use an absolute path"
		}},
		{name: "credentials", prepare: func(t *testing.T, f *privateLoginFixture) (string, string) {
			return f.credentials(), "this is the credentials file"
		}},
		{name: "credentials spelled another way", prepare: func(t *testing.T, f *privateLoginFixture) (string, string) {
			return f.root + "/conveyor/../conveyor//credentials.json", "this is the credentials file"
		}},
		{name: "missing credentials", prepare: func(t *testing.T, f *privateLoginFixture) (string, string) {
			if err := os.Remove(f.credentials()); err != nil {
				t.Fatal(err)
			}
			return f.root + "/conveyor/./credentials.json", "this is the credentials file"
		}},
		{name: "alias hard link", prepare: func(t *testing.T, f *privateLoginFixture) (string, string) {
			path := filepath.Join(f.dir, "alias")
			if err := os.Link(f.credentials(), path); err != nil {
				t.Fatal(err)
			}
			return path, "this is the credentials file"
		}},
		{name: "alias linked parent", prepare: func(t *testing.T, f *privateLoginFixture) (string, string) {
			parent := filepath.Join(f.dir, "parent")
			if err := os.Symlink(filepath.Dir(f.credentials()), parent); err != nil {
				t.Fatal(err)
			}
			return filepath.Join(parent, "credentials.json"), "this is the credentials file"
		}},
		{name: "no config folder", prepare: func(t *testing.T, f *privateLoginFixture) (string, string) {
			path := f.write("token", refusedFileMarker)
			working := userConfigDir
			userConfigDir = func() (string, error) { return "", errors.New("no home folder") }
			t.Cleanup(func() { userConfigDir = working })
			return path, "cannot locate credentials file: resolve user config directory: no home folder"
		}},
		{name: "unreadable config folder", prepare: func(t *testing.T, f *privateLoginFixture) (string, string) {
			path, blocked := f.write("token", refusedFileMarker), f.write("blocked", "")
			working := userConfigDir
			userConfigDir = func() (string, error) { return blocked, nil }
			t.Cleanup(func() { userConfigDir = working })
			return path, "cannot inspect credentials file: not a directory"
		}},
		{name: "missing", prepare: func(t *testing.T, f *privateLoginFixture) (string, string) {
			return filepath.Join(f.dir, "missing"), "cannot inspect file: no such file or directory"
		}},
		{name: "link", prepare: func(t *testing.T, f *privateLoginFixture) (string, string) {
			path := filepath.Join(f.dir, "link")
			if err := os.Symlink(f.write("token", refusedFileMarker), path); err != nil {
				t.Fatal(err)
			}
			return path, "symbolic link"
		}},
		{name: "type directory", prepare: func(t *testing.T, f *privateLoginFixture) (string, string) {
			path := filepath.Join(f.dir, "folder")
			if err := os.Mkdir(path, 0o700); err != nil {
				t.Fatal(err)
			}
			return path, "not a regular file"
		}},
		{name: "type pipe", prepare: func(t *testing.T, f *privateLoginFixture) (string, string) {
			path := filepath.Join(f.dir, "pipe")
			if err := syscall.Mkfifo(path, 0o600); err != nil {
				t.Fatal(err)
			}
			return path, "not a regular file"
		}},
		{name: "owner", prepare: func(t *testing.T, f *privateLoginFixture) (string, string) {
			path := f.write("token", refusedFileMarker)
			if err := os.Chown(path, os.Geteuid()+1, -1); err != nil {
				t.Skipf("this account cannot give a file to another user: %v", err)
			}
			return path, "another user owns this file"
		}},
		{name: "openSwap link", opens: 1, prepare: func(t *testing.T, f *privateLoginFixture) (string, string) {
			return replaceWith(func(path string) error { return os.Symlink(path+".original", path) })(t, f),
				"cannot open file safely: too many levels of symbolic links"
		}},
		{name: "openSwap pipe", opens: 1, prepare: func(t *testing.T, f *privateLoginFixture) (string, string) {
			return replaceWith(func(path string) error { return syscall.Mkfifo(path, 0o600) })(t, f), "file changed before open"
		}},
		{name: "openSwap missing", opens: 1, prepare: func(t *testing.T, f *privateLoginFixture) (string, string) {
			return replaceWith(func(string) error { return nil })(t, f), "cannot open file safely: no such file or directory"
		}},
		{name: "replaced", opens: 1, prepare: func(t *testing.T, f *privateLoginFixture) (string, string) {
			return replaceWith(func(path string) error {
				return os.WriteFile(path, []byte(refusedFileMarker+"-replacement"), 0o600)
			})(t, f), "file changed before open"
		}},
		{name: "chmod", opens: 1, prepare: func(t *testing.T, f *privateLoginFixture) (string, string) {
			path := f.write("token", refusedFileMarker)
			f.beforeOpen = func(string) {
				if err := os.Chmod(path, 0o640); err != nil {
					t.Error(err)
				}
			}
			return path, "group or other permissions set. Run chmod 600 '" + path + "'"
		}},
		{name: "partial read", opens: 1, read: true, prepare: func(t *testing.T, f *privateLoginFixture) (string, string) {
			path := f.write("token", refusedFileMarker)
			f.failRead = func(source io.Reader) ([]byte, error) {
				partial := make([]byte, 8)
				n, _ := source.Read(partial)
				return partial[:n], &fs.PathError{Op: "read", Path: path, Err: syscall.EIO}
			}
			return path, "cannot read file: input/output error"
		}},
		{name: "large", opens: 1, read: true, prepare: func(t *testing.T, f *privateLoginFixture) (string, string) {
			// The last byte is whitespace, so only the length can refuse it.
			return f.write("token", refusedFileMarker+strings.Repeat("\n", 4097-len(refusedFileMarker))), "file exceeds 4096 bytes"
		}},
		{name: "empty", opens: 1, read: true, prepare: func(t *testing.T, f *privateLoginFixture) (string, string) {
			return f.write("token", ""), "token is empty"
		}},
		{name: "whitespace", opens: 1, read: true, prepare: func(t *testing.T, f *privateLoginFixture) (string, string) {
			return f.write("token", " \n\t \n"), "token is empty"
		}},
	}
	for _, mode := range []fs.FileMode{0o640, 0o620, 0o610, 0o604, 0o602, 0o601} {
		tests = append(tests, refusal{name: fmt.Sprintf("mode %o", mode), prepare: func(t *testing.T, f *privateLoginFixture) (string, string) {
			path := f.write("it's a token", refusedFileMarker)
			if err := os.Chmod(path, mode); err != nil {
				t.Fatal(err)
			}
			return path, "group or other permissions set. Run chmod 600 '" + strings.ReplaceAll(path, "'", `'"'"'`) + "'"
		}})
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			f := newPrivateLoginFixture(t)
			f.seed()
			path, reason := test.prepare(t, f)
			var stored *privateLoginFileState
			if _, err := os.Lstat(f.credentials()); err == nil {
				state := privateLoginState(t, f.credentials())
				stored = &state
			}
			input, inputErr := readPrivateLoginState(path)
			if change := f.beforeOpen; change != nil {
				f.beforeOpen = func(path string) {
					change(path)
					input, inputErr = readPrivateLoginState(path)
				}
			}
			err := f.run("--server", f.server.URL, "--token-file", path)
			f.refused(err, fmt.Sprintf("token file %q: %s", path, reason))
			f.reached(test.opens, test.read)
			if inputErr == nil {
				input.unchanged(t, path)
			} else if _, err := os.Lstat(path); !errors.Is(inputErr, fs.ErrNotExist) || !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("missing token file: before=%v after=%v", inputErr, err)
			}
			f.secret(err, refusedFileMarker, "old-stored-token", "other-stored-token")
			if stored != nil {
				stored.unchanged(t, f.credentials())
			} else if _, err := os.Lstat(f.credentials()); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("refusal created a credentials file: %v", err)
			}
		})
	}
}

// privateLoginInfo overrides the owner, mode or stat data of a real file.
type privateLoginInfo struct {
	fs.FileInfo
	mode fs.FileMode
	sys  any
}

func (i privateLoginInfo) Mode() fs.FileMode { return i.mode }
func (i privateLoginInfo) Sys() any          { return i.sys }

func TestPrivateLoginFileMetadata(t *testing.T) {
	f := newPrivateLoginFixture(t)
	const path = "/private/token"
	real := privateLoginState(t, f.write("token", "x")).info
	owned := func(uid int) *syscall.Stat_t {
		stat := *real.Sys().(*syscall.Stat_t)
		stat.Uid = uint32(uid)
		return &stat
	}
	self := os.Geteuid()
	for _, test := range []struct {
		name string
		info fs.FileInfo
		want string
	}{
		{"own private file", privateLoginInfo{real, 0o600, owned(self)}, ""},
		{"own read-only file", privateLoginInfo{real, 0o400, owned(self)}, ""},
		{"foreign owner", privateLoginInfo{real, 0o600, owned(self + 1)}, "another user owns this file"},
		{"folder", privateLoginInfo{real, fs.ModeDir | 0o700, owned(self)}, "not a regular file"},
		{"pipe", privateLoginInfo{real, fs.ModeNamedPipe | 0o600, owned(self)}, "not a regular file"},
		{"link", privateLoginInfo{real, fs.ModeSymlink | 0o600, owned(self)}, "not a regular file"},
		{"group bit", privateLoginInfo{real, 0o610, owned(self)}, "group or other permissions set. Run chmod 600 '/private/token'"},
		{"other bit", privateLoginInfo{real, 0o602, owned(self)}, "group or other permissions set. Run chmod 600 '/private/token'"},
		{"no stat data", privateLoginInfo{real, 0o600, nil}, "cannot check owner"},
		{"empty stat data", privateLoginInfo{real, 0o600, (*syscall.Stat_t)(nil)}, "cannot check owner"},
	} {
		want := ""
		if test.want != "" {
			want = fmt.Sprintf("token file %q: %s", path, test.want)
		}
		if got := errMessage(privateLoginMetadata(path, test.info)); got != want {
			t.Errorf("%s: error = %q, want %q", test.name, got, want)
		}
	}

	if err := privateLoginDescriptor(path, real, real); err != nil {
		t.Errorf("same file refused: %v", err)
	}
	others := []fs.FileInfo{privateLoginState(t, f.write("other", "x")).info}
	// A file system of its own can repeat an inode number on another device.
	if device, err := os.Stat("/dev/null"); err == nil {
		others = append(others, device)
	}
	for _, other := range others {
		if got := errMessage(privateLoginDescriptor(path, real, other)); got != `token file "/private/token": file changed before open` {
			t.Errorf("different file %s: error = %q", other.Name(), got)
		}
	}
	unsafe := f.write("unsafe", "x")
	if err := os.Chmod(unsafe, 0o604); err != nil {
		t.Fatal(err)
	}
	info := privateLoginState(t, unsafe).info
	if got := errMessage(privateLoginDescriptor(path, info, info)); !strings.Contains(got, "group or other permissions set") {
		t.Errorf("open file with another reader: error = %q", got)
	}

	source := &privateLoginCountingReader{source: strings.NewReader(strings.Repeat("x", 3*4097))}
	content, err := privateLoginLimitedRead(source)
	if err != nil || len(content) != 4097 || source.bytes != 4097 {
		t.Errorf("limited read: length=%d source bytes=%d err=%v, want 4097", len(content), source.bytes, err)
	}
}

func TestPrivateLoginFileSuccess(t *testing.T) {
	t.Run("first use through a linked parent", func(t *testing.T) {
		f := newPrivateLoginFixture(t)
		parent := filepath.Join(t.TempDir(), "linked")
		if err := os.Symlink(f.dir, parent); err != nil {
			t.Fatal(err)
		}
		// The padded file is exactly at the limit.
		padding := 4096 - len(privateLoginToken)
		file := f.write("token", " \t"+privateLoginToken+strings.Repeat("\n", padding-2))
		path := filepath.Join(parent, "token")
		if err := f.run("--server", f.server.URL, "--token-file", path); err != nil {
			t.Fatal(hidePrivateLogin(err.Error()))
		}
		if len(f.bearers) != 1 || f.bearers[0] != "Bearer "+privateLoginToken {
			t.Error("the server did not receive the trimmed token once")
		}
		if want := f.loginLine() + "Removed token file " + path + "\n"; f.stdout.String() != want || f.stderr.Len() != 0 {
			t.Errorf("stdout = %q, want %q, stderr = %q", hidePrivateLogin(f.stdout.String()), want, hidePrivateLogin(f.stderr.String()))
		}
		if _, err := os.Lstat(file); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("token file was left: %v", err)
		}
		if f.storedToken() != privateLoginToken || privateLoginState(t, f.credentials()).mode != 0o600 {
			t.Error("the token was not stored in an owner-only file")
		}
		f.secret(nil)
	})
	t.Run("existing entries", func(t *testing.T) {
		f := newPrivateLoginFixture(t)
		f.seed()
		if err := f.run("--server", f.server.URL, "--token-file", f.write("token", privateLoginToken)); err != nil {
			t.Fatal(hidePrivateLogin(err.Error()))
		}
		config, err := loadLocalAuthConfig()
		want := map[string]localServerConfig{
			f.server.URL:                 {Token: privateLoginToken, Workspace: "old-workspace"},
			"https://other.example.test": {Token: "other-stored-token", Workspace: "other-workspace"},
		}
		if err != nil || !reflect.DeepEqual(config.Servers, want) {
			t.Errorf("sign-in changed another entry or the workspace: err=%v", err)
		}
	})
	t.Run("echoed token", func(t *testing.T) {
		for _, fromFile := range []bool{true, false} {
			f := newPrivateLoginFixture(t)
			f.respond = func(w http.ResponseWriter, _ *http.Request) {
				privateLoginIdentity(w, "Owner "+privateLoginToken, privateLoginToken+"@example.test")
			}
			args := []string{"--server", f.server.URL}
			if fromFile {
				args = append(args, "--token-file", f.write("token", privateLoginToken))
			}
			if err := f.run(args...); err != nil {
				t.Fatal(hidePrivateLogin(err.Error()))
			}
			line := fmt.Sprintf("Logged in to %s as Owner %s <%s@example.test>\n", f.server.URL, privateLoginMark, privateLoginMark)
			if f.storedToken() != privateLoginToken || !strings.HasPrefix(f.stdout.String(), line) {
				t.Errorf("from file=%t: the sign-in line does not mask the token", fromFile)
			}
			f.secret(nil)
		}
	})
}

func TestPrivateLoginFileRejected(t *testing.T) {
	typed := func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(core.RefusalBody{
			Error: "credential_refused", Message: "The credential " + privateLoginToken + " is refused.",
			Unchanged: "Nothing changed for " + privateLoginToken + ".",
			NextStep:  &core.RefusalStep{Actor: core.RefusalOperator, Text: "Mint a new token."},
		})
	}
	for _, test := range []struct {
		name    string
		respond func(http.ResponseWriter, *http.Request)
		want    []string
	}{
		{"ordinary refusal", func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "no access for "+privateLoginToken, http.StatusUnauthorized)
		}, []string{"credential verification failed: 401 Unauthorized"}},
		{"status with text", func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "gone: "+privateLoginToken, http.StatusUseProxy)
		}, []string{"credential verification failed: 305 Use Proxy", "gone: " + privateLoginMark}},
		{"typed refusal", typed, []string{
			"credential verification failed: The credential " + privateLoginMark + " is refused.",
			"Nothing changed for " + privateLoginMark + ".", "Next: ", "Mint a new token.",
		}},
		{"no answer", nil, []string{"credential verification failed: ", "(is conveyord running? set CONVEYOR_ADDR if not on :8080)"}},
	} {
		for _, fromFile := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s from file %t", test.name, fromFile), func(t *testing.T) {
				f := newPrivateLoginFixture(t)
				f.seed()
				requests := 1
				if f.respond = test.respond; test.respond == nil {
					f.server.Close()
					requests = 0
				}
				stored := privateLoginState(t, f.credentials())
				path := f.write("token", privateLoginToken)
				before := privateLoginState(t, path)
				args := []string{"--server", f.server.URL}
				if fromFile {
					args = append(args, "--token-file", path)
				}
				err := f.run(args...)
				for _, want := range test.want {
					if !strings.Contains(errMessage(err), want) {
						t.Errorf("error lacks %q", want)
					}
				}
				if test.name == "ordinary refusal" && errMessage(err) != test.want[0] {
					t.Error("an ordinary refusal must give only its status")
				}
				if len(f.bearers) != requests || f.saves != 0 || len(f.removes) != 0 || f.stdout.Len() != 0 || f.stderr.Len() != 0 {
					t.Errorf("requests=%d want %d, saves=%d removes=%d stdout=%d stderr=%d bytes",
						len(f.bearers), requests, f.saves, len(f.removes), f.stdout.Len(), f.stderr.Len())
				}
				f.secret(err)
				for unwrapped := err; unwrapped != nil; unwrapped = errors.Unwrap(unwrapped) {
					f.secret(unwrapped)
				}
				stored.unchanged(t, f.credentials())
				before.unchanged(t, path)
			})
		}
	}
}

func TestPrivateLoginFileSaveFailure(t *testing.T) {
	for _, test := range []struct {
		name  string
		fail  func(string, func(*localServerConfig)) error
		cause string
	}{
		{"before publication", func(string, func(*localServerConfig)) error {
			return errors.New("write credential update for " + privateLoginToken + ": no space left on device")
		}, "write credential update for " + privateLoginMark + ": no space left on device"},
		{"no config folder", func(server string, update func(*localServerConfig)) error {
			working := userConfigDir
			defer func() { userConfigDir = working }()
			userConfigDir = func() (string, error) { return "", errors.New("no home folder") }
			return updateLocalServerConfig(server, update)
		}, "resolve user config directory: no home folder"},
	} {
		for _, fromFile := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s from file %t", test.name, fromFile), func(t *testing.T) {
				f := newPrivateLoginFixture(t)
				f.seed()
				f.failSave = test.fail
				stored := privateLoginState(t, f.credentials())
				path := f.write("token", privateLoginToken)
				before := privateLoginState(t, path)
				args, want := []string{"--server", f.server.URL}, test.cause
				if fromFile {
					args = append(args, "--token-file", path)
					want = fmt.Sprintf("token file %q: could not save credentials: %s", path, test.cause)
				}
				err := f.run(args...)
				if errMessage(err) != want {
					t.Error("the save error does not name its cause with the token masked")
				}
				if len(f.bearers) != 1 || f.saves != 1 || len(f.removes) != 0 || f.stdout.Len() != 0 || f.stderr.Len() != 0 {
					t.Errorf("requests=%d saves=%d removes=%d stdout=%d stderr=%d bytes",
						len(f.bearers), f.saves, len(f.removes), f.stdout.Len(), f.stderr.Len())
				}
				f.secret(err)
				stored.unchanged(t, f.credentials())
				before.unchanged(t, path)
			})
		}
	}
}

func TestPrivateLoginFileChanged(t *testing.T) {
	for _, test := range []struct {
		name string
		swap func(path string) error
		// left is the file that must stay, relative to the token file's folder.
		left string
	}{
		{"replacement", func(path string) error { return os.WriteFile(path, []byte("replacement"), 0o600) }, "token"},
		{"link to the original", func(path string) error { return os.Symlink(path+".original", path) }, "token"},
		{"missing", func(string) error { return nil }, ""},
		{"unreachable", func(path string) error {
			// A file in place of the folder makes the path impossible to check.
			folder := filepath.Dir(path)
			if err := os.Rename(folder, folder+".moved"); err != nil {
				return err
			}
			return os.WriteFile(folder, nil, 0o600)
		}, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newPrivateLoginFixture(t)
			folder := filepath.Join(f.dir, "folder")
			if err := os.Mkdir(folder, 0o700); err != nil {
				t.Fatal(err)
			}
			path := f.write("folder/token", privateLoginToken)
			swapped := make(chan struct{})
			var left privateLoginFileState
			f.respond = func(w http.ResponseWriter, _ *http.Request) {
				defer close(swapped)
				if err := os.Rename(path, path+".original"); err != nil {
					t.Error(err)
				}
				if err := test.swap(path); err != nil {
					t.Error(err)
				}
				if test.left != "" {
					state, err := readPrivateLoginState(path)
					if err != nil {
						t.Error(err)
					}
					left = state
				}
				privateLoginIdentity(w, "Owner", "owner@example.test")
			}
			err := f.run("--server", f.server.URL, "--token-file", path)
			// The handler closes the channel before it answers.
			select {
			case <-swapped:
			default:
				t.Fatal("the server never swapped the token file")
			}
			if err != nil {
				t.Fatalf("sign-in failed after the file changed: %s", hidePrivateLogin(err.Error()))
			}
			if f.storedToken() != privateLoginToken || len(f.bearers) != 1 || len(f.removes) != 0 {
				t.Errorf("requests=%d removes=%d, want the token stored and no removal", len(f.bearers), len(f.removes))
			}
			want := "warning: cannot confirm the original token file at " + path + ". Check for the original and delete it.\n"
			if f.stdout.String() != f.loginLine() || f.stderr.String() != want {
				t.Errorf("stdout = %q, stderr = %q, want %q", hidePrivateLogin(f.stdout.String()), hidePrivateLogin(f.stderr.String()), want)
			}
			f.secret(nil)
			if test.left != "" {
				left.unchanged(t, path)
			} else if _, err := os.Lstat(path); err == nil {
				t.Error("the path exists again after sign-in")
			}
		})
	}
}

func TestPrivateLoginFileRemoveFailure(t *testing.T) {
	f := newPrivateLoginFixture(t)
	f.seed()
	f.failRemove = func(string) error { return errors.New("remove refused for " + privateLoginToken) }
	path := f.write("token", privateLoginToken)
	before := privateLoginState(t, path)
	if err := f.run("--server", f.server.URL, "--token-file", path); err != nil {
		t.Fatalf("sign-in failed because its file stayed: %s", hidePrivateLogin(err.Error()))
	}
	if !reflect.DeepEqual(f.removes, []string{path}) {
		t.Fatalf("removals = %q, want one of the token file", f.removes)
	}
	before.unchanged(t, path)

	// The stored token must work for the next command.
	loginOut, loginErr := f.stdout.String(), f.stderr.String()
	f.stdout.Reset()
	f.stderr.Reset()
	f.listsTokens = true
	status := newRootCmd()
	status.SetArgs([]string{"--server", f.server.URL, "auth", "status"})
	status.SetOut(&f.stdout)
	status.SetErr(&f.stderr)
	if err := status.Execute(); err != nil {
		t.Fatalf("auth status with the stored token: %s", hidePrivateLogin(err.Error()))
	}
	if !strings.Contains(f.stdout.String(), "owner@example.test") || len(f.bearers) != 2 || f.bearers[1] != "Bearer "+privateLoginToken {
		t.Error("auth status did not use the stored token")
	}
	f.secret(nil)

	if want := "warning: could not remove token file " + path + ". Delete it yourself.\n"; loginErr != want || loginOut != f.loginLine() {
		t.Errorf("stdout = %q, stderr = %q, want %q", hidePrivateLogin(loginOut), hidePrivateLogin(loginErr), want)
	}
	if strings.Contains(loginOut+loginErr, privateLoginToken) {
		t.Error("the cleanup warning holds the token")
	}
}
