package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"unicode"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/spf13/cobra"
)

const (
	hostLocalSignInLinkActorID = "conveyor-cli"
	publicURLFlag              = "public-url"
	// publicAddressRefusal never repeats the refused value, which can hold a
	// password.
	publicAddressRefusal = "Set --public-url or CONVEYOR_PUBLIC_URL to an absolute HTTP or HTTPS address with a host and no credentials, query or fragment."
)

type signInLinkIssuer interface {
	IssueSignInLink(context.Context, string) (core.IssuedSignInLink, error)
	RecordInvitationDelivery(context.Context, string, string) error
}

func addPublicURLFlag(command *cobra.Command, value *string) {
	command.Flags().StringVar(value, publicURLFlag, "", "public address of the dashboard for the sign-in link; defaults to $"+config.PublicURLEnv)
}

// givenPublicURL returns the flag's value, or nil when the person did not give
// the flag. An empty value counts as given, so an unset variable in the caller's
// command is refused instead of replaced by the environment's address.
func givenPublicURL(command *cobra.Command, value *string) *string {
	if !command.Flags().Changed(publicURLFlag) {
		return nil
	}
	return value
}

// hostSignInBase returns the address that a host command puts in front of a
// sign-in link: the given one, or CONVEYOR_PUBLIC_URL when none was given. It
// falls back to nothing else and changes only surrounding whitespace and
// trailing slashes, because the link signs its reader in at whatever site the
// address names.
func hostSignInBase(given *string) (string, error) {
	base := config.InvitationDeliveryFromEnvironment().PublicURL
	if given != nil {
		base = strings.TrimRight(strings.TrimSpace(*given), "/")
	}
	if !validPublicAddress(base) {
		return "", errors.New(publicAddressRefusal)
	}
	return base, nil
}

// validPublicAddress reports whether a path can follow the address. The parser
// drops an empty query or fragment, so their marks are looked for in the text: a
// path after a bare ? would land in the query.
func validPublicAddress(address string) bool {
	if strings.ContainsAny(address, "?#") || strings.ContainsFunc(address, func(r rune) bool {
		return unicode.IsSpace(r) || !unicode.IsPrint(r)
	}) {
		return false
	}
	parsed, err := url.Parse(address)
	return err == nil && (parsed.Scheme == "http" || parsed.Scheme == "https") &&
		parsed.Opaque == "" && parsed.User == nil && validPublicHost(parsed)
}

// validPublicHost completes the parser's check of the host and port. The parser
// accepts some that no browser opens, and a link under one of them is useless.
func validPublicHost(address *url.URL) bool {
	host := address.Hostname()
	if port := address.Port(); port != "" {
		if _, err := strconv.ParseUint(port, 10, 16); err != nil {
			return false
		}
	}
	if strings.HasPrefix(address.Host, "[") {
		ip, err := netip.ParseAddr(host)
		return err == nil && ip.Is6() && ip.Zone() == ""
	}
	// The parser has decoded the host. It refuses the other characters that the
	// URL standard forbids there, or ends the host at them. A colon that is left
	// belongs to a second port or to an IPv6 address without brackets.
	return host != "" && !strings.ContainsAny(host, ":<>[]%") && !ipv4PartTooLarge(host)
}

// ipv4PartTooLarge reports whether host has the form of an IPv4 address, four
// parts of digits, with a part above 255.
func ipv4PartTooLarge(host string) bool {
	parts := strings.Split(host, ".")
	tooLarge := false
	for _, part := range parts {
		if part == "" || strings.Trim(part, "0123456789") != "" {
			return false
		}
		if _, err := strconv.ParseUint(part, 10, 8); err != nil {
			tooLarge = true
		}
	}
	return tooLarge && len(parts) == 4
}

// issueAndPrintSignInLink issues one sign-in link on the server host, records
// that it was handed over by hand, and only then prints it. base comes from
// hostSignInBase, and the output holds the value in the link alone.
func issueAndPrintSignInLink(ctx context.Context, output io.Writer, issuer signInLinkIssuer, email, base string) error {
	ctx = store.WithActor(ctx, store.SystemActor(hostLocalSignInLinkActorID))
	issued, err := issuer.IssueSignInLink(ctx, email)
	if err != nil {
		return fmt.Errorf("issue sign-in link: %w", err)
	}
	if err = issuer.RecordInvitationDelivery(ctx, issued.Email, "fallback"); err != nil {
		return fmt.Errorf("record manual sign-in-link delivery: %w", err)
	}
	_, err = fmt.Fprintf(output, "Sign-in link for %s:\n%s/sign-in#token=%s\n", issued.Email, base, url.QueryEscape(issued.Value))
	return err
}
