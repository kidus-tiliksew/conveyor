package main

import (
	"cmp"
	"context"
	"encoding/xml"
	"errors"
	"flag"
	"html"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func TestLaunchdServiceEscapesOwnershipCommentAndRemainsValidXML(t *testing.T) {
	platform := testDaemonPlatform(t)
	platform.GOOS = "darwin"
	configPath := "/etc/conveyor/config--blue<&.yaml"
	paths, err := resolveDaemonService(platform, configPath)
	if err != nil {
		t.Fatal(err)
	}
	decoder := xml.NewDecoder(strings.NewReader(paths.Definition))
	for {
		if _, err = decoder.Token(); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatalf("rendered launchd plist is invalid XML: %v\n%s", err, paths.Definition)
		}
	}
	if !isOwnedDaemonService(paths.Definition, configPath) {
		t.Fatalf("escaped launchd plist was not recognized as Conveyor-owned: %s", paths.Definition)
	}
	if isOwnedDaemonService(paths.Definition, configPath+"-other") {
		t.Fatal("ownership marker matched an unrelated config path")
	}
	if !strings.Contains(paths.Definition, "EnvironmentVariables") || strings.Contains(paths.Definition, "secret-value") {
		t.Fatalf("launchd environment reference missing or secret leaked: %s", paths.Definition)
	}
}

func testDaemonPlatform(t *testing.T) daemonServicePlatform {
	t.Helper()
	root := t.TempDir()
	return daemonServicePlatform{GOOS: "linux", Home: root, ConfigDir: filepath.Join(root, "config"), StateDir: filepath.Join(root, "state"), Executable: "/opt/conveyor/conveyord", UID: 1000, Run: func(context.Context, string, ...string) (string, error) { return "", nil }}
}

func TestDaemonServiceInstallIsRepeatableAndOwnershipSafe(t *testing.T) {
	platform := testDaemonPlatform(t)
	envFile := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(envFile, []byte("CONVEYOR_API_TOKEN=test\nCONVEYOR_LLM_API_KEY=test\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	paths, err := resolveDaemonServiceWithEnvironment(platform, "/etc/conveyor/conveyor.yaml", envFile)
	if err != nil {
		t.Fatal(err)
	}
	if err = installDaemonService(t.Context(), platform, paths); err != nil {
		t.Fatal(err)
	}
	if err = installDaemonService(t.Context(), platform, paths); err != nil {
		t.Fatalf("repeat install: %v", err)
	}
	data, err := os.ReadFile(paths.Unit)
	if err != nil || !isOwnedDaemonService(string(data), paths.Config) {
		t.Fatalf("definition=%q err=%v", data, err)
	}
	if removed, err := uninstallDaemonService(t.Context(), platform, paths); err != nil || !removed {
		t.Fatalf("removed=%t err=%v", removed, err)
	}
	if removed, err := uninstallDaemonService(t.Context(), platform, paths); err != nil || removed {
		t.Fatalf("repeat removed=%t err=%v", removed, err)
	}

	if err = os.MkdirAll(filepath.Dir(paths.Unit), 0o700); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(paths.Unit, []byte("unrelated service"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err = installDaemonService(t.Context(), platform, paths); err == nil || !strings.Contains(err.Error(), "refusing to overwrite") {
		t.Fatalf("install error=%v", err)
	}
	if _, err = uninstallDaemonService(t.Context(), platform, paths); err == nil || !strings.Contains(err.Error(), "refusing to remove") {
		t.Fatalf("uninstall error=%v", err)
	}
}

func TestDaemonServiceEnvironmentFileAndLinuxDirectives(t *testing.T) {
	platform := testDaemonPlatform(t)
	envFile := filepath.Join(t.TempDir(), "conveyor.env")
	if err := os.WriteFile(envFile, []byte("CONVEYOR_API_TOKEN=secret-value\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	paths, err := resolveDaemonServiceWithEnvironment(platform, "/opt/deploy/conveyor.yaml", envFile)
	if err != nil {
		t.Fatal(err)
	}
	if err = installDaemonService(t.Context(), platform, paths); err == nil || !strings.Contains(err.Error(), "owner-only") {
		t.Fatalf("insecure environment file error=%v", err)
	}
	if _, statErr := os.Stat(paths.Unit); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("unit mutated before environment validation: %v", statErr)
	}
	if err = os.Chmod(envFile, 0o200); err != nil {
		t.Fatal(err)
	}
	if err = installDaemonService(t.Context(), platform, paths); err == nil || !strings.Contains(err.Error(), "readable by its owner") {
		t.Fatalf("unreadable environment file error=%v", err)
	}
	if err = os.Chmod(envFile, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, required := range []string{
		"WorkingDirectory=/opt/deploy\n",
		"EnvironmentFile=" + envFile + "\n",
		"StandardOutput=append:" + paths.Stdout + "\n",
		"StandardError=append:" + paths.Stderr + "\n",
		`ExecStart="/opt/conveyor/conveyord" -config "/opt/deploy/conveyor.yaml"`,
	} {
		if !strings.Contains(paths.Definition, required) {
			t.Fatalf("definition missing %q:\n%s", required, paths.Definition)
		}
	}
	if strings.Contains(paths.Definition, "secret-value") {
		t.Fatal("environment secret leaked into unit")
	}
}

func TestDaemonServiceDefinitionNativeSyntaxWhenAvailable(t *testing.T) {
	var tool string
	var args func(string) []string
	switch runtime.GOOS {
	case "darwin":
		tool = "plutil"
		args = func(path string) []string { return []string{"-lint", path} }
	case "linux":
		tool = "systemd-analyze"
		args = func(path string) []string { return []string{"verify", path} }
	default:
		t.Skip("no supported native user service syntax checker")
	}
	if _, err := exec.LookPath(tool); err != nil {
		t.Skipf("%s is unavailable", tool)
	}
	platform := testDaemonPlatform(t)
	platform.GOOS = runtime.GOOS
	platform.Executable = os.Args[0]
	root := t.TempDir()
	paths, err := resolveDaemonServiceWithEnvironment(platform, filepath.Join(root, "conveyor.yaml"), filepath.Join(root, ".env"))
	if err != nil {
		t.Fatal(err)
	}
	if err = os.MkdirAll(filepath.Dir(paths.Unit), 0o700); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(paths.Unit, []byte(paths.Definition), 0o600); err != nil {
		t.Fatal(err)
	}
	if output, err := exec.Command(tool, args(paths.Unit)...).CombinedOutput(); err != nil {
		t.Fatalf("%s rejected generated definition: %v\n%s", tool, err, output)
	}
}

func TestRunServiceVerbReportsReleaseIdentity(t *testing.T) {
	var output strings.Builder
	handled, err := runServiceVerb(context.Background(), []string{"version"}, &output, &output)
	if err != nil || !handled || !strings.Contains(output.String(), "conveyord ") {
		t.Fatalf("handled=%t output=%q err=%v", handled, output.String(), err)
	}
	handled, err = runServiceVerb(context.Background(), []string{"serve"}, &output, &output)
	if err != nil || handled {
		t.Fatalf("serve handled=%t err=%v", handled, err)
	}
}

// A file conveyor init wrote holds no database URL, so the install output names
// the variable and the file the service reads it from.
func TestDaemonServiceInstalledSummaryNamesDatabaseVariable(t *testing.T) {
	paths := daemonServicePaths{Unit: "/u/conveyord.service", Stdout: "/l/stdout.log", Stderr: "/l/stderr.log", EnvFile: "/opt/deploy/.env"}
	summary := daemonServiceInstalledSummary(paths)
	for _, required := range []string{"installed conveyord service\n", "unit=/u/conveyord.service\n", "env_file=/opt/deploy/.env\n", "CONVEYOR_DATABASE_URL"} {
		if !strings.Contains(summary, required) {
			t.Fatalf("summary lacks %q:\n%s", required, summary)
		}
	}
	flags, _, _ := newDaemonServiceFlagSet("install")
	if usage := flags.Lookup("env-file").Usage; !strings.Contains(usage, "CONVEYOR_DATABASE_URL") || !strings.Contains(usage, ".env beside config") {
		t.Fatalf("--env-file usage = %q", usage)
	}
}

func TestInspectDaemonServiceRejectsUnownedDefinition(t *testing.T) {
	platform := testDaemonPlatform(t)
	paths, _ := resolveDaemonService(platform, "/etc/conveyor/conveyor.yaml")
	if err := os.MkdirAll(filepath.Dir(paths.Unit), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paths.Unit, []byte("not ours"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := inspectDaemonService(t.Context(), platform, paths)
	if err == nil || !strings.Contains(err.Error(), "not owned") {
		t.Fatalf("error=%v", err)
	}
	platform.Run = func(context.Context, string, ...string) (string, error) { return "", errors.New("unused") }
}

// runLinuxInstall runs the real conveyord install verb against a fake systemctl
// and returns the unit it wrote.
func runLinuxInstall(t *testing.T, args ...string) string {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("conveyord install writes a systemd unit only on Linux")
	}
	home := t.TempDir()
	tools := t.TempDir()
	if err := os.WriteFile(filepath.Join(tools, "systemctl"), []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, "state"))
	t.Setenv("PATH", tools+string(os.PathListSeparator)+os.Getenv("PATH"))
	var stdout, stderr strings.Builder
	handled, err := runServiceVerb(t.Context(), append([]string{"install"}, args...), &stdout, &stderr)
	if err != nil || !handled {
		t.Fatalf("install handled=%t err=%v stderr=%s", handled, err, stderr.String())
	}
	unit, err := os.ReadFile(filepath.Join(home, "config", "systemd", "user", "conveyord.service"))
	if err != nil {
		t.Fatal(err)
	}
	return string(unit)
}

// writeOwnerFile creates path and its parents with owner-only permissions.
func writeOwnerFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// unitDirective returns the value of the one line setting name in unit.
func unitDirective(t *testing.T, unit, name string) string {
	t.Helper()
	var values []string
	for _, line := range strings.Split(unit, "\n") {
		if value, ok := strings.CutPrefix(line, name+"="); ok {
			values = append(values, value)
		}
	}
	if len(values) != 1 {
		t.Fatalf("unit sets %s %d times, want once:\n%s", name, len(values), unit)
	}
	return values[0]
}

// systemdEnvironmentWord decodes an Environment= value as systemd does: one
// double-quoted word with C escapes, then specifier expansion. It accepts only
// the single quoted word a unit must hold, so an unquoted value fails.
func systemdEnvironmentWord(t *testing.T, raw string) string {
	t.Helper()
	if len(raw) < 2 || raw[0] != '"' || raw[len(raw)-1] != '"' {
		t.Fatalf("Environment= value %q is not one double-quoted word", raw)
	}
	var word strings.Builder
	body := raw[1 : len(raw)-1]
	for i := 0; i < len(body); i++ {
		switch body[i] {
		case '"':
			t.Fatalf("Environment= value %q ends its quoted word early", raw)
		case '\\':
			i++
			if i == len(body) {
				t.Fatalf("Environment= value %q ends in a bare backslash", raw)
			}
			switch body[i] {
			case '\\', '"':
				word.WriteByte(body[i])
			case 'n':
				word.WriteByte('\n')
			default:
				t.Fatalf("Environment= value %q holds an unknown escape", raw)
			}
		case '%':
			i++
			if i == len(body) || body[i] != '%' {
				t.Fatalf("Environment= value %q holds a bare specifier", raw)
			}
			word.WriteByte('%')
		default:
			word.WriteByte(body[i])
		}
	}
	return word.String()
}

// The unit `conveyord install` writes sets CONVEYOR_ENV_FILE to the env file it
// resolved, quoted as one Environment= word, and leaves EnvironmentFile= as it
// was (component-runtime invariant 4).
func TestLinuxUnitSetsConveyorEnvFile(t *testing.T) {
	for _, tc := range []struct {
		name string
		// directory and envRelative name the deployment directory and the env
		// file inside it; flag is the --env-file value, empty for the default.
		directory, envRelative string
		flag                   func(envFile string) string
		wantRaw                func(envFile string) string
		wantDirective          func(envFile string) string
	}{
		{name: "default path", directory: "deploy", envRelative: ".env"},
		{
			name: "env-file path", directory: "deploy", envRelative: "../elsewhere/conveyor.env",
			flag: func(envFile string) string { return envFile },
		},
		{
			name: "relative env-file path", directory: "deploy", envRelative: "../elsewhere/conveyor.env",
			flag: func(string) string { return "elsewhere/conveyor.env" },
		},
		{name: "default path holding a space", directory: "deploy dir", envRelative: ".env"},
		{
			name: "env-file path holding a space", directory: "deploy", envRelative: "../else where/my conveyor.env",
			flag: func(envFile string) string { return envFile },
		},
		{
			name: "env-file path holding a percent sign", directory: "deploy", envRelative: "../100%h/conveyor.env",
			flag: func(envFile string) string { return envFile },
			wantRaw: func(envFile string) string {
				return `"CONVEYOR_ENV_FILE=` + strings.ReplaceAll(envFile, "%", "%%") + `"`
			},
			wantDirective: func(envFile string) string { return strings.ReplaceAll(envFile, "%", "%%") },
		},
		{
			name: "env-file path holding a quote, a backslash, and a dollar sign", directory: "deploy", envRelative: `../a"b\c$HOME/conveyor.env`,
			flag: func(envFile string) string { return envFile },
			wantRaw: func(envFile string) string {
				return `"CONVEYOR_ENV_FILE=` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(envFile) + `"`
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			t.Chdir(root)
			configPath := filepath.Join(root, tc.directory, "conveyor.yaml")
			envFile := filepath.Join(root, tc.directory, tc.envRelative)
			writeOwnerFile(t, configPath, "workspace: demo\n")
			writeOwnerFile(t, envFile, "CONVEYOR_API_TOKEN=fixture\n")
			args := []string{"-config", configPath}
			if tc.flag != nil {
				args = append(args, "--env-file", tc.flag(envFile))
			}
			unit := runLinuxInstall(t, args...)
			raw := unitDirective(t, unit, "Environment")
			if got, want := systemdEnvironmentWord(t, raw), "CONVEYOR_ENV_FILE="+envFile; got != want {
				t.Fatalf("Environment= decodes to %q, want %q\n%s", got, want, unit)
			}
			if tc.wantRaw != nil {
				if want := tc.wantRaw(envFile); raw != want {
					t.Fatalf("Environment=%s, want %s", raw, want)
				}
			}
			wantDirective := envFile
			if tc.wantDirective != nil {
				wantDirective = tc.wantDirective(envFile)
			}
			if got := unitDirective(t, unit, "EnvironmentFile"); got != wantDirective {
				t.Fatalf("EnvironmentFile=%s, want %s", got, wantDirective)
			}
			if !isOwnedDaemonService(unit, configPath) {
				t.Fatalf("unit lost its ownership marker:\n%s", unit)
			}
		})
	}
}

// A newline cannot end the Environment= line and start another directive.
func TestLinuxUnitEnvironmentValueStaysOnOneLine(t *testing.T) {
	platform := testDaemonPlatform(t)
	envFile := "/opt/deploy/a\nExecStartPre=/bin/false"
	paths, err := resolveDaemonServiceWithEnvironment(platform, "/opt/deploy/conveyor.yaml", envFile)
	if err != nil {
		t.Fatal(err)
	}
	want := `Environment="CONVEYOR_ENV_FILE=/opt/deploy/a\nExecStartPre=/bin/false"` + "\n"
	if !strings.Contains(paths.Definition, want) {
		t.Fatalf("definition lacks %q:\n%s", want, paths.Definition)
	}
}

// The real systemd parser reads the unit's Environment= word back as the
// resolved env file, including every character the word has to escape.
func TestLinuxUnitEnvironmentThroughSystemdWhenAvailable(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("systemd runs only on Linux")
	}
	var manager string
	for _, candidate := range []string{"/usr/lib/systemd/systemd", "/lib/systemd/systemd"} {
		if _, err := os.Stat(candidate); err == nil {
			manager = candidate
			break
		}
	}
	if manager == "" {
		t.Skip("systemd is unavailable")
	}
	root := t.TempDir()
	platform := testDaemonPlatform(t)
	platform.Executable = "/bin/true"
	platform.ConfigDir = filepath.Join(root, "config")
	platform.StateDir = filepath.Join(root, "state")
	for _, envFile := range []string{
		filepath.Join(root, ".env"),
		filepath.Join(root, "other dir", "conveyor.env"),
		filepath.Join(root, `100%h "quoted" back\slash $HOME`, "conveyor.env"),
	} {
		paths, err := resolveDaemonServiceWithEnvironment(platform, filepath.Join(root, "conveyor.yaml"), envFile)
		if err != nil {
			t.Fatal(err)
		}
		writeOwnerFile(t, paths.Unit, paths.Definition)
		runtimeDir := t.TempDir()
		command := exec.CommandContext(t.Context(), manager, "--user", "--test", "--unit="+paths.Name, "--no-pager")
		command.Env = append(os.Environ(), "XDG_CONFIG_HOME="+platform.ConfigDir, "XDG_RUNTIME_DIR="+runtimeDir)
		output, _ := command.CombinedOutput()
		dump := string(output)
		if !strings.Contains(dump, "Unit "+paths.Name) {
			t.Skipf("systemd --test printed no unit dump in this environment (%d bytes)", len(output))
		}
		if want := "Environment: CONVEYOR_ENV_FILE=" + envFile + "\n"; !strings.Contains(dump, want) {
			t.Fatalf("systemd dump lacks %q; unit:\n%s", want, paths.Definition)
		}
	}
}

// A real conveyord process given the unit's WorkingDirectory and Environment=
// value loads the file the unit names and ignores a stale .env in its working
// directory. The control runs the same process with the variable unset, and the
// .env loads (component-runtime invariant 4). The two fixtures make startup stop
// at a different refusal, so each run's log shows which file it read.
func TestLinuxUnitEnvFileKeepsDotEnvOutOfTheProcess(t *testing.T) {
	const childEnv = "CONVEYOR_TEST_SERVICE_ENV_CHILD_CONFIG"
	if path := os.Getenv(childEnv); path != "" {
		flag.CommandLine = flag.NewFlagSet("conveyord", flag.ExitOnError)
		os.Args = []string{"conveyord", "-config", path, "-addr", "127.0.0.1:0"}
		main()
		t.Fatal("conveyord started with a refused environment")
	}
	const (
		staleRefusal = "invalid CONVEYOR_SHUTDOWN_TIMEOUT"
		namedRefusal = `refusing debug address "192.0.2.1:6060"`
	)
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	deployDir := filepath.Join(root, "deploy dir")
	configPath := filepath.Join(deployDir, "conveyor.yaml")
	envFile := filepath.Join(root, "named dir", "conveyor.env")
	writeOwnerFile(t, filepath.Join(deployDir, ".env"), "CONVEYOR_SHUTDOWN_TIMEOUT=stale-dotenv-fixture\n")
	writeOwnerFile(t, envFile, "CONVEYOR_DEBUG_ADDR=192.0.2.1:6060\n")
	paths, err := resolveDaemonServiceWithEnvironment(testDaemonPlatform(t), configPath, envFile)
	if err != nil {
		t.Fatal(err)
	}
	workingDirectory := unitDirective(t, paths.Definition, "WorkingDirectory")
	if workingDirectory != deployDir {
		t.Fatalf("WorkingDirectory=%s, want %s", workingDirectory, deployDir)
	}
	assignment := systemdEnvironmentWord(t, unitDirective(t, paths.Definition, "Environment"))
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	run := func(extraEnv ...string) string {
		t.Helper()
		command := exec.CommandContext(t.Context(), executable, "-test.run=^TestLinuxUnitEnvFileKeepsDotEnvOutOfTheProcess$")
		command.Dir = workingDirectory
		for _, item := range os.Environ() {
			if !strings.HasPrefix(item, "CONVEYOR_") {
				command.Env = append(command.Env, item)
			}
		}
		command.Env = append(append(command.Env, childEnv+"="+configPath), extraEnv...)
		output, runErr := command.CombinedOutput()
		var exitErr *exec.ExitError
		if !errors.As(runErr, &exitErr) || exitErr.ExitCode() == 0 {
			t.Fatalf("conveyord exit err=%v output=%s", runErr, output)
		}
		return string(output)
	}

	withVariable := run(assignment)
	if !strings.Contains(withVariable, namedRefusal) {
		t.Fatalf("process did not load the named env file: %s", withVariable)
	}
	if strings.Contains(withVariable, staleRefusal) || strings.Contains(withVariable, "stale-dotenv-fixture") {
		t.Fatalf("process loaded .env from its working directory: %s", withVariable)
	}

	control := run()
	if !strings.Contains(control, staleRefusal) {
		t.Fatalf("control did not load .env from its working directory: %s", control)
	}
	if strings.Contains(control, namedRefusal) {
		t.Fatalf("control loaded the named env file: %s", control)
	}
}

// The startup log names the line and expected type of a misplaced value and
// never the value (req-security-boundaries REQ-2).
func TestConveyordStartupLogDropsMisplacedConfigValue(t *testing.T) {
	const childEnv = "CONVEYOR_TEST_MISPLACED_VALUE_CONFIG"
	if path := os.Getenv(childEnv); path != "" {
		flag.CommandLine = flag.NewFlagSet("conveyord", flag.ExitOnError)
		os.Args = []string{"conveyord", "-config", path, "-addr", "127.0.0.1:0"}
		main()
		t.Fatal("conveyord started with a malformed config")
	}
	for _, tc := range []struct{ name, value, printed string }{
		{name: "printed in full", value: "Zq7Kp3x-pw", printed: "Zq7Kp3x-pw"},
		{name: "printed by prefix", value: "Yt5Rm8w-fixture-secret-value", printed: "Yt5Rm8w"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			configPath := filepath.Join(dir, "conveyor.yaml")
			envPath := filepath.Join(dir, "empty.env")
			writeOwnerFile(t, configPath, "workspace: demo\nmax_bounces: "+tc.value+"\n")
			writeOwnerFile(t, envPath, "")
			command := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestConveyordStartupLogDropsMisplacedConfigValue$")
			for _, item := range os.Environ() {
				if !strings.HasPrefix(item, "CONVEYOR_") {
					command.Env = append(command.Env, item)
				}
			}
			command.Env = append(command.Env, childEnv+"="+configPath, "CONVEYOR_ENV_FILE="+envPath)
			output, err := command.CombinedOutput()
			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) || exitErr.ExitCode() == 0 {
				t.Fatalf("conveyord exit status is not a refusal: %v", err)
			}
			startupLog := string(output)
			if strings.Contains(startupLog, tc.printed) {
				t.Fatal("startup log holds the misplaced value")
			}
			if !strings.Contains(startupLog, "load config: ") || !strings.Contains(startupLog, "line 2: cannot unmarshal !!str into int") {
				t.Fatalf("startup log lacks the line and expected type: %s", startupLog)
			}
		})
	}
}

// A value that decodes and then breaks a validator rule stays out of the startup
// log, for a site in internal/config/deployment.go and a site in
// internal/config/config.go, while the field path and rule remain. Each control
// states an accepted value beside a later refusal, so the rule judged the value
// and the log would show a printed one (req-security-boundaries REQ-2).
func TestConveyordStartupLogDropsValidatorRefusedValue(t *testing.T) {
	const childEnv = "CONVEYOR_TEST_VALIDATOR_VALUE_CONFIG"
	if path := os.Getenv(childEnv); path != "" {
		flag.CommandLine = flag.NewFlagSet("conveyord", flag.ExitOnError)
		os.Args = []string{"conveyord", "-config", path, "-addr", "127.0.0.1:0"}
		main()
		t.Fatal("conveyord started with a refused config")
	}
	const value = "sk-live-FAKE0123456789"
	const effortRule = "must be minimal, low, medium, or high"
	run := func(t *testing.T, document string) string {
		t.Helper()
		dir := t.TempDir()
		configPath := filepath.Join(dir, "conveyor.yaml")
		envPath := filepath.Join(dir, "empty.env")
		writeOwnerFile(t, configPath, "workspace: demo\ndatabase: {backend: memory}\n"+document)
		writeOwnerFile(t, envPath, "")
		command := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestConveyordStartupLogDropsValidatorRefusedValue$")
		for _, item := range os.Environ() {
			if !strings.HasPrefix(item, "CONVEYOR_") {
				command.Env = append(command.Env, item)
			}
		}
		command.Env = append(command.Env, childEnv+"="+configPath, "CONVEYOR_ENV_FILE="+envPath)
		output, err := command.CombinedOutput()
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() == 0 {
			t.Fatalf("conveyord exit status is not a refusal: %v", err)
		}
		return string(output)
	}
	triage := func(body string) string {
		return "execution_settings: {control_plane: {triage: {model: fixture-model, " + body + "}}}\n"
	}
	planning := func(body string) string {
		return "execution_settings: {control_plane: {triage: {model: fixture-model}, planning: {" + body + "}}}\n"
	}
	for _, tc := range []struct{ name, document, want string }{
		{"deployment.go plain", triage("effort: " + value), "execution_settings.control_plane.triage.effort " + effortRule},
		{"deployment.go tagged", triage("effort: !!str " + value), "execution_settings.control_plane.triage.effort " + effortRule},
		{"deployment.go aliased", "pack_dir: &misplaced " + value + "\n" + triage("effort: *misplaced"), "execution_settings.control_plane.triage.effort " + effortRule},
		{"config.go plain", planning("effort: " + value), "execution_settings.control_plane.planning.effort " + effortRule},
		{"config.go tagged", planning("effort: !!str " + value), "execution_settings.control_plane.planning.effort " + effortRule},
		{"config.go aliased", "pack_dir: &misplaced " + value + "\n" + planning("effort: *misplaced"), "execution_settings.control_plane.planning.effort " + effortRule},
	} {
		t.Run(tc.name, func(t *testing.T) {
			startupLog := run(t, tc.document)
			if strings.Contains(startupLog, value) {
				t.Fatal("startup log holds the misplaced value")
			}
			if !strings.Contains(startupLog, "load config: ") || !strings.Contains(startupLog, tc.want) {
				t.Fatalf("startup log lacks %q: %s", tc.want, startupLog)
			}
		})
	}
	for _, tc := range []struct{ name, document, later, rule string }{
		{"deployment.go control", triage("effort: low, timeout: not-a-duration"), "execution_settings.control_plane.triage.timeout must be a positive duration", "triage.effort"},
		{"config.go control", planning("effort: low, timeout: not-a-duration"), "execution_settings.control_plane.planning.timeout must be a positive duration", "planning.effort"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			startupLog := run(t, tc.document)
			if strings.Contains(startupLog, tc.rule) || !strings.Contains(startupLog, tc.later) {
				t.Fatalf("accepted value did not reach the later refusal: %s", startupLog)
			}
		})
	}
}

// The real server process checks the risk policy of its deployment file while it
// loads the file, before it reads the API token and so before it can open a
// database. Without a token, a file with a valid policy, no policy, or a policy
// without a mode stops at the token, and a file with an invalid policy stops at
// the load.
func TestConveyordRiskModeBeforeToken(t *testing.T) {
	const childEnv = "CONVEYOR_TEST_RISK_MODE_CONFIG"
	if path := os.Getenv(childEnv); path != "" {
		flag.CommandLine = flag.NewFlagSet("conveyord", flag.ExitOnError)
		os.Args = []string{"conveyord", "-config", path, "-addr", "127.0.0.1:0"}
		main()
		t.Fatal("conveyord started without a token")
	}
	const tokenRefusal = "CONVEYOR_API_TOKEN is required"
	const modeRefusal = "risk_policy.mode must be off, record, or enforce"
	const custom = "{low: {agent_reviews: 2, human_approvals: 0}, medium: {agent_reviews: 3, human_approvals: 1}, high: {agent_reviews: 4, human_approvals: 2}}"
	for _, tc := range []struct{ name, policy, refusal string }{
		{"no key", "", ""},
		{"null policy", "risk_policy: null\n", ""},
		{"empty object", "risk_policy: {}\n", ""},
		{"tiers only", "risk_policy: {tiers: " + custom + "}\n", ""},
		{"empty mode", "risk_policy: {mode: \"\"}\n", ""},
		{"null mode", "risk_policy: {mode: null}\n", ""},
		{"record", "risk_policy: {mode: record}\n", ""},
		{"enforce", "risk_policy: {mode: enforce, tiers: " + custom + "}\n", ""},
		{"off", "risk_policy: {mode: \"off\"}\n", ""},
		{"invalid mode", "risk_policy: {mode: strict}\n", modeRefusal},
		{"unknown key", "risk_policy: {mode: record, trusted: true}\n", "field trusted not found"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			configPath := filepath.Join(dir, "conveyor.yaml")
			envPath := filepath.Join(dir, "empty.env")
			writeOwnerFile(t, configPath, "workspace: demo\ndatabase: {backend: memory}\nexecution_settings: {control_plane: {triage: {model: fixture-model}}}\n"+tc.policy)
			writeOwnerFile(t, envPath, "")
			command := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestConveyordRiskModeBeforeToken$")
			for _, item := range os.Environ() {
				if !strings.HasPrefix(item, "CONVEYOR_") {
					command.Env = append(command.Env, item)
				}
			}
			command.Env = append(command.Env, childEnv+"="+configPath, "CONVEYOR_ENV_FILE="+envPath)
			output, err := command.CombinedOutput()
			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) || exitErr.ExitCode() == 0 {
				t.Fatalf("conveyord exit status is not a refusal: %v", err)
			}
			startupLog := string(output)
			if tc.refusal == "" {
				if !strings.Contains(startupLog, tokenRefusal) || strings.Contains(startupLog, "load config: ") {
					t.Fatalf("an accepted file did not reach the token check: %s", startupLog)
				}
				return
			}
			if !strings.Contains(startupLog, "load config: parse "+configPath+": ") || !strings.Contains(startupLog, tc.refusal) || strings.Contains(startupLog, tokenRefusal) {
				t.Fatalf("startup log lacks the file and %q, or passed the load: %s", tc.refusal, startupLog)
			}
			if strings.Contains(startupLog, "strict") {
				t.Fatal("startup log repeats the supplied mode")
			}
		})
	}
}

// A tagged or aliased value takes yaml.v3's plain errors instead of its type
// errors, and the startup log still holds no value. The control is the same file
// with a well-formed tagged value, which gets past the decoder.
func TestConveyordStartupLogDropsTaggedConfigValue(t *testing.T) {
	const childEnv = "CONVEYOR_TEST_TAGGED_VALUE_CONFIG"
	if path := os.Getenv(childEnv); path != "" {
		flag.CommandLine = flag.NewFlagSet("conveyord", flag.ExitOnError)
		os.Args = []string{"conveyord", "-config", path, "-addr", "127.0.0.1:0"}
		main()
		t.Fatal("conveyord started with a malformed config")
	}
	const value = "Zq7Kp3x-pw"
	run := func(t *testing.T, line string) string {
		t.Helper()
		dir := t.TempDir()
		configPath := filepath.Join(dir, "conveyor.yaml")
		envPath := filepath.Join(dir, "empty.env")
		writeOwnerFile(t, configPath, "workspace: demo\n"+line+"\n")
		writeOwnerFile(t, envPath, "")
		command := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestConveyordStartupLogDropsTaggedConfigValue$")
		for _, item := range os.Environ() {
			if !strings.HasPrefix(item, "CONVEYOR_") {
				command.Env = append(command.Env, item)
			}
		}
		command.Env = append(command.Env, childEnv+"="+configPath, "CONVEYOR_ENV_FILE="+envPath)
		output, err := command.CombinedOutput()
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() == 0 {
			t.Fatalf("conveyord exit status is not a refusal: %v", err)
		}
		return string(output)
	}
	for _, tc := range []struct{ name, line, want string }{
		{name: "int tag", line: "max_bounces: !!int " + value, want: "line 2: cannot decode !!str as a !!int (expected int)"},
		{name: "bool tag", line: "max_bounces: !!bool " + value, want: "line 2: cannot decode !!str as a !!bool (expected int)"},
		{name: "binary tag", line: "max_bounces: !!binary " + value, want: "line 2: !!binary value contains invalid base64 data (expected int)"},
		{name: "custom tag", line: "max_bounces: !" + value + " x", want: "line 2: cannot unmarshal value into int"},
		{name: "undefined alias", line: "max_bounces: *" + value, want: "line 2: unknown anchor referenced (expected int)"},
		{name: "time key", line: "issue_publication: {enabled_at: " + value + "}", want: "line 2: cannot unmarshal value into time.Time"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			startupLog := run(t, tc.line)
			if strings.Contains(startupLog, value) {
				t.Fatal("startup log holds the misplaced value")
			}
			if !strings.Contains(startupLog, "load config: ") || !strings.Contains(startupLog, tc.want) {
				t.Fatalf("startup log lacks %q: %s", tc.want, startupLog)
			}
		})
	}
	t.Run("control", func(t *testing.T) {
		startupLog := run(t, "max_bounces: !!int 3")
		for _, refused := range []string{"cannot decode", "cannot unmarshal", "unrecognized YAML decode error"} {
			if strings.Contains(startupLog, refused) {
				t.Fatalf("well-formed tagged value was refused by the decoder: %s", startupLog)
			}
		}
	})
}

// serviceCall is one command that a serviceRecorder saw, with the service
// definition that was on disk when the command ran.
type serviceCall struct {
	command, definition string
}

// serviceRecorder is a fake service manager. It records each command and
// answers with the reply for its verb, or with success.
type serviceRecorder struct {
	unit    string
	calls   []serviceCall
	replies map[string]serviceReply
}

type serviceReply struct {
	output string
	err    error
}

func (r *serviceRecorder) run(_ context.Context, name string, args ...string) (string, error) {
	definition, err := os.ReadFile(r.unit)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	r.calls = append(r.calls, serviceCall{command: name + " " + strings.Join(args, " "), definition: string(definition)})
	for _, arg := range args {
		if reply, ok := r.replies[arg]; ok {
			return reply.output, reply.err
		}
	}
	return "", nil
}

func (r *serviceRecorder) commands() []string {
	commands := make([]string, 0, len(r.calls))
	for _, call := range r.calls {
		commands = append(commands, call.command)
	}
	return commands
}

// recordedService resolves a service for goos under root and gives its platform
// a recorder. Services with the same root share one definition file.
func recordedService(t *testing.T, goos, root, configPath string) (daemonServicePlatform, daemonServicePaths, *serviceRecorder) {
	t.Helper()
	envFile := filepath.Join(root, "service.env")
	writeOwnerFile(t, envFile, "CONVEYOR_DATABASE_URL=test\n")
	platform := daemonServicePlatform{GOOS: goos, Home: root, ConfigDir: filepath.Join(root, "config"), StateDir: filepath.Join(root, "state"), Executable: "/opt/conveyor/conveyord", UID: 1000}
	paths, err := resolveDaemonServiceWithEnvironment(platform, configPath, envFile)
	if err != nil {
		t.Fatal(err)
	}
	recorder := &serviceRecorder{unit: paths.Unit, replies: map[string]serviceReply{}}
	platform.Run = recorder.run
	return platform, paths, recorder
}

// exitError returns the error of a real process that ended with code.
func exitError(t *testing.T, code int) error {
	t.Helper()
	err := exec.Command("sh", "-c", "exit "+strconv.Itoa(code)).Run()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != code {
		t.Fatalf("exit %d gave %v", code, err)
	}
	return err
}

func readDefinition(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// A second install must make the running server take the new program, so each
// install ends with a command that restarts it after the new definition is on
// disk and loaded.
func TestDaemonServiceSecondInstallRestartsTheServer(t *testing.T) {
	for _, tc := range []struct {
		goos string
		want []string
	}{
		{goos: "linux", want: []string{
			"systemctl --user daemon-reload",
			"systemctl --user enable conveyord.service",
			"systemctl --user restart conveyord.service",
		}},
		{goos: "darwin", want: []string{
			"launchctl bootout gui/1000/com.conveyor.daemon",
			"launchctl bootstrap gui/1000 UNIT",
			"launchctl kickstart -k gui/1000/com.conveyor.daemon",
		}},
	} {
		t.Run(tc.goos, func(t *testing.T) {
			root := t.TempDir()
			for _, executable := range []string{"/opt/conveyor/first", "/opt/conveyor/second"} {
				platform, paths, recorder := recordedService(t, tc.goos, root, "/srv/conveyor.yaml")
				platform.Executable = executable
				paths, err := resolveDaemonServiceWithEnvironment(platform, paths.Config, paths.EnvFile)
				if err != nil {
					t.Fatal(err)
				}
				if err = installDaemonService(t.Context(), platform, paths); err != nil {
					t.Fatalf("install %s: %v", executable, err)
				}
				want := slices.Clone(tc.want)
				for i := range want {
					want[i] = strings.ReplaceAll(want[i], "UNIT", paths.Unit)
				}
				if got := recorder.commands(); !slices.Equal(got, want) {
					t.Fatalf("install %s ran\n%s\nwant\n%s", executable, strings.Join(got, "\n"), strings.Join(want, "\n"))
				}
				for _, call := range recorder.calls {
					if !strings.Contains(call.definition, executable) {
						t.Fatalf("%q ran before the definition named %s", call.command, executable)
					}
				}
			}
		})
	}
}

// A server that does not restart still runs the old program, so install must
// not report success.
func TestDaemonServiceInstallReportsAFailedRestart(t *testing.T) {
	platform, paths, recorder := recordedService(t, "linux", t.TempDir(), "/srv/conveyor.yaml")
	failure := exitError(t, 1)
	recorder.replies["restart"] = serviceReply{output: "Job for conveyord.service failed.", err: failure}
	err := installDaemonService(t.Context(), platform, paths)
	if !errors.Is(err, failure) || !strings.Contains(err.Error(), "systemctl restart") || !strings.Contains(err.Error(), "Job for conveyord.service failed.") {
		t.Fatalf("install error=%v", err)
	}
}

// stopVerb names the word that marks the stop command of each platform.
var stopVerb = map[string]string{"linux": "disable", "darwin": "bootout"}

// A failed stop leaves the server running. The definition must stay, so that a
// later uninstall still sees the service and stops it.
func TestDaemonServiceUninstallKeepsTheDefinitionAfterAFailedStop(t *testing.T) {
	for _, tc := range []struct {
		name, goos, output string
		code               int
	}{
		{name: "linux stop job", goos: "linux", code: 1, output: "Job for conveyord.service canceled."},
		{name: "linux no manager", goos: "linux", code: 1, output: "Failed to connect to bus: No medium found"},
		{name: "linux missing unit file", goos: "linux", code: 1, output: "Failed to disable unit: Unit file conveyord.service does not exist."},
		{name: "linux not-loaded code with other text", goos: "linux", code: 5, output: "Failed to stop conveyord.service: Access denied"},
		{name: "linux not-loaded code for another unit", goos: "linux", code: 5, output: "Failed to stop other.service: Unit other.service not loaded."},
		{name: "linux not-loaded text with other code", goos: "linux", code: 1, output: "Failed to stop conveyord.service: Unit conveyord.service not loaded."},
		{name: "mac in progress", goos: "darwin", code: 36, output: "Boot-out failed: 36: Operation now in progress"},
		{name: "mac code 3 with other text", goos: "darwin", code: 3, output: "Boot-out failed: 3: other"},
		{name: "mac code 113 with other text", goos: "darwin", code: 113, output: "Boot-out failed: 113: other"},
		{name: "mac not-loaded text with other code", goos: "darwin", code: 5, output: "Boot-out failed: 3: No such process"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			platform, paths, recorder := recordedService(t, tc.goos, t.TempDir(), "/srv/conveyor.yaml")
			if err := installDaemonService(t.Context(), platform, paths); err != nil {
				t.Fatal(err)
			}
			installed := readDefinition(t, paths.Unit)
			failure := exitError(t, tc.code)
			recorder.replies[stopVerb[tc.goos]] = serviceReply{output: tc.output, err: failure}
			for _, attempt := range []string{"first", "second"} {
				recorder.calls = nil
				removed, err := uninstallDaemonService(t.Context(), platform, paths)
				if removed || !errors.Is(err, failure) || !strings.Contains(err.Error(), tc.output) {
					t.Fatalf("%s uninstall removed=%t err=%v", attempt, removed, err)
				}
				if len(recorder.calls) != 1 || !strings.Contains(recorder.calls[0].command, stopVerb[tc.goos]) {
					t.Fatalf("%s uninstall ran %q, want only the stop command", attempt, recorder.commands())
				}
				if got := readDefinition(t, paths.Unit); got != installed {
					t.Fatalf("%s uninstall changed the definition:\n%s", attempt, got)
				}
			}
			delete(recorder.replies, stopVerb[tc.goos])
			if removed, err := uninstallDaemonService(t.Context(), platform, paths); err != nil || !removed {
				t.Fatalf("uninstall after a good stop removed=%t err=%v", removed, err)
			}
			if _, err := os.Stat(paths.Unit); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("definition after a good stop: %v", err)
			}
		})
	}
}

// A service that is not loaded has no running server, so uninstall can finish.
func TestDaemonServiceUninstallAcceptsAServiceThatIsNotLoaded(t *testing.T) {
	for _, tc := range []struct {
		name, goos, output string
		code               int
	}{
		{name: "linux", goos: "linux", code: 5, output: "Failed to stop conveyord.service: Unit conveyord.service not loaded."},
		{name: "linux after the disable step", goos: "linux", code: 5, output: "Removed \"default.target.wants/conveyord.service\".\nFailed to stop conveyord.service: Unit conveyord.service not loaded."},
		{name: "mac code 3", goos: "darwin", code: 3, output: "Boot-out failed: 3: No such process"},
		{name: "mac code 113", goos: "darwin", code: 113, output: `Could not find service "com.conveyor.daemon" in domain for user gui: 1000`},
		{name: "mac code 113 by its error name", goos: "darwin", code: 113, output: "Boot-out failed: 113: Could not find specified service"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			platform, paths, recorder := recordedService(t, tc.goos, t.TempDir(), "/srv/conveyor.yaml")
			if err := installDaemonService(t.Context(), platform, paths); err != nil {
				t.Fatal(err)
			}
			recorder.calls = nil
			recorder.replies[stopVerb[tc.goos]] = serviceReply{output: tc.output, err: exitError(t, tc.code)}
			removed, err := uninstallDaemonService(t.Context(), platform, paths)
			if err != nil || !removed {
				t.Fatalf("uninstall removed=%t err=%v", removed, err)
			}
			if len(recorder.calls) == 0 || !strings.Contains(recorder.calls[0].command, stopVerb[tc.goos]) {
				t.Fatalf("uninstall ran %q, want the stop command first", recorder.commands())
			}
			if _, err = os.Stat(paths.Unit); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("definition after uninstall: %v", err)
			}
		})
	}
}

// daemonServiceActs are the three verbs that decide whose service a definition
// is, each with the start of its refusal.
var daemonServiceActs = []struct {
	name, refusal string
	run           func(context.Context, daemonServicePlatform, daemonServicePaths) error
}{
	{name: "install", refusal: "refusing to overwrite", run: installDaemonService},
	{name: "status", refusal: "service definition at", run: func(ctx context.Context, platform daemonServicePlatform, paths daemonServicePaths) error {
		status, err := inspectDaemonService(ctx, platform, paths)
		if err == nil && !status.Installed {
			return errors.New("status reports no service")
		}
		return err
	}},
	{name: "uninstall", refusal: "refusing to remove", run: func(ctx context.Context, platform daemonServicePlatform, paths daemonServicePaths) error {
		removed, err := uninstallDaemonService(ctx, platform, paths)
		if err == nil && !removed {
			return errors.New("uninstall removed no service")
		}
		return err
	}},
}

// One config path can begin with another. Each verb must leave the other
// setup's service alone in both directions, and must still act for its owner.
func TestDaemonServiceNeverTouchesASetupWithASharedPathPrefix(t *testing.T) {
	const short, long = "/srv/conveyor.yaml", "/srv/conveyor.yaml.staging"
	for _, goos := range []string{"linux", "darwin"} {
		for _, pair := range [][2]string{{short, long}, {long, short}} {
			for _, act := range daemonServiceActs {
				t.Run(goos+" "+act.name+" "+filepath.Base(pair[0])+" over "+filepath.Base(pair[1]), func(t *testing.T) {
					root := t.TempDir()
					ownerPlatform, ownerPaths, ownerRecorder := recordedService(t, goos, root, pair[1])
					if err := installDaemonService(t.Context(), ownerPlatform, ownerPaths); err != nil {
						t.Fatal(err)
					}
					installed := readDefinition(t, ownerPaths.Unit)

					platform, paths, recorder := recordedService(t, goos, root, pair[0])
					if paths.Unit != ownerPaths.Unit {
						t.Fatalf("setups use %s and %s, want one file", paths.Unit, ownerPaths.Unit)
					}
					if err := act.run(t.Context(), platform, paths); err == nil || !strings.HasPrefix(err.Error(), act.refusal) {
						t.Fatalf("other setup error=%v, want %q", err, act.refusal)
					}
					if len(recorder.calls) != 0 {
						t.Fatalf("other setup ran %q", recorder.commands())
					}
					if got := readDefinition(t, ownerPaths.Unit); got != installed {
						t.Fatalf("other setup changed the definition:\n%s", got)
					}

					ownerRecorder.calls = nil
					if err := act.run(t.Context(), ownerPlatform, ownerPaths); err != nil {
						t.Fatalf("owner error=%v", err)
					}
					if len(ownerRecorder.calls) == 0 {
						t.Fatal("owner ran no command")
					}
				})
			}
		}
	}
}

// Releases before the env field wrote a definition whose marker ends with the
// config path. Its owner must keep it, and a shorter path must not take it.
func TestDaemonServiceRecognizesADefinitionWithoutTheEnvField(t *testing.T) {
	const config = "/srv/conveyor.yaml.staging"
	for _, goos := range []string{"linux", "darwin"} {
		definition := olderDefinition(goos, config)
		for _, act := range daemonServiceActs {
			t.Run(goos+" "+act.name, func(t *testing.T) {
				root := t.TempDir()
				platform, paths, recorder := recordedService(t, goos, root, "/srv/conveyor.yaml")
				writeOwnerFile(t, paths.Unit, definition)
				if err := act.run(t.Context(), platform, paths); err == nil || !strings.HasPrefix(err.Error(), act.refusal) {
					t.Fatalf("shorter path error=%v, want %q", err, act.refusal)
				}
				if got := readDefinition(t, paths.Unit); got != definition || len(recorder.calls) != 0 {
					t.Fatalf("shorter path ran %q and left:\n%s", recorder.commands(), got)
				}

				platform, paths, recorder = recordedService(t, goos, root, config)
				if err := act.run(t.Context(), platform, paths); err != nil {
					t.Fatalf("owner error=%v", err)
				}
				if len(recorder.calls) == 0 {
					t.Fatal("owner ran no command")
				}
			})
		}
	}
}

// olderDefinition is the definition that builds before the env field wrote.
func olderDefinition(goos, configPath string) string {
	if goos == "darwin" {
		return `<?xml version="1.0" encoding="UTF-8"?>
<!-- conveyord-service-v1 config=` + xmlCommentEscape(configPath) + ` -->
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict><key>Label</key><string>com.conveyor.daemon</string><key>ProgramArguments</key><array><string>/opt/conveyor/conveyord</string><string>-config</string><string>` + html.EscapeString(configPath) + `</string></array></dict></plist>
`
	}
	return "# conveyord-service-v1 config=" + xmlCommentEscape(configPath) + "\n[Unit]\nDescription=Conveyor control-plane daemon\n\n[Service]\nExecStart=" +
		strconv.Quote("/opt/conveyor/conveyord") + " -config " + strconv.Quote(configPath) + "\nRestart=on-failure\n"
}

// A config path or an env file path can hold the text that ends the recorded
// path. Only the setup whose path the service starts with owns it: the other
// setup is refused and changes nothing, and the owner's command succeeds.
func TestDaemonServiceOwnerIsTheConfigItStartsWith(t *testing.T) {
	const short, long = "/srv/app", "/srv/app env=staging.yaml"
	for _, tc := range []struct {
		name, owner, other string
		// envName is the env file of the owner, and older selects a definition
		// from before the env field.
		envName string
		older   bool
	}{
		{name: "long path", owner: long, other: short, envName: ".env"},
		{name: "short path", owner: short, other: long, envName: ".env"},
		{name: "older long path", owner: long, other: short, older: true},
		{name: "older short path", owner: short, other: long, older: true},
		{name: "env file holds the field text", owner: short, other: short + " env=ROOT/a", envName: "a env=b"},
		{name: "path like a whole env field", owner: short + " env=/srv/.env", other: short, envName: ".env"},
		{name: "older path like a whole env field", owner: short + " env=/srv/.env", other: short, older: true},
		{name: "line break and unit start", owner: short + "\n[Unit]staging.yaml", other: short, envName: ".env"},
		{name: "older line break and unit start", owner: short + "\n[Unit]staging.yaml", other: short, older: true},
		{name: "owner record in the path", owner: "/srv/conveyord-service-v1 config=/srv/app", other: short, envName: ".env"},
		{name: "older owner record in the path", owner: "/srv/conveyord-service-v1 config=/srv/app", other: short, older: true},
		{name: "quoted characters", owner: short + ` env=100%$"\&.yaml`, other: short, envName: ".env"},
		{name: "older quoted characters", owner: short + ` env=100%$"\&.yaml`, other: short, older: true},
	} {
		for _, goos := range []string{"linux", "darwin"} {
			for _, act := range daemonServiceActs {
				t.Run(goos+" "+act.name+" "+tc.name, func(t *testing.T) {
					root := t.TempDir()
					platform, _, recorder := recordedService(t, goos, root, tc.owner)
					envFile := filepath.Join(root, cmp.Or(tc.envName, ".env"))
					writeOwnerFile(t, envFile, "CONVEYOR_DATABASE_URL=test\n")
					owner, err := resolveDaemonServiceWithEnvironment(platform, tc.owner, envFile)
					if err != nil {
						t.Fatal(err)
					}
					installed := owner.Definition
					if tc.older {
						installed = olderDefinition(goos, tc.owner)
					}
					writeOwnerFile(t, owner.Unit, installed)

					other, err := resolveDaemonServiceWithEnvironment(platform, strings.ReplaceAll(tc.other, "ROOT", root), envFile)
					if err != nil {
						t.Fatal(err)
					}
					if err = act.run(t.Context(), platform, other); err == nil || !strings.HasPrefix(err.Error(), act.refusal) {
						t.Fatalf("other setup error=%v, want %q", err, act.refusal)
					}
					if got := readDefinition(t, owner.Unit); got != installed || len(recorder.calls) != 0 {
						t.Fatalf("other setup ran %q and left:\n%s", recorder.commands(), got)
					}

					if err = act.run(t.Context(), platform, owner); err != nil {
						t.Fatalf("owner error=%v", err)
					}
					if len(recorder.calls) == 0 {
						t.Fatal("owner ran no command")
					}
				})
			}
		}
	}
}

// requireDefinitionRefused installs definition as the service of a new root and
// runs each verb for configPath. A refusal must run and change nothing.
func requireDefinitionRefused(t *testing.T, goos, definition, configPath string) {
	t.Helper()
	for _, act := range daemonServiceActs {
		platform, paths, recorder := recordedService(t, goos, t.TempDir(), configPath)
		writeOwnerFile(t, paths.Unit, definition)
		if err := act.run(t.Context(), platform, paths); err == nil || !strings.HasPrefix(err.Error(), act.refusal) {
			t.Errorf("%s for %q error=%v, want %q", act.name, configPath, err, act.refusal)
			continue
		}
		if got := readDefinition(t, paths.Unit); got != definition || len(recorder.calls) != 0 {
			t.Errorf("%s for %q ran %q and left:\n%s", act.name, configPath, recorder.commands(), got)
		}
	}
}

// The owner record and the start command must both name the setup. A definition
// where only one of them does belongs to nobody. The whole definition belongs to
// its owner in the same test.
func TestDaemonServiceWithAnUnsettledOwnerIsRefused(t *testing.T) {
	const config = "/srv/conveyor.yaml"
	const record = "conveyord-service-v1 config=" + config
	const program = "<string>/opt/conveyor/conveyord</string>"
	const list = "<key>ProgramArguments</key><array>" + program + "<string>-config</string><string>" + config + "</string></array>"
	for _, tc := range []struct{ goos, name, old, replacement string }{
		{"linux", "record inside the comment", record, "not " + record},
		{"linux", "record of another setup", record, "conveyord-service-v1 config=/srv/other.yaml"},
		{"linux", "no config argument", ` -config "` + config + `"`, ""},
		{"linux", "another config argument", ` -config "` + config + `"`, ` -config "/srv/other.yaml"`},
		{"linux", "a second config argument", ` -config "` + config + `"`, ` -config "` + config + `" -config "/srv/other.yaml"`},
		{"linux", "a second start command", "\nRestart=", "\nExecStart=\"/opt/conveyor/conveyord\" -config \"/srv/other.yaml\"\nRestart="},
		{"darwin", "record inside the comment", record, "not " + record},
		{"darwin", "record of another setup", record, "conveyord-service-v1 config=/srv/other.yaml"},
		{"darwin", "no config argument", "<string>-config</string><string>" + config + "</string>", ""},
		{"darwin", "another config argument", "<string>" + config + "</string>", "<string>/srv/other.yaml</string>"},
		{"darwin", "a second config argument", "</string></array>", "</string><string>-config</string><string>/srv/other.yaml</string></array>"},
		{"darwin", "a second argument list", list, list + strings.ReplaceAll(list, config, "/srv/other.yaml")},
		{"darwin", "argument outside the list", list, "<key>Other</key><array>" + program + "<string>-config</string><string>" + config + "</string></array>"},
	} {
		t.Run(tc.goos+" "+tc.name, func(t *testing.T) {
			whole := olderDefinition(tc.goos, config)
			if !isOwnedDaemonService(whole, config) {
				t.Fatalf("the whole definition has no owner:\n%s", whole)
			}
			if count := strings.Count(whole, tc.old); count != 1 {
				t.Fatalf("definition holds %q %d times:\n%s", tc.old, count, whole)
			}
			requireDefinitionRefused(t, tc.goos, strings.Replace(whole, tc.old, tc.replacement, 1), config)
		})
	}
}

// A raw path can bring a whole start command of its own: a line break in a unit
// path, or an unescaped path in the comment of the first launch agents. The
// setup that this command names must not own the service.
func TestDaemonServiceStartCommandInsideAPathIsRefused(t *testing.T) {
	const short = "/srv/app"
	imitation := "\nExecStart=\"/opt/conveyor/conveyord\" -config \"" + short + "\"\nRestart=on-failure\nx"
	list := "<key>ProgramArguments</key><array><string>/opt/conveyor/conveyord</string><string>-config</string><string>" + short + "</string></array>"
	platform := testDaemonPlatform(t)
	configPath := short + " env=" + imitation + "/staging.yaml"
	inConfig, err := resolveDaemonServiceWithEnvironment(platform, configPath, "/srv/.env")
	if err != nil {
		t.Fatal(err)
	}
	inEnvFile, err := resolveDaemonServiceWithEnvironment(platform, short+" env=staging.yaml", "/srv/a"+imitation)
	if err != nil {
		t.Fatal(err)
	}
	owner := short + " env=" + list + "/staging.yaml"
	firstAgent := strings.Replace(olderDefinition("darwin", owner), xmlCommentEscape(owner), owner, 1)
	for _, tc := range []struct{ name, goos, definition, imitation string }{
		{"config path", "linux", inConfig.Definition, imitation},
		{"env file path", "linux", inEnvFile.Definition, imitation},
		{"launch agent comment", "darwin", firstAgent, list},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !strings.Contains(tc.definition, tc.imitation) {
				t.Fatalf("definition lacks the imitation:\n%s", tc.definition)
			}
			requireDefinitionRefused(t, tc.goos, tc.definition, short)
		})
	}
	// Without the imitation the same setups keep their services.
	if plain := olderDefinition("darwin", short+" env=staging.yaml"); !isOwnedDaemonService(plain, short+" env=staging.yaml") {
		t.Fatalf("plain definition lost its owner:\n%s", plain)
	}
}

// No path that begins another path can own that path's service, wherever the
// longer path is cut and whatever text it holds.
func TestDaemonServiceIsOwnedByTheExactPathOnly(t *testing.T) {
	for _, owner := range []string{
		"/srv/app staging.yaml",
		"/srv/app env=staging.yaml",
		"/srv/app env=/srv/.env",
		"/srv/app\n[Unit]staging.yaml",
		"/srv/app\n[Unit]\nstaging.yaml",
		"/srv/app -->staging.yaml",
		"/srv/app -->\n<!DOCTYPE plist>staging.yaml",
		"/srv/conveyord-service-v1 config=/srv/app",
		"/srv/app\n# conveyord-service-v1 config=/srv/app\n[Unit]",
		`/srv/app"staging".yaml`,
		`/srv/app env=" -config "/srv/app"`,
		`/srv/app\staging\\.yaml\`,
		"/srv/app%staging%%.yaml%",
		"/srv/app$staging$$.yaml$",
		"/srv/app--staging&amp;<b>'.yaml",
		"/srv/app env=</string></array><string>-config</string><string>/srv/app</string></array>",
	} {
		for _, goos := range []string{"linux", "darwin"} {
			_, paths, _ := recordedService(t, goos, t.TempDir(), owner)
			for name, definition := range map[string]string{"current": paths.Definition, "older": olderDefinition(goos, owner)} {
				if !isOwnedDaemonService(definition, owner) {
					t.Errorf("%s %s definition of %q lost its owner", goos, name, owner)
				}
				for cut := range len(owner) {
					if isOwnedDaemonService(definition, owner[:cut]) {
						t.Errorf("%s %s definition of %q belongs to %q", goos, name, owner, owner[:cut])
					}
				}
			}
		}
	}
}

// A line break in a config path must not end the recorded path early.
func TestDaemonServiceConfigPathWithALineBreakKeepsItsOwner(t *testing.T) {
	const short, long = "/srv/app", "/srv/app\nstaging.yaml"
	for _, goos := range []string{"linux", "darwin"} {
		_, paths, _ := recordedService(t, goos, t.TempDir(), long)
		for name, definition := range map[string]string{"current": paths.Definition, "older": olderDefinition(goos, long)} {
			if isOwnedDaemonService(definition, short) {
				t.Errorf("%s %s definition of %q belongs to %q", goos, name, long, short)
			}
			if !isOwnedDaemonService(definition, long) {
				t.Errorf("%s %s definition lost its owner", goos, name)
			}
		}
	}
}
