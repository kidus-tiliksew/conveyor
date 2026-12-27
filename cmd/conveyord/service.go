package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"html"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/kidus-tiliksew/conveyor/internal/releaseinfo"
	"github.com/kidus-tiliksew/conveyor/internal/serviceunit"
)

const daemonServiceOwner = "conveyord-service-v1"

type daemonServicePlatform struct {
	GOOS, Home, ConfigDir, StateDir, Executable string
	UID                                         int
	Run                                         func(context.Context, string, ...string) (string, error)
}

type daemonServicePaths struct {
	Name, Unit, Stdout, Stderr, Config, EnvFile, Definition string
}

type daemonServiceStatus struct {
	Installed bool   `json:"installed"`
	State     string `json:"state"`
	Unit      string `json:"unit_path"`
	Stdout    string `json:"stdout_log"`
	Stderr    string `json:"stderr_log"`
}

// daemonVersionVerbs and daemonServiceVerbs are the words runServiceVerb
// handles before daemon flag parsing. They and newDaemonServiceFlagSet are
// shared with the setup playbook's command-existence test
// (req-agent-guided-setup AC-5.3).
var (
	daemonVersionVerbs = []string{"version", "--version", "-version"}
	daemonServiceVerbs = []string{"install", "uninstall", "status"}
)

func newDaemonServiceFlagSet(verb string) (*flag.FlagSet, *string, *string) {
	flags := flag.NewFlagSet("conveyord "+verb, flag.ContinueOnError)
	configPath := flags.String("config", "conveyor.yaml", "path to deployment config")
	envFilePath := flags.String("env-file", "", "owner-only environment file holding CONVEYOR_DATABASE_URL (default: .env beside config)")
	return flags, configPath, envFilePath
}

func runServiceVerb(ctx context.Context, args []string, stdout, stderr io.Writer) (bool, error) {
	if len(args) == 0 {
		return false, nil
	}
	if slices.Contains(daemonVersionVerbs, args[0]) {
		fmt.Fprintf(stdout, "conveyord %s\n", releaseinfo.Version)
		return true, nil
	}
	if !slices.Contains(daemonServiceVerbs, args[0]) {
		return false, nil
	}
	flags, configPath, envFilePath := newDaemonServiceFlagSet(args[0])
	flags.SetOutput(stderr)
	if err := flags.Parse(args[1:]); err != nil {
		return true, err
	}
	if flags.NArg() != 0 {
		return true, fmt.Errorf("conveyord %s accepts no positional arguments", args[0])
	}
	platform, err := currentDaemonServicePlatform()
	if err != nil {
		return true, err
	}
	absConfig, err := filepath.Abs(*configPath)
	if err != nil {
		return true, fmt.Errorf("resolve config path: %w", err)
	}
	resolvedEnvFile := strings.TrimSpace(*envFilePath)
	if resolvedEnvFile == "" {
		resolvedEnvFile = filepath.Join(filepath.Dir(absConfig), ".env")
	} else if resolvedEnvFile, err = filepath.Abs(resolvedEnvFile); err != nil {
		return true, fmt.Errorf("resolve environment file path: %w", err)
	}
	paths, err := resolveDaemonServiceWithEnvironment(platform, absConfig, resolvedEnvFile)
	if err != nil {
		return true, err
	}
	switch args[0] {
	case "install":
		if _, err = os.Stat(absConfig); err != nil {
			return true, fmt.Errorf("deployment config is unavailable at %s: %w", absConfig, err)
		}
		if err = installDaemonService(ctx, platform, paths); err != nil {
			return true, err
		}
		fmt.Fprint(stdout, daemonServiceInstalledSummary(paths))
	case "uninstall":
		removed, removeErr := uninstallDaemonService(ctx, platform, paths)
		if removeErr != nil {
			return true, removeErr
		}
		if removed {
			fmt.Fprintf(stdout, "uninstalled conveyord service\nunit=%s\n", paths.Unit)
		} else {
			fmt.Fprintf(stdout, "conveyord service is already uninstalled\nunit=%s\n", paths.Unit)
		}
	case "status":
		status, statusErr := inspectDaemonService(ctx, platform, paths)
		if statusErr != nil {
			return true, statusErr
		}
		data, _ := json.MarshalIndent(status, "", "  ")
		fmt.Fprintln(stdout, string(data))
	}
	return true, nil
}

// daemonServiceInstalledSummary names the environment file because a file
// conveyor init wrote holds no database URL: the service reads it from
// CONVEYOR_DATABASE_URL in that file (req-security-boundaries REQ-2). It names
// the variable and never reads its value.
func daemonServiceInstalledSummary(paths daemonServicePaths) string {
	return fmt.Sprintf("installed conveyord service\nunit=%s\nstdout_log=%s\nstderr_log=%s\nenv_file=%s\nA deployment config without database.url needs CONVEYOR_DATABASE_URL in env_file.\n", paths.Unit, paths.Stdout, paths.Stderr, paths.EnvFile)
}

func currentDaemonServicePlatform() (daemonServicePlatform, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return daemonServicePlatform{}, err
	}
	configDir, err := os.UserConfigDir()
	if err != nil {
		return daemonServicePlatform{}, err
	}
	executable, err := os.Executable()
	if err != nil {
		return daemonServicePlatform{}, err
	}
	executable, err = filepath.EvalSymlinks(executable)
	if err != nil {
		return daemonServicePlatform{}, err
	}
	stateDir := strings.TrimSpace(os.Getenv("XDG_STATE_HOME"))
	if stateDir == "" {
		stateDir = filepath.Join(home, ".local", "state")
	}
	return daemonServicePlatform{GOOS: runtime.GOOS, Home: home, ConfigDir: configDir, StateDir: stateDir, Executable: executable, UID: os.Getuid(), Run: func(ctx context.Context, name string, args ...string) (string, error) {
		output, runErr := exec.CommandContext(ctx, name, args...).CombinedOutput()
		return strings.TrimSpace(string(output)), runErr
	}}, nil
}

func resolveDaemonService(platform daemonServicePlatform, configPath string) (daemonServicePaths, error) {
	return resolveDaemonServiceWithEnvironment(platform, configPath, filepath.Join(filepath.Dir(configPath), ".env"))
}

func resolveDaemonServiceWithEnvironment(platform daemonServicePlatform, configPath, envFile string) (daemonServicePaths, error) {
	if platform.GOOS != "darwin" && platform.GOOS != "linux" {
		return daemonServicePaths{}, fmt.Errorf("conveyord service management is unsupported on %s", platform.GOOS)
	}
	if !filepath.IsAbs(platform.Executable) || !filepath.IsAbs(configPath) || !filepath.IsAbs(envFile) {
		return daemonServicePaths{}, errors.New("conveyord executable, config, and environment file paths must be absolute")
	}
	if platform.GOOS == "darwin" {
		name := "com.conveyor.daemon"
		logDir := filepath.Join(platform.Home, "Library", "Logs", "Conveyor", "daemon")
		paths := daemonServicePaths{Name: name, Unit: filepath.Join(platform.Home, "Library", "LaunchAgents", name+".plist"), Stdout: filepath.Join(logDir, "stdout.log"), Stderr: filepath.Join(logDir, "stderr.log"), Config: configPath, EnvFile: envFile}
		paths.Definition = fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!-- %s config=%s env=%s -->
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict><key>Label</key><string>%s</string><key>ProgramArguments</key><array><string>%s</string><string>-config</string><string>%s</string></array><key>EnvironmentVariables</key><dict><key>CONVEYOR_ENV_FILE</key><string>%s</string></dict><key>WorkingDirectory</key><string>%s</string><key>RunAtLoad</key><true/><key>KeepAlive</key><true/><key>StandardOutPath</key><string>%s</string><key>StandardErrorPath</key><string>%s</string></dict></plist>
`, daemonServiceOwner, xmlCommentEscape(configPath), xmlCommentEscape(envFile), html.EscapeString(name), html.EscapeString(platform.Executable), html.EscapeString(configPath), html.EscapeString(envFile), html.EscapeString(filepath.Dir(configPath)), html.EscapeString(paths.Stdout), html.EscapeString(paths.Stderr))
		return paths, nil
	}
	// CONVEYOR_ENV_FILE keeps the daemon's own env loading on the file this unit
	// names, so a .env in WorkingDirectory cannot fill a variable that file omits
	// (component-runtime invariant 4).
	name := "conveyord.service"
	logDir := filepath.Join(platform.StateDir, "conveyor", "daemon")
	paths := daemonServicePaths{Name: name, Unit: filepath.Join(platform.ConfigDir, "systemd", "user", name), Stdout: filepath.Join(logDir, "stdout.log"), Stderr: filepath.Join(logDir, "stderr.log"), Config: configPath, EnvFile: envFile}
	paths.Definition = fmt.Sprintf("# %s config=%s env=%s\n[Unit]\nDescription=Conveyor control-plane daemon\nAfter=network-online.target\n\n[Service]\nWorkingDirectory=%s\nEnvironmentFile=%s\nEnvironment=%s\nExecStart=%s -config %s\nRestart=on-failure\nStandardOutput=append:%s\nStandardError=append:%s\n\n[Install]\nWantedBy=default.target\n", daemonServiceOwner, xmlCommentEscape(configPath), xmlCommentEscape(envFile), serviceunit.DirectivePath(filepath.Dir(configPath)), serviceunit.DirectivePath(envFile), serviceunit.EnvironmentAssignment("CONVEYOR_ENV_FILE", envFile), serviceunit.QuoteArg(platform.Executable), serviceunit.QuoteArg(configPath), serviceunit.DirectivePath(paths.Stdout), serviceunit.DirectivePath(paths.Stderr))
	return paths, nil
}

// launchAgentHead is the text that stands before the owner record in every
// launch agent definition.
const launchAgentHead = `<?xml version="1.0" encoding="UTF-8"?>` + "\n<!-- "

// isOwnedDaemonService reports whether the setup with configPath wrote the
// definition. The owner record holds its path without quotes, so some other
// path can always look like it, and the record alone proves nothing. It must
// stand at its real place and hold the whole path, and the service must start
// with exactly that path. The recorded path ends at the env field, or, in a
// definition from before that field existed, at the end of the comment or of its
// line. Any doubt means that the service is not owned.
func isOwnedDaemonService(definition, configPath string) bool {
	startsWith := systemdUnitStartsWith
	record, found := strings.CutPrefix(definition, "# ")
	if !found {
		startsWith = launchAgentStartsWith
		if record, found = strings.CutPrefix(definition, launchAgentHead); !found {
			return false
		}
	}
	owner := daemonServiceOwner + " config=" + xmlCommentEscape(configPath)
	return slices.ContainsFunc([]string{" env=", " -->", "\n"}, func(end string) bool {
		return strings.HasPrefix(record, owner+end)
	}) && startsWith(definition, configPath)
}

// systemdUnitStartsWith reports whether the unit's only start command is one
// program with configPath as its only -config argument. Other lines hold raw
// paths, and a line break in one of them can bring a start command of its own.
// A unit with a second such line is therefore refused. The first builds quoted
// an argument as a Go string, so both quoted forms count.
func systemdUnitStartsWith(definition, configPath string) bool {
	parts := strings.Split(definition, "\nExecStart=")
	if len(parts) != 2 {
		return false
	}
	program, err := strconv.QuotedPrefix(parts[1])
	if err != nil {
		return false
	}
	arguments := strings.TrimPrefix(parts[1], program)
	return strings.HasPrefix(arguments, " -config "+serviceunit.QuoteArg(configPath)+"\n") ||
		strings.HasPrefix(arguments, " -config "+strconv.Quote(configPath)+"\n")
}

// launchAgentStartsWith reports whether the launch agent's only argument list is
// one program with configPath as its only -config argument. The first build
// wrote its record without escaping, so a path there can bring a list of its
// own. A definition with a second list is therefore refused.
func launchAgentStartsWith(definition, configPath string) bool {
	parts := strings.Split(definition, "<key>ProgramArguments</key><array><string>")
	if len(parts) != 2 {
		return false
	}
	_, arguments, _ := strings.Cut(parts[1], "</string>")
	return strings.HasPrefix(arguments, "<string>-config</string><string>"+html.EscapeString(configPath)+"</string></array>")
}

func xmlCommentEscape(value string) string {
	return strings.ReplaceAll(html.EscapeString(value), "--", "&#45;&#45;")
}

func installDaemonService(ctx context.Context, platform daemonServicePlatform, paths daemonServicePaths) error {
	if err := validateDaemonEnvironmentFile(paths.EnvFile); err != nil {
		return err
	}
	if data, err := os.ReadFile(paths.Unit); err == nil && !isOwnedDaemonService(string(data), paths.Config) {
		return fmt.Errorf("refusing to overwrite non-Conveyor service definition %s", paths.Unit)
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect service definition: %w", err)
	}
	for _, directory := range []string{filepath.Dir(paths.Unit), filepath.Dir(paths.Stdout)} {
		if err := os.MkdirAll(directory, 0o700); err != nil {
			return err
		}
		if err := os.Chmod(directory, 0o700); err != nil {
			return err
		}
	}
	for _, path := range []string{paths.Stdout, paths.Stderr} {
		file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		if err = file.Close(); err != nil {
			return err
		}
		if err = os.Chmod(path, 0o600); err != nil {
			return err
		}
	}
	if err := os.WriteFile(paths.Unit, []byte(paths.Definition), 0o600); err != nil {
		return err
	}
	if err := os.Chmod(paths.Unit, 0o600); err != nil {
		return err
	}
	if platform.GOOS == "darwin" {
		target := "gui/" + strconv.Itoa(platform.UID)
		_, _ = platform.Run(ctx, "launchctl", "bootout", target+"/"+paths.Name)
		if output, err := platform.Run(ctx, "launchctl", "bootstrap", target, paths.Unit); err != nil {
			return fmt.Errorf("launchctl bootstrap: %w: %s", err, output)
		}
		if output, err := platform.Run(ctx, "launchctl", "kickstart", "-k", target+"/"+paths.Name); err != nil {
			return fmt.Errorf("launchctl kickstart: %w: %s", err, output)
		}
		return nil
	}
	if output, err := platform.Run(ctx, "systemctl", "--user", "daemon-reload"); err != nil {
		return fmt.Errorf("systemctl daemon-reload: %w: %s", err, output)
	}
	if output, err := platform.Run(ctx, "systemctl", "--user", "enable", paths.Name); err != nil {
		return fmt.Errorf("systemctl enable: %w: %s", err, output)
	}
	// Starting a unit that already runs does nothing, so only a restart makes a
	// running server take the new definition. It also starts a stopped unit.
	if output, err := platform.Run(ctx, "systemctl", "--user", "restart", paths.Name); err != nil {
		return fmt.Errorf("systemctl restart: %w: %s", err, output)
	}
	return nil
}

func validateDaemonEnvironmentFile(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("daemon environment file is unavailable at %s: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("daemon environment file %s must be a regular file", path)
	}
	permissions := info.Mode().Perm()
	if permissions&0o077 != 0 {
		return fmt.Errorf("daemon environment file %s must be owner-only (mode 0600 or stricter), got %04o", path, permissions)
	}
	if permissions&0o400 == 0 {
		return fmt.Errorf("daemon environment file %s must be readable by its owner, got %04o", path, permissions)
	}
	return nil
}

func uninstallDaemonService(ctx context.Context, platform daemonServicePlatform, paths daemonServicePaths) (bool, error) {
	data, err := os.ReadFile(paths.Unit)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !isOwnedDaemonService(string(data), paths.Config) {
		return false, fmt.Errorf("refusing to remove non-Conveyor service definition %s", paths.Unit)
	}
	if err = stopDaemonService(ctx, platform, paths); err != nil {
		return false, fmt.Errorf("the conveyord service did not stop, and its definition stays at %s: %w", paths.Unit, err)
	}
	if err = os.Remove(paths.Unit); err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	if platform.GOOS == "linux" {
		if output, reloadErr := platform.Run(ctx, "systemctl", "--user", "daemon-reload"); reloadErr != nil {
			return false, fmt.Errorf("systemctl daemon-reload: %w: %s", reloadErr, output)
		}
	}
	return true, nil
}

// stopDaemonService stops the service and keeps it from starting again. The
// definition is the only record that the service exists, so a caller removes it
// only after this function returns no error.
func stopDaemonService(ctx context.Context, platform daemonServicePlatform, paths daemonServicePaths) error {
	if platform.GOOS == "darwin" {
		output, err := platform.Run(ctx, "launchctl", "bootout", "gui/"+strconv.Itoa(platform.UID)+"/"+paths.Name)
		if err != nil && !launchctlReportsNotLoaded(err, output) {
			return fmt.Errorf("launchctl bootout: %w: %s", err, output)
		}
		return nil
	}
	output, err := platform.Run(ctx, "systemctl", "--user", "disable", "--now", paths.Name)
	if err != nil && !systemctlReportsNotLoaded(err, output, paths.Name) {
		return fmt.Errorf("systemctl disable: %w: %s", err, output)
	}
	return nil
}

// launchctlReportsNotLoaded accepts only the known answers for a launch agent
// that is not loaded. Any other failure can leave the server running, so the
// exit code and the text must both match.
func launchctlReportsNotLoaded(err error, output string) bool {
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		return false
	}
	switch exit.ExitCode() {
	case 3:
		return strings.Contains(output, "No such process")
	case 113:
		return strings.Contains(output, "Could not find service") || strings.Contains(output, "Could not find specified service")
	}
	return false
}

// systemctlReportsNotLoaded accepts only the answer that the stop step gives
// for a unit that is not loaded. A missing unit file is a different answer: it
// comes before the stop step and does not show that the server stopped.
func systemctlReportsNotLoaded(err error, output, name string) bool {
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 5 {
		return false
	}
	return slices.Contains(strings.Split(output, "\n"), "Failed to stop "+name+": Unit "+name+" not loaded.")
}

func inspectDaemonService(ctx context.Context, platform daemonServicePlatform, paths daemonServicePaths) (daemonServiceStatus, error) {
	status := daemonServiceStatus{State: "not_installed", Unit: paths.Unit, Stdout: paths.Stdout, Stderr: paths.Stderr}
	data, err := os.ReadFile(paths.Unit)
	if errors.Is(err, os.ErrNotExist) {
		return status, nil
	}
	if err != nil {
		return status, err
	}
	if !isOwnedDaemonService(string(data), paths.Config) {
		return status, fmt.Errorf("service definition at %s is not owned by Conveyor", paths.Unit)
	}
	status.Installed = true
	status.State = "stopped"
	if platform.GOOS == "darwin" {
		if _, err = platform.Run(ctx, "launchctl", "print", "gui/"+strconv.Itoa(platform.UID)+"/"+paths.Name); err == nil {
			status.State = "running"
		}
	} else if output, runErr := platform.Run(ctx, "systemctl", "--user", "is-active", paths.Name); runErr == nil && strings.TrimSpace(output) == "active" {
		status.State = "running"
	}
	return status, nil
}
