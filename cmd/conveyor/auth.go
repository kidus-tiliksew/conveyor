package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/spf13/cobra"
	"golang.org/x/term"
)

var readLoginToken = readTerminalLoginToken

func authCmd() *cobra.Command {
	command := &cobra.Command{Use: "auth", Short: "Manage local Conveyor login credentials"}
	var tokenFile string
	login := &cobra.Command{
		Use: "login", Short: "Verify and store a personal access token", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			server, err := loginServer(cmd)
			if err != nil {
				return err
			}
			fromFile := cmd.Flags().Changed("token-file")
			var token string
			var input *privateLoginInput
			if fromFile {
				input, token, err = openPrivateLogin(tokenFile)
				if err != nil {
					return err
				}
				// The open file keeps its inode in use, so no replacement can
				// pass the identity check before removal.
				defer input.file.Close()
			} else {
				token, err = readLoginToken(cmd)
				if err != nil {
					return err
				}
				token = strings.TrimSpace(token)
				if token == "" {
					return errors.New("personal access token is required")
				}
			}
			identity, err := (&client{base: server, token: token}).callerIdentity()
			if err != nil {
				return safeCredentialVerificationError(err, token)
			}
			if err := savePrivateLoginEntry(server, func(entry *localServerConfig) { entry.Token = token }); err != nil {
				err = maskLoginTokenError(err, token)
				if fromFile {
					return fmt.Errorf("token file %q: could not save credentials: %w", tokenFile, err)
				}
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Logged in to %s as %s <%s>\n", server, maskLoginToken(identity.DisplayName, token), maskLoginToken(identity.Email, token))
			if fromFile {
				input.remove(cmd)
			}
			return nil
		},
	}
	login.Flags().StringVar(&tokenFile, "token-file", "", "absolute path of an owner-only file that holds the token; removed after sign-in")
	status := &cobra.Command{
		Use: "status", Short: "Show the effective server and authenticated identity", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c := newClient()
			if c.configErr != nil {
				return c.configErr
			}
			if c.token == "" {
				return fmt.Errorf("no credential is configured for %s; run `conveyor auth login`", c.base)
			}
			identity, err := c.callerIdentity()
			if err != nil {
				return err
			}
			label := ""
			if tokens, listErr := c.personalAccessTokens(); listErr == nil {
				if token, ok := matchingPersonalAccessToken(c.token, tokens); ok {
					label = token.Label
				}
			}
			output := cmd.OutOrStdout()
			rows := [][2]string{
				{"Server", c.base},
				{"Identity", fmt.Sprintf("%s <%s>", identity.DisplayName, identity.Email)},
				{"Token source", c.resolved.Token.Source},
			}
			if label != "" {
				rows = append(rows, [2]string{"Token label", label})
			}
			return renderCLIStatusRows(output, outputIsTerminal(output), rows...)
		},
	}
	var revoke bool
	logout := &cobra.Command{
		Use: "logout", Short: "Remove the stored credential", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			resolved, err := resolveClientConfig()
			if err != nil {
				return err
			}
			config, err := loadLocalAuthConfig()
			if err != nil {
				return err
			}
			entry, ok := config.Servers[resolved.Server.Value]
			if !ok || entry.Token == "" {
				return fmt.Errorf("no stored credential for %s", resolved.Server.Value)
			}
			if revoke {
				c := &client{base: resolved.Server.Value, token: entry.Token}
				tokens, listErr := c.personalAccessTokens()
				if listErr != nil {
					fmt.Fprintf(cmd.ErrOrStderr(), "warning: could not revoke remote token: %v\n", listErr)
				} else if token, matched := matchingPersonalAccessToken(entry.Token, tokens); !matched {
					fmt.Fprintln(cmd.ErrOrStderr(), "warning: stored credential is not a recognized personal access token; removing it locally only")
				} else if revokeErr := c.revokePersonalAccessToken(token.ID); revokeErr != nil {
					fmt.Fprintf(cmd.ErrOrStderr(), "warning: could not revoke remote token: %v\n", revokeErr)
				}
			}
			if err := updateLocalServerConfig(resolved.Server.Value, func(current *localServerConfig) { current.Token = "" }); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Logged out of %s\n", resolved.Server.Value)
			return nil
		},
	}
	logout.Flags().BoolVar(&revoke, "revoke", false, "also revoke the stored personal access token on the server")
	var tokenFormat, credentialsFile string
	token := &cobra.Command{
		Use: "token", Short: "Print the stored credential for command substitution", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			var resolved resolvedClientConfig
			var err error
			if strings.TrimSpace(serverFlag) != "" {
				resolved.Server.Value, err = normalizeServerURL(serverFlag)
			} else {
				resolved, err = resolveClientConfig()
			}
			if err != nil {
				return err
			}
			if tokenFormat != "raw" && tokenFormat != "http-headers" {
				return errors.New("format must be raw or http-headers")
			}
			config, err := loadLocalAuthConfigFile(credentialsFile)
			if err != nil {
				return err
			}
			value := config.Servers[resolved.Server.Value].Token
			if value == "" {
				return fmt.Errorf("no stored credential for %s; run `conveyor auth login`", resolved.Server.Value)
			}
			if tokenFormat == "http-headers" {
				return json.NewEncoder(cmd.OutOrStdout()).Encode(map[string]string{"Authorization": "Bearer " + value})
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), value)
			return err
		},
	}
	token.Flags().StringVar(&tokenFormat, "format", "raw", "output format: raw or http-headers (explicit secret output)")
	token.Flags().StringVar(&credentialsFile, "credentials-file", "", "absolute saved-credential file used by native MCP helpers")
	command.AddCommand(login, status, logout, token)
	return command
}

// safeCredentialVerificationError keeps the server's status or refusal text. A
// server can repeat the credential it received, so the token is masked.
func safeCredentialVerificationError(err error, token string) error {
	message := err.Error()
	if status, _, found := strings.Cut(message, ": "); found {
		fields := strings.Fields(status)
		if len(fields) >= 2 && len(fields[0]) == 3 && fields[0][0] >= '4' && fields[0][0] <= '5' {
			return maskLoginTokenError(fmt.Errorf("credential verification failed: %s", status), token)
		}
	}
	return maskLoginTokenError(fmt.Errorf("credential verification failed: %w", err), token)
}

const maskedLoginToken = "[token hidden]"

func maskLoginToken(text, token string) string {
	return strings.ReplaceAll(text, token, maskedLoginToken)
}

// maskLoginTokenError drops the wrapped error when its text held the token, so
// that no caller can unwrap and print it.
func maskLoginTokenError(err error, token string) error {
	if text := err.Error(); strings.Contains(text, token) {
		return errors.New(maskLoginToken(text, token))
	}
	return err
}

func loginServer(cmd *cobra.Command) (string, error) {
	if serverFlagExplicit || strings.TrimSpace(serverFlag) != "" {
		return normalizeServerURL(serverFlag)
	}
	if value := strings.TrimSpace(os.Getenv("CONVEYOR_ADDR")); value != "" {
		return normalizeServerURL(value)
	}
	if cmd.Flags().Changed("token-file") {
		return "", errors.New("set --server or CONVEYOR_ADDR with --token-file")
	}
	fmt.Fprint(cmd.ErrOrStderr(), "Server URL [http://localhost:8080]: ")
	line, err := bufio.NewReader(cmd.InOrStdin()).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	if strings.TrimSpace(line) == "" {
		line = "http://localhost:8080"
	}
	return normalizeServerURL(line)
}

func readTerminalLoginToken(cmd *cobra.Command) (string, error) {
	input, ok := cmd.InOrStdin().(*os.File)
	if !ok || !term.IsTerminal(int(input.Fd())) {
		return "", errors.New("auth login requires an interactive terminal for hidden token input; pipe is not accepted")
	}
	fmt.Fprint(cmd.ErrOrStderr(), "Personal access token: ")
	value, err := term.ReadPassword(int(input.Fd()))
	fmt.Fprintln(cmd.ErrOrStderr())
	if err != nil {
		return "", fmt.Errorf("read hidden token: %w", err)
	}
	return string(value), nil
}

const privateLoginMaxBytes = 4096

// Tests replace these to watch or fail one step of a sign-in from a file.
var (
	openPrivateLoginFile   = os.OpenFile
	readPrivateLoginBytes  = privateLoginLimitedRead
	removePrivateLoginFile = os.Remove
	savePrivateLoginEntry  = updateLocalServerConfig
)

// privateLoginInput is the token file that a sign-in opened and read.
type privateLoginInput struct {
	path string
	file *os.File
	info fs.FileInfo
}

// openPrivateLogin checks the token file, opens it, checks that the open file
// is the checked one, and only then reads it. The caller closes the file.
func openPrivateLogin(path string) (*privateLoginInput, string, error) {
	checked, err := checkPrivateLoginPath(path)
	if err != nil {
		return nil, "", err
	}
	// The path can change after the check. These flags refuse a new link and
	// keep a new pipe from blocking the open.
	file, err := openPrivateLoginFile(path, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, "", privateLoginRefusal(path, "cannot open file safely", err)
	}
	input := &privateLoginInput{path: path, file: file}
	token, err := input.read(checked)
	if err != nil {
		file.Close()
		return nil, "", err
	}
	return input, token, nil
}

// checkPrivateLoginPath refuses an unsafe path without opening it.
func checkPrivateLoginPath(path string) (fs.FileInfo, error) {
	if !filepath.IsAbs(path) {
		return nil, privateLoginRefusal(path, "use an absolute path", nil)
	}
	credentials, err := localAuthConfigPath()
	if err != nil {
		return nil, privateLoginRefusal(path, "cannot locate credentials file", err)
	}
	if filepath.Clean(path) == filepath.Clean(credentials) {
		return nil, privateLoginRefusal(path, "this is the credentials file", nil)
	}
	info, err := os.Lstat(path)
	if err != nil {
		return nil, privateLoginRefusal(path, "cannot inspect file", err)
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		return nil, privateLoginRefusal(path, "symbolic link", nil)
	}
	if !info.Mode().IsRegular() {
		return nil, privateLoginRefusal(path, "not a regular file", nil)
	}
	// A hard link or a linked folder can give the credentials file another
	// name, and sign-in would then delete the stored credentials.
	stored, err := os.Stat(credentials)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, privateLoginRefusal(path, "cannot inspect credentials file", err)
	}
	if err == nil && os.SameFile(info, stored) {
		return nil, privateLoginRefusal(path, "this is the credentials file", nil)
	}
	if err := privateLoginMetadata(path, info); err != nil {
		return nil, err
	}
	return info, nil
}

// privateLoginMetadata refuses a file that another account can read or change.
func privateLoginMetadata(path string, info fs.FileInfo) error {
	if !info.Mode().IsRegular() {
		return privateLoginRefusal(path, "not a regular file", nil)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat == nil {
		return privateLoginRefusal(path, "cannot check owner", nil)
	}
	if uint64(stat.Uid) != uint64(os.Geteuid()) {
		return privateLoginRefusal(path, "another user owns this file", nil)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return privateLoginRefusal(path, "group or other permissions set. Run chmod 600 "+shellQuoteMCP(path), nil)
	}
	return nil
}

// privateLoginDescriptor refuses an open file that is not the checked file, or
// that stopped being private after the check.
func privateLoginDescriptor(path string, checked, opened fs.FileInfo) error {
	if !os.SameFile(checked, opened) {
		return privateLoginRefusal(path, "file changed before open", nil)
	}
	return privateLoginMetadata(path, opened)
}

func (input *privateLoginInput) read(checked fs.FileInfo) (string, error) {
	opened, err := input.file.Stat()
	if err != nil {
		return "", privateLoginRefusal(input.path, "cannot inspect open file", err)
	}
	if err := privateLoginDescriptor(input.path, checked, opened); err != nil {
		return "", err
	}
	input.info = opened
	content, err := readPrivateLoginBytes(input.file)
	if err != nil {
		return "", privateLoginRefusal(input.path, "cannot read file", err)
	}
	if len(content) > privateLoginMaxBytes {
		return "", privateLoginRefusal(input.path, fmt.Sprintf("file exceeds %d bytes", privateLoginMaxBytes), nil)
	}
	token := strings.TrimSpace(string(content))
	if token == "" {
		return "", privateLoginRefusal(input.path, "token is empty", nil)
	}
	return token, nil
}

// privateLoginLimitedRead reads one byte past the limit, which is enough to
// tell a file that is too long from one that fits.
func privateLoginLimitedRead(source io.Reader) ([]byte, error) {
	return io.ReadAll(io.LimitReader(source, privateLoginMaxBytes+1))
}

// remove deletes the token file after the token is stored. The sign-in already
// stands, so a file that stays is a warning and not a failure.
func (input *privateLoginInput) remove(cmd *cobra.Command) {
	current, err := os.Lstat(input.path)
	if err != nil || !os.SameFile(input.info, current) {
		fmt.Fprintf(cmd.ErrOrStderr(), "warning: cannot confirm the original token file at %s. Check for the original and delete it.\n", input.path)
		return
	}
	// Another process can replace the path between this check and removal.
	if err := removePrivateLoginFile(input.path); err != nil {
		fmt.Fprintf(cmd.ErrOrStderr(), "warning: could not remove token file %s. Delete it yourself.\n", input.path)
		return
	}
	fmt.Fprintf(cmd.OutOrStdout(), "Removed token file %s\n", input.path)
}

// privateLoginRefusal names the path, the reason and the system's cause. The
// cause of a path error leaves out the operation and the path it repeats.
func privateLoginRefusal(path, reason string, cause error) error {
	if cause == nil {
		return fmt.Errorf("token file %q: %s", path, reason)
	}
	if pathError, ok := cause.(*fs.PathError); ok {
		cause = pathError.Err
	}
	return fmt.Errorf("token file %q: %s: %w", path, reason, cause)
}
