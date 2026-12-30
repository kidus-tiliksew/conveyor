package store

import (
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// environmentPreviewURLMaxBytes bounds a stored preview link.
const environmentPreviewURLMaxBytes = 2048

var (
	previewHostLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	previewNumeric   = regexp.MustCompile(`^(0x[0-9a-f]*|[0-9]+)$`)
	// foreignCredentialShapes are well-known credentials of other services that
	// the shared redactor does not list, and a user and password in a URL. A
	// prefix counts only at the start of a word, so task_test_environment passes.
	foreignCredentialShapes = regexp.MustCompile(`(?:^|[^A-Za-z0-9])(?:(?:AKIA|ASIA)[0-9A-Z]{16}|xox[a-z]-[A-Za-z0-9-]{10,}|glpat-[A-Za-z0-9_-]{16,}|npm_[A-Za-z0-9]{20,}|[sr]k_(?:live|test)_[A-Za-z0-9]{16,})|(?i:hooks\.slack\.com/services/)|://[^/\s@]*:[^/\s@]*@`)
	// previewCredentialName finds text that ends in the name of a credential.
	previewCredentialName = regexp.MustCompile(`(?i)(token|secret|passw(or)?d|passwd|pwd|credential|signature|api[_-]?key|access[_-]?key|private[_-]?key|session[_-]?id)s?$`)
	// previewCredentialPages are the ordinary pages that follow such a name. Any
	// other segment there can be the credential itself.
	previewCredentialPages = []string{"change", "confirm", "edit", "forgot", "help", "list", "new", "refresh", "reset", "settings"}
	previewUserInfo        = regexp.MustCompile(`[^/]*:[^/]*@`)
	opaqueRun              = regexp.MustCompile(`[A-Za-z0-9_-]{24,}`)
)

// NormalizeEnvironmentPreviewURL returns the stored form of a preview link, or
// "" for none. People open these links from many pages, so it takes only what
// has one reading: an absolute HTTP or HTTPS address with a plain host and path.
// It refuses everything else, and no refusal repeats the text.
func NormalizeEnvironmentPreviewURL(value string) (string, error) {
	const field = "preview_url"
	refuse := func(message string) (string, error) { return "", environmentFieldError(field, "%s", message) }
	if value == "" {
		return "", nil
	}
	if len(value) > environmentPreviewURLMaxBytes {
		return refuse("preview_url must be at most 2048 bytes")
	}
	for _, r := range value {
		if r <= ' ' || r > '~' || strings.ContainsRune("\\\"<>^`{|}", r) {
			return refuse("preview_url must hold only the characters that a URL allows")
		}
	}
	// A query, a fragment, and path parameters are where links carry tokens.
	if strings.ContainsAny(value, "?#;=&") {
		return refuse("preview_url must hold no query, fragment, or parameters")
	}
	parsed, err := url.Parse(value)
	if err != nil {
		return refuse("preview_url must be an absolute http or https URL")
	}
	scheme, rest, found := strings.Cut(value, "://")
	if !found || (parsed.Scheme != "http" && parsed.Scheme != "https") || !strings.EqualFold(scheme, parsed.Scheme) || strings.HasPrefix(rest, "/") || parsed.Opaque != "" {
		return refuse("preview_url must be an absolute http or https URL")
	}
	authority, _, _ := strings.Cut(rest, "/")
	if parsed.User != nil || strings.Contains(authority, "@") {
		return refuse("preview_url must hold no user name or password")
	}
	host := strings.ToLower(parsed.Hostname())
	if strings.Contains(authority, "%") || !previewHost(host) {
		return refuse("preview_url must name a valid host")
	}
	port := parsed.Port()
	if port != "" {
		if number, err := strconv.Atoi(port); err != nil || number < 1 || number > 65535 {
			return refuse("preview_url must name a valid port")
		}
	} else if strings.HasSuffix(authority, ":") {
		return refuse("preview_url must name a valid port")
	}
	path := rest[len(authority):]
	decoded, ok := previewPath(path)
	if !ok {
		return refuse("preview_url must hold no ambiguous escape")
	}
	// A browser removes dot segments, so a link that holds one opens another path
	// than the one that is checked here.
	for _, segment := range strings.Split(path, "/") {
		if segment == "." || segment == ".." {
			return refuse("preview_url must hold no . or .. segment")
		}
	}
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if port != "" {
		host += ":" + port
	}
	// The stored form is checked too, so a link that passes here passes again at
	// every read.
	stored := parsed.Scheme + "://" + host + path
	for _, text := range []string{value, stored, authority, path, decoded} {
		if checkEnvironmentSecret(field, text) != nil || previewHoldsCredential(text) {
			return refuse("preview_url must not hold a credential or other secret")
		}
	}
	// Only the path is checked for names, because a host can be called token.
	if previewNamesCredential(path) || previewNamesCredential(decoded) {
		return refuse("preview_url must not hold a credential or other secret")
	}
	return stored, nil
}

// SafeEnvironmentPreviewURL returns a stored link that still passes the rules,
// and "" for any other, so an unsafe row never reaches a reader.
func SafeEnvironmentPreviewURL(stored string) string {
	safe, err := NormalizeEnvironmentPreviewURL(stored)
	if err != nil {
		return ""
	}
	return safe
}

func previewHost(host string) bool {
	if strings.Contains(host, ":") {
		address, err := netip.ParseAddr(host)
		return err == nil && address.Is6() && address.Zone() == ""
	}
	if host == "" || len(host) > 253 {
		return false
	}
	labels := strings.Split(host, ".")
	for _, label := range labels {
		if !previewHostLabel.MatchString(label) {
			return false
		}
	}
	// Browsers read a host that ends in a number as an IPv4 address, also in
	// short, octal, and hexadecimal forms. Only the plain form has one reading.
	if previewNumeric.MatchString(labels[len(labels)-1]) {
		_, err := netip.ParseAddr(host)
		return err == nil
	}
	return true
}

// previewPath decodes the path once. An escape can stand only for a space or
// for text outside ASCII. Any other escape hides a character that the path can
// hold as itself, or nests a second escape.
func previewPath(path string) (string, bool) {
	var decoded strings.Builder
	for i := 0; i < len(path); i++ {
		if path[i] != '%' {
			decoded.WriteByte(path[i])
			continue
		}
		if i+2 >= len(path) {
			return "", false
		}
		value, err := strconv.ParseUint(path[i+1:i+3], 16, 8)
		if err != nil || value < 0x80 && value != ' ' {
			return "", false
		}
		decoded.WriteByte(byte(value))
		i += 2
	}
	text := decoded.String()
	if !utf8.ValidString(text) || strings.ContainsFunc(text, func(r rune) bool { return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) }) {
		return "", false
	}
	return text, true
}

// previewNamesCredential finds a name of a credential in a path that is followed
// by a value, such as /token/abc or /password:hunter.
func previewNamesCredential(text string) bool {
	named := false
	for _, segment := range strings.Split(text, "/") {
		if segment == "" {
			continue
		}
		page := slices.Contains(previewCredentialPages, strings.ToLower(segment))
		if named && !page {
			return true
		}
		if name, value, found := strings.Cut(segment, ":"); found && value != "" && previewCredentialName.MatchString(name) {
			return true
		}
		// A value can also follow the page, as a one-time token follows
		// /password/reset, so the name stays in force there.
		named = named || previewCredentialName.MatchString(segment)
	}
	return false
}

// holdsForeignCredentialShape checks the text as given and after one percent
// decoding, as the shared check does. Every environment text passes it before a
// write.
func holdsForeignCredentialShape(text string) bool {
	if foreignCredentialShapes.MatchString(text) {
		return true
	}
	decoded, err := url.PathUnescape(text)
	return err == nil && foreignCredentialShapes.MatchString(decoded)
}

// previewHoldsCredential finds credential-like text in a link that no known
// shape covers: an embedded user and password, or a random token.
func previewHoldsCredential(text string) bool {
	return previewUserInfo.MatchString(text) || holdsOpaqueToken(text)
}

// holdsOpaqueToken finds a long run that mixes both cases with digits, as random
// tokens do, in the text as given and after one percent decoding.
func holdsOpaqueToken(text string) bool {
	forms := []string{text}
	if decoded, err := url.PathUnescape(text); err == nil && decoded != text {
		forms = append(forms, decoded)
	}
	for _, form := range forms {
		for _, run := range opaqueRun.FindAllString(form, -1) {
			if strings.ContainsFunc(run, unicode.IsUpper) && strings.ContainsFunc(run, unicode.IsLower) && strings.ContainsFunc(run, unicode.IsDigit) {
				return true
			}
		}
	}
	return false
}
