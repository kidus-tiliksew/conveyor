// Package redact removes credentials from transcripts before they cross the
// control-plane persistence boundary.
package redact

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// SecretSource resolves recoverable control-plane credentials only for the
// immediate in-process redaction boundary.
type SecretSource interface {
	ListGitHubAppKeysForRedaction(context.Context) ([]string, error)
}

// Text combines pattern/entropy detection with current exact-match secrets.
// Source failures are returned so callers can fail persistence closed.
func Text(ctx context.Context, source SecretSource, value string) (string, Stats, error) {
	redactor, err := WithSecrets(ctx, source, nil)
	if err != nil {
		return "", Stats{}, err
	}
	clean, stats := redactor.Redact(value)
	return clean, stats, nil
}

// WithSecrets constructs an ephemeral redactor from current stored secrets and
// any boundary-local values such as a provider credential.
func WithSecrets(ctx context.Context, source SecretSource, additional []string) (*Redactor, error) {
	if source == nil {
		return New(additional), nil
	}
	stored, cached, err := cachedGitHubAppKeys(ctx, source)
	if err != nil {
		return nil, err
	}
	if len(additional) == 0 {
		return cached, nil
	}
	secrets := make([]string, 0, len(additional)+len(stored))
	secrets = append(secrets, additional...)
	secrets = append(secrets, stored...)
	return New(secrets), nil
}

const (
	exactPlaceholder   = "[REDACTED:exact]"
	encodedPlaceholder = "[REDACTED:encoded]"
	patternPlaceholder = "[REDACTED:pattern]"
	entropyPlaceholder = "[REDACTED:entropy]"
)

// Stats is the wire-level count contract shared with persisted transcripts.
// It contains only match counts, never values.
type Stats = core.RedactionStats

type needle struct {
	value       string
	placeholder string
	class       string
}

// Redactor combines caller-known sensitive values with conservative
// well-known credential patterns. Values are held in memory only; callers
// persist only Stats.
//
// A redactor compiles the encoded forms of its caller values and the live
// process secrets once, and reuses that list while the process registry keeps
// the same revision. Each string lookup reads the registry revision first, so
// a secret registered after the redactor or a Writer was built, or one that
// expires, takes effect at the next string (component-identity-membership
// invariant 46).
type Redactor struct {
	source []string

	// refresh serializes rebuilds. compiled holds only a complete, immutable
	// list; its revision never moves backward.
	refresh  sync.Mutex
	compiled atomic.Pointer[compiledSecrets]
}

// compiledSecrets is one immutable list of exact and encoded forms, built from
// the registry state that revision names.
type compiledSecrets struct {
	revision uint64
	needles  []needle
}

func New(values []string) *Redactor {
	r := &Redactor{source: append([]string(nil), values...)}
	revision, live := registrySnapshot()
	r.compiled.Store(&compiledSecrets{revision: revision, needles: compileNeedles(r.source, live)})
	return r
}

// currentNeedles returns the compiled list for the registry state at this
// lookup. It rebuilds only when the registry revision moved past the cached
// list, and it never serves a list older than the revision it read.
func (r *Redactor) currentNeedles() []needle {
	revision := registryRevision()
	if cached := r.compiled.Load(); cached != nil && cached.revision >= revision {
		return cached.needles
	}
	r.refresh.Lock()
	defer r.refresh.Unlock()
	if cached := r.compiled.Load(); cached != nil && cached.revision >= revision {
		return cached.needles
	}
	revision, live := registrySnapshot()
	rebuilt := &compiledSecrets{revision: revision, needles: compileNeedles(r.source, live)}
	r.compiled.Store(rebuilt)
	return rebuilt.needles
}

// compileNeedles builds the exact and encoded forms of the caller values and
// the live process secrets, longest first. An exact form wins over an equal
// encoded form.
func compileNeedles(source, live []string) []needle {
	values := append(append([]string(nil), source...), live...)
	byValue := make(map[string]needle)
	add := func(value, placeholder, class string) {
		if value == "" {
			return
		}
		if existing, ok := byValue[value]; ok && existing.class == "exact" {
			return
		}
		byValue[value] = needle{value: value, placeholder: placeholder, class: class}
	}
	for _, value := range values {
		add(value, exactPlaceholder, "exact")
		encoded := []string{
			base64.StdEncoding.EncodeToString([]byte(value)),
			base64.RawStdEncoding.EncodeToString([]byte(value)),
			base64.URLEncoding.EncodeToString([]byte(value)),
			base64.RawURLEncoding.EncodeToString([]byte(value)),
			url.QueryEscape(value),
			url.PathEscape(value),
			// A value printed with %q or strconv.Quote, such as a quoted
			// attachment name in an audit transcript, has its escapes applied.
			quotedForm(value),
		}
		for _, candidate := range encoded {
			if candidate != value {
				add(candidate, encodedPlaceholder, "encoded")
			}
		}
	}
	needles := make([]needle, 0, len(byValue))
	for _, item := range byValue {
		needles = append(needles, item)
	}
	sort.Slice(needles, func(i, j int) bool { return len(needles[i].value) > len(needles[j].value) })
	return needles
}

// quotedForm is value as strconv.Quote prints it, without the outer quotes.
func quotedForm(value string) string {
	quoted := strconv.Quote(value)
	return quoted[1 : len(quoted)-1]
}

// credentialPatternSources lists every credential shape the redactor knows.
// credentialPatterns compiles them for redaction, and HoldsCredentialShape
// uses the same compiled list, so the two cannot drift.
var credentialPatternSources = []string{
	`\beyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\b`,
	`\bAIza[0-9A-Za-z_-]{20,}\b`,
	`\bsk-[A-Za-z0-9_-]{16,}\b`,
	`\bgh[pousr]_[A-Za-z0-9]{20,}\b`,
	// Fine-grained GitHub tokens and Conveyor's own tokens,
	// cv_<kind>_<id>_<base64url>, whose base64url tail can end in "-", so no
	// closing word boundary applies (req-security-boundaries REQ-3).
	`\bgithub_pat_[A-Za-z0-9_]{20,}`,
	// Every Conveyor credential kind also matches with a word character
	// directly before it, so a credential glued into other text is still
	// found. The 16-character floor keeps bare prefixes in prose untouched
	// (component-identity-membership invariant 46; req-security-boundaries
	// REQ-2, REQ-3). The non-Conveyor shapes keep their leading boundary,
	// because ordinary text such as a task-<id> name would match sk-. A
	// crate's reply link value, cv_reply_<link id>_<secret>, belongs to no
	// person and is covered the same way (component-reply-links invariant 3;
	// req-security-boundaries AC-2.8). A Companion connection token,
	// cv_cmp_<connection id>_<secret>, is covered too, because its connection
	// can paste it into any text that it writes.
	`cv_(?:pat|agent|session|signin|oac|oat|ort|env|reply|cmp)_[A-Za-z0-9_-]{16,}`,
	// A work-order token, cwo_<base64url>, is handed to a worker sandbox that
	// can paste it into any text it writes, so it matches the same way.
	`cwo_[A-Za-z0-9_-]{16,}`,
	// A bearer credential of any other shape. A 64-hex value stays allowed
	// alone, because artifact IDs and content digests have that shape.
	`(?i)\bbearer\s+[A-Za-z0-9._~+/=-]{20,}`,
	`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?-----END [A-Z0-9 ]*PRIVATE KEY-----`,
}

var credentialPatterns = compileCredentialPatterns()

func compileCredentialPatterns() []*regexp.Regexp {
	patterns := make([]*regexp.Regexp, 0, len(credentialPatternSources))
	for _, source := range credentialPatternSources {
		patterns = append(patterns, regexp.MustCompile(source))
	}
	return patterns
}

// HoldsCredentialShape reports whether value holds a credential shape by the
// redactor's own rules: every credential pattern exactly as redaction uses
// it, and the assignment rule. A Conveyor cv_ kind matches anywhere, even
// directly after a word character. Every other shape keeps its leading word
// boundary, so ordinary hyphenated words such as "Risk-management" or
// "task-<id>" never match sk-. It also checks the value percent-decoded once
// by the same rules. A value that fails to decode is checked as given. It is
// for refusing untrusted input before storage (req-security-boundaries
// REQ-2, REQ-3).
func HoldsCredentialShape(value string) bool {
	forms := []string{value}
	if decoded, err := url.PathUnescape(value); err == nil && decoded != value {
		forms = append(forms, decoded)
	}
	for _, form := range forms {
		if assignedSecret.MatchString(form) {
			return true
		}
		for _, pattern := range credentialPatterns {
			if pattern.MatchString(form) {
				return true
			}
		}
	}
	return false
}

var assignedSecret = regexp.MustCompile(`(?i)((?:token|secret|password|api[_-]?key)\s*[:=]\s*["']?)([A-Za-z0-9+/=_-]{20,})`)

func (r *Redactor) Redact(text string) (string, Stats) {
	var stats Stats
	// A long-lived diagnostic writer can predate an installation-token mint.
	// The lookup checks the registry revision at use, so the list includes
	// every live token without a rebuild per string.
	for _, item := range r.currentNeedles() {
		count := strings.Count(text, item.value)
		if count == 0 {
			continue
		}
		text = strings.ReplaceAll(text, item.value, item.placeholder)
		if item.class == "exact" {
			stats.Exact += int64(count)
		} else {
			stats.Encoded += int64(count)
		}
	}
	for _, pattern := range credentialPatterns {
		matches := pattern.FindAllStringIndex(text, -1)
		if len(matches) == 0 {
			continue
		}
		stats.Pattern += int64(len(matches))
		text = pattern.ReplaceAllString(text, patternPlaceholder)
	}
	matches := assignedSecret.FindAllStringSubmatchIndex(text, -1)
	if len(matches) > 0 {
		stats.Entropy += int64(len(matches))
		text = assignedSecret.ReplaceAllString(text, `${1}`+entropyPlaceholder)
	}
	return text, stats
}

// RedactJSON walks every JSON string so values containing quotes or control
// characters are redacted before JSON escaping can obscure the match.
func (r *Redactor) RedactJSON(data []byte) ([]byte, Stats, error) {
	var value any
	decoder := json.NewDecoder(strings.NewReader(string(data)))
	decoder.UseNumber()
	if err := decoder.Decode(&value); err != nil {
		return nil, Stats{}, err
	}
	var stats Stats
	value = r.walk(value, &stats)
	out, err := json.Marshal(value)
	return out, stats, err
}

func (r *Redactor) walk(value any, stats *Stats) any {
	switch item := value.(type) {
	case string:
		clean, found := r.Redact(item)
		stats.Add(found)
		return clean
	case []any:
		for i := range item {
			item[i] = r.walk(item[i], stats)
		}
		return item
	case map[string]any:
		cleaned := make(map[string]any, len(item))
		for key, child := range item {
			cleanKey, found := r.Redact(key)
			stats.Add(found)
			cleaned[cleanKey] = r.walk(child, stats)
		}
		return cleaned
	default:
		return value
	}
}

// Writer applies the same boundary to shim diagnostics written to stderr.
type Writer struct {
	Destination io.Writer
	Redactor    *Redactor

	mu      sync.Mutex
	pending string
}

func (w *Writer) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.pending += string(p)
	boundary := strings.LastIndexByte(w.pending, '\n')
	if boundary < 0 {
		return len(p), nil
	}
	ready := w.pending[:boundary+1]
	w.pending = w.pending[boundary+1:]
	clean, _ := w.Redactor.Redact(ready)
	if _, err := io.WriteString(w.Destination, clean); err != nil {
		return 0, err
	}
	return len(p), nil
}

// Flush emits a final unterminated line. Callers invoke it only after the
// source process has stopped writing, so exact values split across writes are
// still redacted without persisting a buffer of runtime values.
func (w *Writer) Flush() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.pending == "" {
		return nil
	}
	clean, _ := w.Redactor.Redact(w.pending)
	w.pending = ""
	_, err := io.WriteString(w.Destination, clean)
	return err
}

// RegisterSecret retains process-local credentials for centralized redaction.
// Tokens remain registered through expiry, including tokens replaced in cache.
// Private keys use a zero expiry so older in-flight diagnostics remain scrubbed.
//
// revision advances on every change to values, by registration or by expiry.
// nextExpiry is the earliest non-zero expiry in values, or zero when none can
// expire, so a lookup scans for expired entries only once one is due.
var processSecrets = struct {
	sync.Mutex
	values     map[string]time.Time
	revision   uint64
	nextExpiry time.Time
}{values: map[string]time.Time{}}

// clock is the registry's time source. Tests replace it to cross an expiry
// without a timer.
var clock = time.Now

func RegisterSecret(value string, expires time.Time) {
	if value == "" {
		return
	}
	processSecrets.Lock()
	defer processSecrets.Unlock()
	if old, ok := processSecrets.values[value]; ok && (old.IsZero() || (!expires.IsZero() && !old.Before(expires))) {
		return
	}
	processSecrets.values[value] = expires
	processSecrets.revision++
	if !expires.IsZero() && (processSecrets.nextExpiry.IsZero() || expires.Before(processSecrets.nextExpiry)) {
		processSecrets.nextExpiry = expires
	}
}

// pruneExpiredLocked removes every entry at or past its expiry. The caller
// holds processSecrets.
func pruneExpiredLocked(now time.Time) {
	if processSecrets.nextExpiry.IsZero() || now.Before(processSecrets.nextExpiry) {
		return
	}
	var next time.Time
	removed := false
	for value, expiry := range processSecrets.values {
		if expiry.IsZero() {
			continue
		}
		if !now.Before(expiry) {
			delete(processSecrets.values, value)
			removed = true
			continue
		}
		if next.IsZero() || expiry.Before(next) {
			next = expiry
		}
	}
	processSecrets.nextExpiry = next
	if removed {
		processSecrets.revision++
	}
}

// registryRevision reads the clock under the registry lock, removes expired
// entries, and returns the revision without copying any value.
func registryRevision() uint64 {
	processSecrets.Lock()
	defer processSecrets.Unlock()
	pruneExpiredLocked(clock())
	return processSecrets.revision
}

// registrySnapshot returns the revision and a copy of the live values. Only a
// redactor build calls it.
func registrySnapshot() (uint64, []string) {
	processSecrets.Lock()
	defer processSecrets.Unlock()
	now := clock()
	pruneExpiredLocked(now)
	values := make([]string, 0, len(processSecrets.values))
	for value, expiry := range processSecrets.values {
		if !expiry.IsZero() && !now.Before(expiry) {
			continue
		}
		values = append(values, value)
	}
	return processSecrets.revision, values
}
